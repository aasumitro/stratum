package organization

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/platform/apperr"
	"github.com/aasumitro/stratum/internal/platform/db"
)

// listMembers stitches membership rows with profile data (email/full_name/
// avatar_url) resolved in one batch call. A missing userReader (or a lookup
// failure) fails open — members are returned with profile fields omitted
// rather than the whole list erroring out, same nil-safe convention as
// every other optional cross-module dependency in this codebase.
func (s *service) listMembers(ctx context.Context, organizationID string, withMFA bool) ([]memberView, error) {
	var rows []membershipRecord
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, q db.Querier) error {
		var err error
		rows, err = s.repo.listMembers(ctx, q, organizationID)
		return err
	})
	if err != nil {
		return nil, apperr.Internal("MEMBERS_FETCH_FAILED", "failed to list members", err)
	}

	var profiles map[string]contracts.UserInfo
	if s.userReader != nil {
		authSubs := make([]string, len(rows))
		for i, r := range rows {
			authSubs[i] = r.AuthSub
		}
		// Outside the transaction above: the account reader takes its own
		// connection, and a transaction must never wait on a second one from
		// its own pool.
		profiles, _ = s.userReader.GetUsersByAuthSubs(ctx, authSubs)
	}

	out := make([]memberView, len(rows))
	for i, r := range rows {
		mv := memberView{ID: r.ID, OrganizationID: r.OrganizationID, AuthSub: r.AuthSub, Role: r.Role, Status: r.Status, JoinedAt: r.JoinedAt}
		if p, ok := profiles[r.AuthSub]; ok {
			if p.Email != "" {
				mv.Email = &p.Email
			}
			if p.Name != "" {
				mv.FullName = &p.Name
			}
			if p.AvatarURL != "" {
				mv.AvatarURL = &p.AvatarURL
			}
			if withMFA {
				mv.MFAEnabled = &p.MFAEnabled
			}
		}
		out[i] = mv
	}
	return out, nil
}

// removeAllMemberships removes all of a user's memberships, or none: if the
// user still owns an organization that is not deleted (made owner after the
// account-deletion request was checked), the transaction rolls back with
// contracts.ErrOwnsActiveOrganization. It spans every organization the user
// belongs to, so it is scoped to the user (app.auth_sub), not to one
// organization.
func (s *service) removeAllMemberships(ctx context.Context, authSub string) error {
	return db.WithAuthTx(ctx, s.pool, authSub, func(ctx context.Context, q db.Querier) error {
		kept, err := s.repo.removeAllMemberships(ctx, q, authSub)
		if err != nil {
			return err
		}
		if kept > 0 {
			return contracts.ErrOwnsActiveOrganization
		}
		return nil
	})
}

// organizationOwner reads organizationID's owner in its own scoped
// transaction — the guard every member mutation runs before its own write.
func (s *service) organizationOwner(ctx context.Context, organizationID string) (owner string, err error) {
	err = db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, q db.Querier) error {
		owner, err = s.repo.getOrganizationOwner(ctx, q, organizationID)
		return err
	})
	return owner, err
}

func (s *service) addMember(
	ctx context.Context, organizationID, authSub, role string,
) (rec *membershipRecord, err error) {
	if role != contracts.RoleAdmin && role != contracts.RoleMember {
		return nil, apperr.Validation("INVALID_ROLE", "role must be admin or member")
	}
	if ownerSub, err := s.organizationOwner(ctx, organizationID); err == nil && ownerSub == authSub {
		return nil, apperr.Validation("CANNOT_MODIFY_OWNER", "cannot change the owner's role")
	}

	defer func() {
		if err == nil {
			return
		}
		rec = nil
		switch {
		case errors.Is(err, ErrPlanLimitReached):
			err = apperr.Validation("PLAN_LIMIT_REACHED", "member limit reached for your current plan")
		case isUniqueViolation(err):
			err = apperr.Conflict("MEMBER_EXISTS", "member already exists")
		default:
			err = apperr.Internal("MEMBER_ADD_FAILED", "failed to add member", err)
		}
	}()

	err = db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		if lockErr := s.repo.lockOrganizationForUpdate(ctx, tx, organizationID); lockErr != nil {
			return lockErr
		}
		if limitErr := s.checkMemberLimitLocked(ctx, tx, organizationID); limitErr != nil {
			return limitErr
		}
		var insertErr error
		rec, insertErr = s.repo.insertMembership(ctx, tx, organizationID, authSub, role)
		return insertErr
	})
	if err != nil {
		return nil, fmt.Errorf("organization.addMember: %w", err)
	}
	s.syncMemberUsage(ctx, organizationID)
	return rec, nil
}

func (s *service) removeMember(ctx context.Context, organizationID, authSub string) error {
	if ownerSub, err := s.organizationOwner(ctx, organizationID); err == nil && ownerSub == authSub {
		return apperr.Forbidden("CANNOT_REMOVE_OWNER", "cannot remove the organization owner")
	}
	var removed bool
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		var err error
		removed, err = s.repo.deleteMembership(ctx, tx, organizationID, authSub)
		if err != nil || !removed {
			return err
		}
		return events.Enqueue(ctx, tx, events.ExchangeOrganization, events.RoutingKeyMemberRemoved, "organization", organizationID,
			events.MemberRemoved{OrganizationID: organizationID, AuthSub: authSub})
	})
	if err != nil {
		return apperr.Internal("MEMBER_REMOVE_FAILED", "failed to remove member", err)
	}
	if !removed {
		return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", nil)
	}
	s.syncMemberUsage(ctx, organizationID)
	return nil
}

func (s *service) updateMemberRole(ctx context.Context, organizationID, authSub, role string) error {
	if role != contracts.RoleAdmin && role != contracts.RoleMember {
		return apperr.Validation("INVALID_ROLE", "role must be admin or member")
	}
	var updated bool
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		// The owner is checked under the organization lock a transfer takes, so a
		// transfer cannot make this member the owner between the check and the change.
		owner, err := s.repo.lockOrganizationOwner(ctx, tx, organizationID)
		if err != nil {
			return err
		}
		if owner == authSub {
			return apperr.Validation("CANNOT_MODIFY_OWNER", "cannot change the owner's role")
		}
		updated, err = s.repo.updateNonOwnerRole(ctx, tx, organizationID, authSub, role)
		if err != nil || !updated {
			return err
		}
		return events.Enqueue(ctx, tx, events.ExchangeOrganization, events.RoutingKeyMemberRoleChanged, "organization", organizationID,
			events.MemberRoleChanged{OrganizationID: organizationID, AuthSub: authSub, Role: role})
	})
	if err != nil {
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return err
		}
		return apperr.Internal("MEMBER_ROLE_UPDATE_FAILED", "failed to update member role", err)
	}
	if !updated {
		return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", nil)
	}
	return nil
}

// getMemberAccess backs the organization middleware's authorization lookup
// (via contracts.OrganizationReader), which runs before any organization
// scope exists — so it reads through the unscoped pool, by its explicit
// (organization, member) predicate.
func (s *service) getMemberAccess(ctx context.Context, organizationID, authSub string) (contracts.Access, error) {
	role, grants, err := s.repo.getMemberAccess(ctx, s.unscoped(), organizationID, authSub)
	if err != nil {
		return contracts.Access{}, err
	}
	return newAccess(role, grants), nil
}

// suspendMember revokes a member's access to one organization without
// deleting the membership row — role, join date, and identity survive. The
// seat is freed (countActiveMembers excludes suspended rows), so
// syncMemberUsage reports the lower count to billing. The owner can never be
// the target.
func (s *service) suspendMember(ctx context.Context, organizationID, authSub string) error {
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		// Checked under the organization lock a transfer takes, so a transfer
		// cannot make this member the owner between the check and the suspension.
		owner, err := s.repo.lockOrganizationOwner(ctx, tx, organizationID)
		if err != nil {
			return err
		}
		if owner == authSub {
			return apperr.Forbidden("CANNOT_SUSPEND_OWNER", "cannot suspend the organization owner")
		}
		updated, err := s.repo.setMemberStatus(ctx, tx, organizationID, authSub, "suspended", "active")
		if err != nil {
			return err
		}
		if !updated {
			st, sErr := s.repo.getMemberStatus(ctx, tx, organizationID, authSub)
			if sErr != nil {
				return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", nil)
			}
			if st == "suspended" {
				return apperr.Conflict("MEMBER_ALREADY_SUSPENDED", "member is already suspended")
			}
			return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", nil)
		}
		return events.Enqueue(ctx, tx, events.ExchangeOrganization, events.RoutingKeyMemberSuspended, "organization", organizationID,
			events.MemberSuspended{OrganizationID: organizationID, AuthSub: authSub})
	})
	if err != nil {
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return err
		}
		return apperr.Internal("MEMBER_SUSPEND_FAILED", "failed to suspend member", err)
	}

	s.syncMemberUsage(ctx, organizationID)
	return nil
}

// reinstateMember restores a suspended member's access. Because reinstating
// re-consumes a seat, it re-runs the plan member-limit check under the
// organization row lock (an org that downgraded while the member was
// suspended may now be at its cap) — over the limit, the member stays
// suspended and the caller gets PLAN_LIMIT_REACHED, never a partial state.
func (s *service) reinstateMember(ctx context.Context, organizationID, authSub string) error {
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		if lockErr := s.repo.lockOrganizationForUpdate(ctx, tx, organizationID); lockErr != nil {
			return lockErr
		}
		if limitErr := s.checkMemberLimitLocked(ctx, tx, organizationID); limitErr != nil {
			return limitErr
		}
		updated, err := s.repo.setMemberStatus(ctx, tx, organizationID, authSub, "active", "suspended")
		if err != nil {
			return err
		}
		if !updated {
			st, sErr := s.repo.getMemberStatus(ctx, tx, organizationID, authSub)
			if sErr != nil {
				return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", nil)
			}
			if st == "active" {
				return apperr.Conflict("MEMBER_NOT_SUSPENDED", "member is not suspended")
			}
			return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", nil)
		}
		return events.Enqueue(ctx, tx, events.ExchangeOrganization, events.RoutingKeyMemberReinstated, "organization", organizationID,
			events.MemberReinstated{OrganizationID: organizationID, AuthSub: authSub})
	})
	if err != nil {
		if errors.Is(err, ErrPlanLimitReached) {
			return apperr.Validation("PLAN_LIMIT_REACHED", "member limit reached for your current plan")
		}
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return err
		}
		return apperr.Internal("MEMBER_REINSTATE_FAILED", "failed to reinstate member", err)
	}

	s.syncMemberUsage(ctx, organizationID)
	return nil
}

// checkMemberLimitLocked re-checks the organization's plan member limit
// against a live count from q, not the async billing.usage cache
// CheckUsageLimit normally reads for cheap, non-authoritative checks. Call
// only while holding organizationID's row lock (lockOrganizationForUpdate)
// so two concurrent callers serialize on this check instead of both reading
// "under limit" and both inserting past the plan's seat limit. Fails open
// (no billingReader, a lookup error, or an unlimited plan) the same way
// every other optional billingReader call in this module does.
func (s *service) checkMemberLimitLocked(ctx context.Context, q db.Querier, organizationID string) error {
	if s.billingReader == nil {
		return nil
	}
	_, limit, err := s.billingReader.CheckUsageLimit(ctx, organizationID, "members")
	if err != nil || limit < 0 {
		return nil
	}
	current, err := s.repo.countActiveMembers(ctx, q, organizationID)
	if err != nil {
		return fmt.Errorf("organization.checkMemberLimitLocked: %w", err)
	}
	if current >= int64(limit) {
		return ErrPlanLimitReached
	}
	return nil
}

// syncMemberUsage records the current active-member count for organizationID
// as a fire-and-forget background op. Failures are logged (not silently
// dropped) so usage drift stays visible in the logs — it self-corrects on
// the next mutation, but an operator should still be able to spot a
// persistently failing sync.
func (s *service) syncMemberUsage(ctx context.Context, organizationID string) {
	if s.billingWriter == nil {
		return
	}
	// Clear any transaction stashed in ctx before it crosses into this
	// goroutine — context.WithoutCancel keeps every value on the parent
	// context, and a transaction is only safe for the caller's own
	// goroutine to use. Without this, RecordUsage below (a cross-module
	// call back into billing) can pick up the caller's still-in-flight
	// transaction via QuerierFromContext and use it concurrently with the
	// caller, corrupting pgx's per-connection statement cache.
	ctx = db.WithoutQuerier(context.WithoutCancel(ctx))
	go func() {
		// Bounds the background write so a congested DB connection or a
		// hanging cross-module billing call can't leak this goroutine
		// indefinitely — context.WithoutCancel alone has no deadline.
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var count int64
		err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, q db.Querier) error {
			var err error
			count, err = s.repo.countActiveMembers(ctx, q, organizationID)
			return err
		})
		if err != nil {
			slog.Error("syncMemberUsage: count active members failed",
				"organization_id", organizationID, "error", err)
			return
		}
		if err := s.billingWriter.RecordUsage(ctx, organizationID, "members", count); err != nil {
			slog.Error("syncMemberUsage: record usage failed",
				"organization_id", organizationID, "count", count, "error", err)
		}
	}()
}

// The refusals leaveOrganization and transferOwnership answer with. A membership
// that is already gone is a 404; any other failure is internal, a 500 whose cause
// is logged and never shown to the caller.
var (
	errOwnerCannotLeave        = errors.New("owner cannot leave — transfer ownership first")
	errTransferTargetNotMember = errors.New("target user is not an active member")
	errTransferTargetIsOwner   = errors.New("target is already the owner")
	errOwnershipChanged        = errors.New("the organization's owner changed — reload and try again")
)

// classifyLeaveError maps a leaveOrganization failure to its response.
func classifyLeaveError(err error) error {
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	switch {
	case errors.Is(err, errOwnerCannotLeave):
		return apperr.Validation("OWNER_CANNOT_LEAVE", errOwnerCannotLeave.Error())
	case errors.Is(err, pgx.ErrNoRows):
		// The caller stopped being a member after the organization middleware
		// checked: there is no membership left to remove.
		return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", err)
	default:
		return apperr.Internal("ORGANIZATION_LEAVE_FAILED", "failed to leave the organization", err)
	}
}

// classifyTransferError maps a transferOwnership failure to its response.
func classifyTransferError(err error) error {
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	switch {
	case errors.Is(err, errTransferTargetNotMember):
		return apperr.Validation("TRANSFER_TARGET_NOT_MEMBER", errTransferTargetNotMember.Error())
	case errors.Is(err, errTransferTargetIsOwner):
		return apperr.Validation("TRANSFER_TARGET_ALREADY_OWNER", errTransferTargetIsOwner.Error())
	case errors.Is(err, errOwnershipChanged):
		return apperr.Conflict("OWNERSHIP_CHANGED", errOwnershipChanged.Error())
	default:
		return apperr.Internal("OWNERSHIP_TRANSFER_FAILED", "failed to transfer ownership", err)
	}
}

func (s *service) leaveOrganization(ctx context.Context, organizationID, authSub string) (err error) {
	defer func() {
		if err != nil {
			err = classifyLeaveError(err)
		}
	}()

	err = db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, q db.Querier) error {
		role, err := s.repo.getMemberRole(ctx, q, organizationID, authSub)
		if err != nil {
			return fmt.Errorf("organization.leaveOrganization: %w", err)
		}
		if role == contracts.RoleOwner {
			return errOwnerCannotLeave
		}
		deleted, err := s.repo.deleteMembership(ctx, q, organizationID, authSub)
		if err != nil {
			return fmt.Errorf("organization.leaveOrganization: %w", err)
		}
		if deleted {
			return nil
		}
		// The membership changed between the read and the delete: a transfer
		// made the caller the owner (the delete skips the owner), or they were
		// removed. Report what it is now rather than a leave that did not happen.
		role, err = s.repo.getMemberRole(ctx, q, organizationID, authSub)
		switch {
		case err != nil:
			return fmt.Errorf("organization.leaveOrganization: %w", err)
		case role == contracts.RoleOwner:
			return errOwnerCannotLeave
		default:
			return fmt.Errorf("organization.leaveOrganization: membership of %s was not removed", authSub)
		}
	})
	if err != nil {
		return err
	}
	s.syncMemberUsage(ctx, organizationID)
	return nil
}

func (s *service) transferOwnership(ctx context.Context, organizationID, currentOwner, newOwnerAuthSub string) (err error) {
	defer func() {
		if err != nil {
			err = classifyTransferError(err)
		}
	}()

	return db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		// The organization row lock serializes changes of ownership: two
		// transfers at once would otherwise both commit and leave two owners.
		// The caller's owner role was read before the lock (and may be cached),
		// so the owner is checked again under it.
		owner, err := s.repo.lockOrganizationOwner(ctx, tx, organizationID)
		if err != nil {
			return fmt.Errorf("organization.transferOwnership: %w", err)
		}
		if owner != currentOwner {
			return errOwnershipChanged
		}
		// The target's membership is locked too, so it cannot be suspended or
		// removed between this check and the promotion below.
		role, err := s.repo.lockActiveMemberRole(ctx, tx, organizationID, newOwnerAuthSub)
		if errors.Is(err, pgx.ErrNoRows) {
			return errTransferTargetNotMember
		}
		if err != nil {
			return fmt.Errorf("organization.transferOwnership: %w", err)
		}
		if role == contracts.RoleOwner {
			return errTransferTargetIsOwner
		}
		if err := s.repo.updateOrganizationOwner(ctx, tx, organizationID, newOwnerAuthSub); err != nil {
			return fmt.Errorf("organization.transferOwnership: %w", err)
		}
		demoted, err := s.repo.updateMemberRole(ctx, tx, organizationID, currentOwner, contracts.RoleAdmin)
		if err != nil {
			return fmt.Errorf("organization.transferOwnership: %w", err)
		}
		if !demoted {
			return fmt.Errorf("organization.transferOwnership: owner %s has no membership row", currentOwner)
		}
		// The target's row is locked above, so this always updates it; refusing
		// otherwise keeps a non-member from ever being named owner.
		promoted, err := s.repo.updateMemberRole(ctx, tx, organizationID, newOwnerAuthSub, contracts.RoleOwner)
		if err != nil {
			return fmt.Errorf("organization.transferOwnership: %w", err)
		}
		if !promoted {
			return errTransferTargetNotMember
		}
		// The owner holds every capability, so grants would only lie dormant and come back
		// when ownership moves on.
		if err := s.repo.deleteMemberGrants(ctx, tx, organizationID, newOwnerAuthSub); err != nil {
			return fmt.Errorf("organization.transferOwnership: %w", err)
		}
		return events.Enqueue(ctx, tx, events.ExchangeOrganization, events.RoutingKeyOwnershipTransferred, "organization", organizationID,
			events.OwnershipTransferred{OrganizationID: organizationID, PreviousOwner: currentOwner, NewOwner: newOwnerAuthSub})
	})
}
