package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/platform/db"
)

type subscriptionRecord struct {
	ID             string     `json:"id"`
	SubjectType    string     `json:"subject_type"`
	SubjectID      string     `json:"subject_id"`
	Plan           string     `json:"plan"`
	Status         string     `json:"status"`
	Cycle          string     `json:"cycle"`
	Currency       string     `json:"currency"`
	PeriodStart    *time.Time `json:"period_start,omitempty"`
	PeriodEnd      *time.Time `json:"period_end,omitempty"`
	TrialEnd       *time.Time `json:"trial_end,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ScheduledPlan  *string    `json:"scheduled_plan,omitempty"`
	ScheduledCycle *string    `json:"scheduled_cycle,omitempty"`
	// ScheduledRequestedAt is write/scan-only: the API only surfaces a
	// "when was this requested" timestamp on the per-addon row, never on
	// the subscription itself.
	ScheduledRequestedAt *time.Time `json:"-"`
	ScheduledCancelAt    *time.Time `json:"scheduled_cancel_at,omitempty"`
	// ScheduledEffectiveAt is when a scheduled plan downgrade or add-on
	// decrease takes effect: the period end it was scheduled against.
	ScheduledEffectiveAt *time.Time `json:"scheduled_effective_at,omitempty"`
	// GraceUntil is when grace ends while the status is grace, unless a
	// processing payment of the renewal or an extension holds it longer (at most
	// 14 days after period_end). Once grace has ended without a payment it is
	// the moment it did, kept until a Resume is shortened by the days used.
	GraceUntil *time.Time `json:"grace_until,omitempty"`
}

const subsCols = `id, subject_type, subject_id, plan, status, cycle, currency, period_start, period_end, trial_end, created_at, updated_at,
	scheduled_plan, scheduled_cycle, scheduled_requested_at, scheduled_cancel_at, scheduled_effective_at, grace_until`

func (r *repository) findSubscriptionBySubject(
	ctx context.Context, q db.Querier,
	subjectType, subjectID string,
) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	err := q.QueryRow(ctx,
		`SELECT `+subsCols+` FROM billing.subscriptions WHERE subject_type = $1 AND subject_id = $2`,
		subjectType, subjectID,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.findSubscriptionBySubject: %w", err)
	}
	return s, nil
}

// lockSubscriptionForUpdate takes a row lock on the subscription for the
// rest of the caller's transaction. Used by redeemCoupon so two concurrent
// redemptions for the same subscription serialize on the
// check-then-insert (findActiveCouponRedemption + insertCouponRedemption)
// instead of both passing the "no active coupon yet" check and attaching
// two active coupons — there's no way to express "one active redemption"
// as a DB constraint since a redemption's active/exhausted status is
// computed from the coupon's cadence and applied_count, not stored.
func (r *repository) lockSubscriptionForUpdate(ctx context.Context, q db.Querier, subscriptionID string) error {
	db.RequireTx(q)
	var id string
	err := q.QueryRow(ctx, `SELECT id FROM billing.subscriptions WHERE id = $1 FOR UPDATE`, subscriptionID).Scan(&id)
	if err != nil {
		return fmt.Errorf("billing.lockSubscriptionForUpdate: %w", err)
	}
	return nil
}

func (r *repository) insertSubscription(
	ctx context.Context, q db.Querier,
	subjectType, subjectID, plan, cycle, currency string,
) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	now := time.Now()
	periodEnd := now.AddDate(0, 1, 0)
	if cycle == cycleYearly {
		periodEnd = now.AddDate(1, 0, 0)
	}
	err := q.QueryRow(ctx,
		`INSERT INTO billing.subscriptions (subject_type, subject_id, plan, status, cycle, currency, period_start, period_end)
		VALUES ($1, $2, $3, 'active', $4, $5, $6, $7)
		ON CONFLICT (subject_type, subject_id) DO NOTHING
		RETURNING `+subsCols,
		subjectType, subjectID, plan, cycle, currency, now, periodEnd,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.insertSubscription: %w", err)
	}
	return s, nil
}

func (r *repository) insertSubscriptionWithTrial(
	ctx context.Context, q db.Querier,
	subjectType, subjectID, plan, cycle, currency string, trialEnd time.Time,
) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	now := time.Now()
	err := q.QueryRow(ctx,
		`INSERT INTO billing.subscriptions (subject_type, subject_id, plan, status, cycle, currency, period_start, period_end, trial_end)
		VALUES ($1, $2, $3, 'trialing', $4, $5, $6, $7, $7)
		ON CONFLICT (subject_type, subject_id) DO NOTHING
		RETURNING `+subsCols,
		subjectType, subjectID, plan, cycle, currency, now, trialEnd,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.insertSubscriptionWithTrial: %w", err)
	}
	return s, nil
}

func (r *repository) updateSubscriptionPlan(
	ctx context.Context, q db.Querier,
	id, plan, cycle string,
) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	err := q.QueryRow(ctx,
		`UPDATE billing.subscriptions SET plan = $2, cycle = $3, updated_at = now()
		WHERE id = $1 RETURNING `+subsCols,
		id, plan, cycle,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.updateSubscriptionPlan: %w", err)
	}
	return s, nil
}

// updateSubscriptionStatus sets a subscription's status; pgx.ErrNoRows when
// no subscription has that id.
func (r *repository) updateSubscriptionStatus(
	ctx context.Context, q db.Querier,
	id, status string,
) error {
	tag, err := q.Exec(ctx,
		`UPDATE billing.subscriptions SET status = $2, updated_at = now() WHERE id = $1`,
		id, status,
	)
	if err != nil {
		return fmt.Errorf("billing.updateSubscriptionStatus: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("billing.updateSubscriptionStatus: %w", pgx.ErrNoRows)
	}
	return nil
}

// activateTrialImmediately converts a trialing subscription to active right
// now instead of waiting for trial_end: sets a fresh billing period starting
// now and, critically, clears trial_end. Without clearing it, expireIfDue's
// existing trial_end check would still fire at the original trial_end date
// and incorrectly mark this now-active, now-invoiced subscription expired.
func (r *repository) activateTrialImmediately(
	ctx context.Context, q db.Querier,
	id string, periodStart, periodEnd time.Time,
) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	err := q.QueryRow(ctx,
		`UPDATE billing.subscriptions
		SET status = 'active', period_start = $2, period_end = $3, trial_end = NULL, updated_at = now()
		WHERE id = $1 RETURNING `+subsCols,
		id, periodStart, periodEnd,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.activateTrialImmediately: %w", err)
	}
	return s, nil
}

// overdueSubscription is the minimal projection ReconcileOverdueSubscriptions
// needs to re-enqueue a missed expiry check.
type overdueSubscription struct {
	ID          string
	SubjectType string
	SubjectID   string
	IsTrial     bool
	ExpectedEnd time.Time
}

// listOverdueSubscriptions returns every subscription whose scheduled
// SubscriptionCheck should have moved it on but may have been lost: an
// active/trialing/past_due one whose current period end (trial_end for a
// trial, else period_end) is already in the past — past_due is included, it
// relies on that same single check to end at period_end — and one in grace
// that is due to end: its grace is over and no processing payment holds it
// within the processing limit, or its owner cancelled it.
func (r *repository) listOverdueSubscriptions(ctx context.Context, q db.Querier) ([]overdueSubscription, error) {
	rows, err := q.Query(ctx, `
		SELECT s.id, s.subject_type, s.subject_id,
		       s.status = 'trialing' AS is_trial,
		       COALESCE(s.trial_end, s.period_end) AS expected_end
		FROM billing.subscriptions s
		WHERE (s.status IN ('active', 'trialing', 'past_due')
		       AND COALESCE(s.trial_end, s.period_end) < now())
		   OR (s.status = 'grace'
		       AND (s.scheduled_cancel_at IS NOT NULL
		            OR (s.grace_until < now()
		                AND NOT (s.period_end + make_interval(days => $1) > now()
		                         AND EXISTS (
		                             SELECT 1 FROM billing.payment_links pl
		                             JOIN billing.invoices i ON i.id = pl.invoice_id
		                             WHERE i.subscription_id = s.id AND i.status = 'pending'
		                               AND i.kind = ANY($2)
		                               AND `+processingCounts+`)))))`, processingMaxDays, graceHoldKinds)
	if err != nil {
		return nil, fmt.Errorf("billing.listOverdueSubscriptions: %w", err)
	}

	var out []overdueSubscription
	for rows.Next() {
		var s overdueSubscription
		if err := rows.Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.IsTrial, &s.ExpectedEnd); err != nil {
			rows.Close()
			return nil, fmt.Errorf("billing.listOverdueSubscriptions: scan: %w", err)
		}
		out = append(out, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("billing.listOverdueSubscriptions: %w", err)
	}
	return out, nil
}

// listDueSchedules returns every subscription whose schedule
// applyScheduledAtBoundary would apply now, and whose re-send backoff has passed
// (markScheduleResent): the boundary has passed, and the renewal priced from it
// is paid (period_end moved past it) or the subscription expired there. The condition mirrors scheduleDue, so nothing comes back that
// the apply would turn down. Only ID, SubjectType, SubjectID and
// ScheduledEffectiveAt are filled.
func (r *repository) listDueSchedules(ctx context.Context, q db.Querier) ([]subscriptionRecord, error) {
	rows, err := q.Query(ctx, `
		SELECT id, subject_type, subject_id, scheduled_effective_at
		FROM billing.subscriptions
		WHERE scheduled_effective_at < now()
		  AND (status = 'expired'
		       OR (status IN ('active', 'past_due', 'grace') AND period_end > scheduled_effective_at))
		  -- Due again only once its backoff has passed. The slack keeps an hourly
		  -- tick from missing an hour-long backoff by the seconds the tick drifts.
		  AND (schedule_resend_at IS NULL OR schedule_resend_at <= now() + interval '5 minutes')`)
	if err != nil {
		return nil, fmt.Errorf("billing.listDueSchedules: %w", err)
	}

	var out []subscriptionRecord
	for rows.Next() {
		var s subscriptionRecord
		if err := rows.Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.ScheduledEffectiveAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("billing.listDueSchedules: scan: %w", err)
		}
		out = append(out, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("billing.listDueSchedules: %w", err)
	}
	return out, nil
}

func (r *repository) findSubscriptionByID(ctx context.Context, q db.Querier, id string) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	err := q.QueryRow(ctx,
		`SELECT `+subsCols+` FROM billing.subscriptions WHERE id = $1`, id,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.findSubscriptionByID: %w", err)
	}
	return s, nil
}

// updateSubscriptionPlanAndPeriod changes plan, cycle and period together.
// It deliberately never writes status: a plan change alone must not
// reactivate a subscription or clear a past_due one — only a paid invoice
// does that.
func (r *repository) updateSubscriptionPlanAndPeriod(
	ctx context.Context, q db.Querier,
	id, plan, cycle string, periodStart, periodEnd time.Time,
) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	err := q.QueryRow(ctx,
		`UPDATE billing.subscriptions SET plan = $2, cycle = $3, period_start = $4, period_end = $5, updated_at = now()
		WHERE id = $1 RETURNING `+subsCols,
		id, plan, cycle, periodStart, periodEnd,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.updateSubscriptionPlanAndPeriod: %w", err)
	}
	return s, nil
}

// countSubscriptionsBySubjectIDs counts subscriptions belonging to any of
// the given organization subject IDs. The
// caller resolves owned organization IDs via
// contracts.OrganizationReader.ListOwnedOrganizationIDs first.
func (r *repository) countSubscriptionsBySubjectIDs(ctx context.Context, q db.Querier, subjectIDs []string) (int, error) {
	if len(subjectIDs) == 0 {
		return 0, nil
	}
	var count int
	err := q.QueryRow(ctx, `
		SELECT COUNT(*) FROM billing.subscriptions
		WHERE subject_type = 'organization' AND subject_id = ANY($1)`,
		subjectIDs,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("billing.countSubscriptionsBySubjectIDs: %w", err)
	}
	return count, nil
}

func (r *repository) updateSubscriptionPeriod(
	ctx context.Context, q db.Querier,
	id string, periodStart, periodEnd time.Time,
) error {
	_, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET period_start = $2, period_end = $3, updated_at = now()
		WHERE id = $1`,
		id, periodStart, periodEnd,
	)
	if err != nil {
		return fmt.Errorf("billing.updateSubscriptionPeriod: %w", err)
	}
	return nil
}

// clearTrialEndAndUpdatePeriod sets the period and clears trial_end in one
// statement — used when a subscription is definitively leaving the trialing
// state (a paid reactivation after expiry or cancellation). The shared
// updateSubscriptionPeriod leaves trial_end alone for callers that roll a
// period forward without leaving a trial. grace_until is cleared with it: the
// caller has already shortened the period by the grace days it recorded.
func (r *repository) clearTrialEndAndUpdatePeriod(
	ctx context.Context, q db.Querier,
	id string, periodStart, periodEnd time.Time,
) error {
	_, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET period_start = $2, period_end = $3, trial_end = NULL, grace_until = NULL, updated_at = now()
		WHERE id = $1`,
		id, periodStart, periodEnd,
	)
	if err != nil {
		return fmt.Errorf("billing.clearTrialEndAndUpdatePeriod: %w", err)
	}
	return nil
}

// enterGrace moves a subscription whose period ended unpaid into grace, which
// ends at graceUntil.
func (r *repository) enterGrace(ctx context.Context, q db.Querier, id string, graceUntil time.Time) error {
	if _, err := q.Exec(ctx, `
		UPDATE billing.subscriptions SET status = 'grace', grace_until = $2, updated_at = now() WHERE id = $1`,
		id, graceUntil); err != nil {
		return fmt.Errorf("billing.enterGrace: %w", err)
	}
	return nil
}

// leaveGrace returns a subscription in grace to active once a payment covers
// its period. A grace that began at a trial's end leaves the trial with it.
func (r *repository) leaveGrace(ctx context.Context, q db.Querier, id string) error {
	if _, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET status = 'active', trial_end = NULL, grace_until = NULL, updated_at = now()
		WHERE id = $1 AND status = 'grace'`, id); err != nil {
		return fmt.Errorf("billing.leaveGrace: %w", err)
	}
	return nil
}

// endGrace records that a subscription's grace ended unpaid at endedAt, as its
// status moves on to an ended one.
func (r *repository) endGrace(ctx context.Context, q db.Querier, id, status string, endedAt time.Time) error {
	if _, err := q.Exec(ctx, `
		UPDATE billing.subscriptions SET status = $2, grace_until = $3, updated_at = now()
		WHERE id = $1 AND status = 'grace'`, id, status, endedAt); err != nil {
		return fmt.Errorf("billing.endGrace: %w", err)
	}
	return nil
}

// updateSubscriptionCycleAndPeriod mirrors updateSubscriptionPeriod but also
// sets cycle, atomically in the same statement — used by the extend
// switch-to-annual path so the cycle conversion and the period extension it
// pays for always land together.
func (r *repository) updateSubscriptionCycleAndPeriod(
	ctx context.Context, q db.Querier,
	id, cycle string, periodStart, periodEnd time.Time,
) error {
	_, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET cycle = $2, period_start = $3, period_end = $4, updated_at = now()
		WHERE id = $1`,
		id, cycle, periodStart, periodEnd,
	)
	if err != nil {
		return fmt.Errorf("billing.updateSubscriptionCycleAndPeriod: %w", err)
	}
	return nil
}

// schedulePlanDowngrade records a future plan/cycle change on an active
// subscription without touching its live plan/cycle — the renewal worker
// applies it later via applyScheduledPlanDowngrade. Re-scheduling overwrites
// whatever was previously scheduled (latest-wins, no history of prior
// schedule attempts kept here).
func (r *repository) schedulePlanDowngrade(ctx context.Context, q db.Querier, subscriptionID, plan, cycle string) error {
	_, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET scheduled_plan = $2, scheduled_cycle = $3, scheduled_requested_at = now(), updated_at = now()
		WHERE id = $1`,
		subscriptionID, plan, cycle,
	)
	if err != nil {
		return fmt.Errorf("billing.schedulePlanDowngrade: %w", err)
	}
	return nil
}

// clearScheduledPlanDowngrade undoes a scheduled plan downgrade — the live
// plan/cycle are never touched, since the scheduled values never applied.
func (r *repository) clearScheduledPlanDowngrade(ctx context.Context, q db.Querier, subscriptionID string) error {
	_, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET scheduled_plan = NULL, scheduled_cycle = NULL, scheduled_requested_at = NULL, updated_at = now()
		WHERE id = $1`,
		subscriptionID,
	)
	if err != nil {
		return fmt.Errorf("billing.clearScheduledPlanDowngrade: %w", err)
	}
	return nil
}

// applyScheduledPlanDowngrade moves a scheduled plan/cycle into the live
// columns and clears the schedule, in one statement. The WHERE guard makes
// this a safe no-op (pgx.ErrNoRows) when nothing is scheduled — the caller
// must treat that as "nothing to do", not an error.
func (r *repository) applyScheduledPlanDowngrade(ctx context.Context, q db.Querier, subscriptionID string) (*subscriptionRecord, error) {
	s := new(subscriptionRecord)
	err := q.QueryRow(ctx, `
		UPDATE billing.subscriptions
		SET plan = scheduled_plan, cycle = scheduled_cycle,
		    scheduled_plan = NULL, scheduled_cycle = NULL, scheduled_requested_at = NULL,
		    updated_at = now()
		WHERE id = $1 AND scheduled_plan IS NOT NULL
		RETURNING `+subsCols,
		subscriptionID,
	).Scan(&s.ID, &s.SubjectType, &s.SubjectID, &s.Plan, &s.Status,
		&s.Cycle, &s.Currency, &s.PeriodStart, &s.PeriodEnd, &s.TrialEnd, &s.CreatedAt, &s.UpdatedAt,
		&s.ScheduledPlan, &s.ScheduledCycle, &s.ScheduledRequestedAt, &s.ScheduledCancelAt, &s.ScheduledEffectiveAt, &s.GraceUntil)
	if err != nil {
		return nil, fmt.Errorf("billing.applyScheduledPlanDowngrade: %w", err)
	}
	return s, nil
}

// scheduleCancellation marks an active subscription to terminate at
// renewal. It deliberately does not clear scheduled_plan/scheduled_cycle —
// the caller clears those (and every scheduled addon change) explicitly in
// the same transaction, so the "cancellation supersedes everything else"
// behavior is visible at the call site rather than hidden in here.
func (r *repository) scheduleCancellation(ctx context.Context, q db.Querier, subscriptionID string) error {
	_, err := q.Exec(ctx, `
		UPDATE billing.subscriptions SET scheduled_cancel_at = now(), updated_at = now() WHERE id = $1`,
		subscriptionID,
	)
	if err != nil {
		return fmt.Errorf("billing.scheduleCancellation: %w", err)
	}
	return nil
}

// clearScheduledCancellation undoes a scheduled cancellation. status is
// untouched — it was never changed by scheduling the cancellation in the
// first place.
func (r *repository) clearScheduledCancellation(ctx context.Context, q db.Querier, subscriptionID string) error {
	_, err := q.Exec(ctx, `
		UPDATE billing.subscriptions SET scheduled_cancel_at = NULL, updated_at = now() WHERE id = $1`,
		subscriptionID,
	)
	if err != nil {
		return fmt.Errorf("billing.clearScheduledCancellation: %w", err)
	}
	return nil
}

// updateTrialEnd moves a trial's end and its period's end together: a trial's
// period ends when the trial does.
func (r *repository) updateTrialEnd(ctx context.Context, q db.Querier, subscriptionID string, trialEnd time.Time) error {
	if _, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET trial_end = $2, period_end = $2, updated_at = now()
		WHERE id = $1 AND status = 'trialing'`,
		subscriptionID, trialEnd); err != nil {
		return fmt.Errorf("billing.updateTrialEnd: %w", err)
	}
	return nil
}

// syncScheduledEffectiveAt keeps scheduled_effective_at in line with what is
// scheduled: kept when already set, the current period_end when an amendment
// is newly scheduled, and cleared when nothing is scheduled any more. It
// returns the value it left.
func (r *repository) syncScheduledEffectiveAt(ctx context.Context, q db.Querier, subscriptionID string) (*time.Time, error) {
	var effective *time.Time
	err := q.QueryRow(ctx, `
		UPDATE billing.subscriptions s
		SET scheduled_effective_at = CASE
		        WHEN s.scheduled_plan IS NOT NULL OR EXISTS (
		            SELECT 1 FROM billing.subscription_addons sa
		            WHERE sa.subscription_id = s.id AND sa.scheduled_quantity IS NOT NULL)
		        THEN COALESCE(s.scheduled_effective_at, s.period_end)
		    END,
		    schedule_resend_count = 0,
		    schedule_resend_at = NULL,
		    updated_at = now()
		WHERE s.id = $1
		RETURNING s.scheduled_effective_at`, subscriptionID).Scan(&effective)
	if err != nil {
		return nil, fmt.Errorf("billing.syncScheduledEffectiveAt: %w", err)
	}
	return effective, nil
}

// moveScheduledEffectiveAt points a waiting schedule at a new boundary, when
// what moved period_end (an extension) was not priced from it.
func (r *repository) moveScheduledEffectiveAt(ctx context.Context, q db.Querier, subscriptionID string, effective time.Time) error {
	if _, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET scheduled_effective_at = $2, schedule_resend_count = 0, schedule_resend_at = NULL, updated_at = now()
		WHERE id = $1 AND scheduled_effective_at IS NOT NULL`, subscriptionID, effective); err != nil {
		return fmt.Errorf("billing.moveScheduledEffectiveAt: %w", err)
	}
	return nil
}

// markScheduleResent records that the reconcile re-sent a due schedule's apply,
// and holds the next re-send off for twice as long as the last: 1h, 2h, 4h, 8h,
// 16h, then a day. A schedule whose apply fails every time would otherwise
// dead-letter again every hour. The shift is capped so the interval cannot
// overflow however long a schedule stays stuck. It matches the boundary that was
// listed, so a schedule whose boundary moved or cleared since is left alone.
func (r *repository) markScheduleResent(ctx context.Context, q db.Querier, subscriptionID string, effective time.Time) error {
	if _, err := q.Exec(ctx, `
		UPDATE billing.subscriptions
		SET schedule_resend_at = now() + least(make_interval(hours => 1 << least(schedule_resend_count, 5)), interval '24 hours'),
		    schedule_resend_count = schedule_resend_count + 1
		WHERE id = $1 AND scheduled_effective_at = $2`, subscriptionID, effective); err != nil {
		return fmt.Errorf("billing.markScheduleResent: %w", err)
	}
	return nil
}
