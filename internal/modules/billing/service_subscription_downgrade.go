package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/apperr"
	"github.com/aasumitro/stratum/internal/platform/db"
)

// downgradeSubscription processes a plan downgrade, enforcing deterministic
// overage resolution to keep the organization within the new plan's limits.
// The returned OverageResolution is what the caller (the HTTP handler) surfaces
// to the frontend so the success screen can show exactly what was removed and
// whether each item was owner-selected or auto-selected — it's the same value
// already persisted to subscription_history.metadata below, just also handed
// back on the response instead of only being visible via the audit trail.
func (s *service) downgradeSubscription(
	ctx context.Context, subjectType, subjectID, plan, cycle, changedBy string,
	removeMemberIDs []string,
) (*subscriptionRecord, contracts.OverageResolution, error) {
	if subjectType != subjectTypeOrganization {
		return nil, contracts.OverageResolution{}, apperr.Validation(
			"DOWNGRADE_UNSUPPORTED", "downgrade is only supported for organizations")
	}

	// The plan change commits before the organization module resolves the
	// overage in a transaction of its own: holding this connection while it
	// takes a second one from the same pool deadlocks the pool under load. If
	// that resolution fails, the owner repeats the request: the plan is then
	// already on target and only the overage is resolved.
	var sub *subscriptionRecord
	var historyID string
	var memberLimit int
	err := s.withOrgTx(ctx, subjectType, subjectID, func(tx db.Querier) error {
		var err error
		sub, historyID, memberLimit, err = s.downgradeInTx(db.WithQuerier(ctx, tx), subjectType, subjectID, plan, cycle, changedBy)
		return err
	})
	if err != nil {
		return nil, contracts.OverageResolution{}, err
	}
	if sub.Status != statusTrialing && sub.Status != statusExpired && sub.Status != statusCancelled {
		return sub, contracts.OverageResolution{}, nil
	}

	var res contracts.OverageResolution
	if s.orgCommander == nil {
		return sub, res, nil
	}
	res, err = s.orgCommander.ResolveDowngradeOverage(ctx, subjectID, removeMemberIDs, memberLimit, false)
	if err != nil {
		return nil, contracts.OverageResolution{}, fmt.Errorf("billing.downgradeSubscription: resolve overage: %w", err)
	}
	if historyID != "" {
		metadata, _ := json.Marshal(res)
		if err := s.withOrgTx(ctx, subjectType, subjectID, func(tx db.Querier) error {
			return s.repo.updateHistoryMetadata(ctx, tx, historyID, metadata)
		}); err != nil {
			slog.Error("downgradeSubscription: failed to update history metadata",
				"history_id", historyID, "organization_id", subjectID, "error", err)
		}
	}
	return sub, res, nil
}

// downgradeInTx is downgradeSubscription's database part, run inside its
// transaction. An active, past_due or grace subscription only schedules the
// downgrade: nothing is resolved until the period boundary applies it (in grace,
// once the reissued renewal is paid). A
// trialing, expired or cancelled one has no paid period running, so it changes
// plan now, and memberLimit is the limit its members must then fit (-1 when
// the new plan has none).
func (s *service) downgradeInTx(
	ctx context.Context, subjectType, subjectID, plan, cycle, changedBy string,
) (sub *subscriptionRecord, historyID string, memberLimit int, err error) {
	newPlanInfo, err := s.planCatalog(ctx, plan)
	if err != nil {
		return nil, "", -1, apperr.Validation("UNKNOWN_PLAN", "unknown plan")
	}

	sub, err = s.getSubscription(ctx, subjectType, subjectID)
	if err != nil {
		return nil, "", -1, err
	}

	// Locking the row serializes concurrent downgrade requests for this org, and
	// every check below reads it again under the lock: a payment can change the
	// status or lock the schedule while this waits.
	if err := s.repo.lockSubscriptionForUpdate(ctx, s.querier(ctx), sub.ID); err != nil {
		return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
	}
	if sub, err = s.repo.findSubscriptionByID(ctx, s.querier(ctx), sub.ID); err != nil {
		return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
	}
	// Every branch below voids or reissues what is pending.
	if err := s.refuseWhileProcessing(ctx, sub); err != nil {
		return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
	}

	// Validate it is actually a downgrade
	alreadyOnTarget := sub.Plan == plan && sub.Cycle == cycle
	if !alreadyOnTarget {
		oldPlanInfo, err := s.subscribedPlanCatalog(ctx, sub.Plan)
		if err != nil {
			return nil, "", -1, fmt.Errorf(
				"billing.downgradeSubscription: %w: current plan", ErrUnknownPlan)
		}
		if newPlanInfo.SortOrder >= oldPlanInfo.SortOrder {
			return nil, "", -1, apperr.Validation(
				"INVALID_DOWNGRADE", "target plan is not a downgrade")
		}
		if !newPlanInfo.SelfServe(sub.Currency, cycle) {
			return nil, "", -1, apperr.Validation(planNotSelfServeCode, planNotSelfServeMsg)
		}
	}

	// A scheduled cancellation is the largest reduction already queued, on
	// every status, trialing included: the owner undoes it before asking for
	// a smaller one.
	if sub.ScheduledCancelAt != nil {
		return nil, "", -1, apperr.Validation(cancellationScheduledCode, cancellationScheduledMsg)
	}

	// An ended subscription has no period running, so the downgrade applies
	// now and a Resume is priced at the new plan. Its pending Resume invoice was
	// priced at the old one and is voided; asking to Resume again issues a new one.
	if sub.Status == statusExpired || sub.Status == statusCancelled {
		if !alreadyOnTarget {
			if _, err := s.repo.updateSubscriptionPlan(ctx, s.querier(ctx), sub.ID, plan, cycle); err != nil {
				return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
			}
			// The owner's choice now replaces a schedule still waiting to apply.
			if err := s.repo.clearScheduledPlanDowngrade(ctx, s.querier(ctx), sub.ID); err != nil {
				return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
			}
			if _, err := s.repo.syncScheduledEffectiveAt(ctx, s.querier(ctx), sub.ID); err != nil {
				return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
			}
			phase := historyPhaseApplied
			now := time.Now()
			if historyID, err = s.repo.insertHistoryWithCycle(ctx, s.querier(ctx), sub.ID, actionDowngrade,
				&sub.Plan, &plan, 0, sub.Currency, changedBy, nil, &phase, &now, &sub.Cycle, &cycle); err != nil {
				return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
			}
			if err := s.voidSuperseded(ctx, sub, invoiceKindSubscription); err != nil {
				return nil, "", -1, err
			}
		}
		updated, err := s.getSubscription(ctx, subjectType, subjectID)
		if err != nil {
			return nil, "", -1, err
		}
		return updated, historyID, s.downgradeTargetLimits(ctx, updated, newPlanInfo), nil
	}
	if scheduleLocked(sub) {
		return nil, "", -1, errAmendmentAlreadyPaid()
	}

	// Trialing has no paid period to protect, so a downgrade applies
	// immediately. Every other status defers to renewal instead:
	// scheduled_plan/cycle are written here, but the live plan/cycle (and
	// any overage they'd force) stay untouched until the renewal worker
	// applies the schedule — never reduce entitlement mid-period.
	if sub.Status != statusTrialing {
		if err := s.repo.schedulePlanDowngrade(ctx, s.querier(ctx), sub.ID, plan, cycle); err != nil {
			return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
		}
		metadata, _ := json.Marshal(struct {
			ToPlan  string `json:"to_plan"`
			ToCycle string `json:"to_cycle"`
		}{ToPlan: plan, ToCycle: cycle})
		phase := historyPhaseScheduled
		if _, err := s.repo.insertHistoryWithCycle(ctx, s.querier(ctx), sub.ID, actionDowngrade,
			&sub.Plan, &plan, 0, sub.Currency, changedBy, metadata, &phase, sub.PeriodEnd,
			&sub.Cycle, &cycle); err != nil {
			return nil, "", -1, fmt.Errorf("billing.downgradeSubscription: %w", err)
		}
		if err := s.afterScheduleChange(ctx, sub); err != nil {
			return nil, "", -1, err
		}
		// Re-fetch so the caller sees the schedule it just wrote, not the
		// pre-write snapshot taken before the lock.
		updated, err := s.getSubscription(ctx, subjectType, subjectID)
		if err != nil {
			return nil, "", -1, err
		}
		return updated, "", -1, nil
	}

	if !alreadyOnTarget {
		historyID, sub, err = s.changePlanWithMetadata(ctx, subjectType, subjectID, plan, cycle, changedBy, nil)
		if err != nil {
			return nil, "", -1, err
		}
	}
	return sub, historyID, s.downgradeTargetLimits(ctx, sub, newPlanInfo), nil
}

// undoScheduledPlanDowngrade clears a scheduled plan downgrade before it
// ever takes effect, and writes a phase='undone' history row mirroring the
// original 'scheduled' row's from_plan/to_plan/cycle — what was undone, not
// the subscription's current live values, so the pair reads correctly
// without a link column back to the row it undoes.
func (s *service) undoScheduledPlanDowngrade(
	ctx context.Context, subjectType, subjectID, changedBy string,
) (*subscriptionRecord, error) {
	sub, err := s.getSubscription(ctx, subjectType, subjectID)
	if err != nil {
		return nil, err
	}
	if err := s.repo.lockSubscriptionForUpdate(ctx, s.querier(ctx), sub.ID); err != nil {
		return nil, fmt.Errorf("billing.undoScheduledPlanDowngrade: %w", err)
	}
	if sub, err = s.repo.findSubscriptionByID(ctx, s.querier(ctx), sub.ID); err != nil {
		return nil, fmt.Errorf("billing.undoScheduledPlanDowngrade: %w", err)
	}
	// Undoing reissues the pending renewal.
	if err := s.refuseWhileProcessing(ctx, sub); err != nil {
		return nil, fmt.Errorf("billing.undoScheduledPlanDowngrade: %w", err)
	}
	if scheduleLocked(sub) {
		return nil, errAmendmentAlreadyPaid()
	}
	if sub.ScheduledPlan == nil {
		return nil, apperr.Validation("NO_SCHEDULED_DOWNGRADE", "no scheduled plan downgrade to undo")
	}
	if err := s.repo.clearScheduledPlanDowngrade(ctx, s.querier(ctx), sub.ID); err != nil {
		return nil, fmt.Errorf("billing.undoScheduledPlanDowngrade: %w", err)
	}
	phase := historyPhaseUndone
	now := time.Now()
	if _, err := s.repo.insertHistoryWithCycle(ctx, s.querier(ctx), sub.ID, actionDowngrade,
		&sub.Plan, sub.ScheduledPlan, 0, sub.Currency, changedBy, nil, &phase, &now,
		&sub.Cycle, sub.ScheduledCycle); err != nil {
		return nil, fmt.Errorf("billing.undoScheduledPlanDowngrade: %w", err)
	}
	if err := s.afterScheduleChange(ctx, sub); err != nil {
		return nil, fmt.Errorf("billing.undoScheduledPlanDowngrade: %w", err)
	}
	return s.getSubscription(ctx, subjectType, subjectID)
}

// planLimits extracts a plan's raw member limit (-1 meaning unlimited) — the
// base every per-subscription limit calculation starts from before adding
// any addon-derived delta on top.
func planLimits(planInfo *contracts.PlanInfo) (memberLimit int) {
	memberLimit = -1
	if v, ok := planInfo.Limits["members"]; ok {
		memberLimit = v
	}
	return memberLimit
}

func (s *service) downgradeTargetLimits(ctx context.Context, sub *subscriptionRecord, newPlanInfo *contracts.PlanInfo) int {
	memberLimit := planLimits(newPlanInfo)

	if memberLimit >= 0 {
		if deltas, dErr := s.repo.addonLimitDeltas(ctx, s.querier(ctx), sub.ID); dErr == nil {
			memberLimit += deltas["members"]
		}
	}
	return memberLimit
}

// futureOverage is what resolveFutureOveragePreview computes: a
// subscription's member limit once every currently-scheduled amendment
// applies, alongside its current usage — enough for a caller to decide
// whether applying those amendments would put the organization over limit.
type futureOverage struct {
	MemberLimit    int
	CurrentMembers int64
}

// resolveFutureOveragePreview computes sub's future member limit — its
// scheduled_plan if set, else its current plan, plus every attached addon's
// scheduled_quantity if set, else its live quantity — against its current
// usage. It never calls OrganizationCommander.ResolveDowngradeOverage
// itself; the caller decides what to do once it knows whether the future
// state would be over the limit. Shared by the renewal worker (applies
// the scheduled amendments for real) and the billing preview endpoint
// (read-only), so this future-state math exists in exactly one place.
func (s *service) resolveFutureOveragePreview(ctx context.Context, sub *subscriptionRecord) (*futureOverage, error) {
	futurePlan := sub.Plan
	if sub.ScheduledPlan != nil {
		futurePlan = *sub.ScheduledPlan
	}
	planInfo, err := s.subscribedPlanCatalog(ctx, futurePlan)
	if err != nil {
		return nil, fmt.Errorf("billing.resolveFutureOveragePreview: %w", err)
	}
	memberLimit := planLimits(planInfo)

	scheduledAddons, err := s.repo.listScheduledAddonChanges(ctx, s.querier(ctx), sub.ID)
	if err != nil {
		return nil, fmt.Errorf("billing.resolveFutureOveragePreview: %w", err)
	}
	overrides := make(map[string]int, len(scheduledAddons))
	for _, a := range scheduledAddons {
		overrides[a.AddonID] = a.ScheduledQuantity
	}
	futureDeltas, err := s.repo.futureAddonLimitDeltas(ctx, s.querier(ctx), sub.ID, overrides)
	if err != nil {
		return nil, fmt.Errorf("billing.resolveFutureOveragePreview: %w", err)
	}
	if memberLimit >= 0 {
		memberLimit += futureDeltas["members"]
	}

	usages, err := s.repo.listCurrentUsage(ctx, s.querier(ctx), sub.SubjectID)
	if err != nil {
		return nil, fmt.Errorf("billing.resolveFutureOveragePreview: %w", err)
	}
	var currentMembers int64
	for _, u := range usages {
		if u.Metric == "members" {
			currentMembers = u.Value
		}
	}
	return &futureOverage{
		MemberLimit: memberLimit, CurrentMembers: currentMembers,
	}, nil
}
