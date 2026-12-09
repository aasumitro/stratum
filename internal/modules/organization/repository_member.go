package organization

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/platform/db"
)

type membershipRecord struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organization_id"`
	AuthSub        string    `json:"auth_sub"`
	Role           string    `json:"role"`
	Status         string    `json:"status"`
	JoinedAt       time.Time `json:"joined_at"`
}

// memberView enriches a membership row with profile data from account.users.
type memberView struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organization_id"`
	AuthSub        string    `json:"auth_sub"`
	Role           string    `json:"role"`
	Status         string    `json:"status"`
	JoinedAt       time.Time `json:"joined_at"`
	Email          *string   `json:"email,omitempty"`
	FullName       *string   `json:"full_name,omitempty"`
	AvatarURL      *string   `json:"avatar_url,omitempty"`
	// MFAEnabled is set only for an owner or admin caller, so they can see who
	// a require-MFA policy would shut out; members never see it.
	MFAEnabled *bool `json:"mfa_enabled,omitempty"`
}

// findFirstOrganizationIDByMember returns the earliest-joined organization for
// authSub, or "" (pgx.ErrNoRows) if they belong to none. Used to anchor personal
// notifications that have no organization context of their own.
func (r *repository) findFirstOrganizationIDByMember(ctx context.Context, q db.Querier, authSub string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `
		SELECT t.id
		FROM organization.organizations t
		JOIN organization.memberships m ON m.organization_id = t.id
		WHERE m.auth_sub = $1 AND t.status != 'deleted'
		ORDER BY m.joined_at
		LIMIT 1`,
		authSub,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("organization.findFirstOrganizationIDByMember: %w", err)
	}
	return id, nil
}

func (r *repository) insertOwnerMembership(ctx context.Context, q db.Querier, organizationID, authSub string) error {
	_, err := q.Exec(ctx, `
		INSERT INTO organization.memberships (organization_id, auth_sub, role)
		VALUES ($1, $2, 'owner')
		ON CONFLICT (organization_id, auth_sub) DO NOTHING`,
		organizationID, authSub,
	)
	if err != nil {
		return fmt.Errorf("organization.insertOwnerMembership: %w", err)
	}
	return nil
}

// removeAllMemberships deletes every membership row for a user across all
// organizations — used by the GDPR account-deletion flow, not by any
// single-organization membership management route — except the owner
// membership of an organization that is not deleted, so no organization loses
// its owner. The filter is part of the DELETE, so a transfer that makes the
// user an owner concurrently is re-checked on that row. It reports how many
// owner memberships it kept, counted with the same filter, so a membership
// added meanwhile for another organization is not taken for one.
func (r *repository) removeAllMemberships(ctx context.Context, q db.Querier, authSub string) (int, error) {
	if _, err := q.Exec(ctx, `
		DELETE FROM organization.memberships m
		WHERE m.auth_sub = $1
		  AND NOT (m.role = 'owner' AND EXISTS (
		      SELECT 1 FROM organization.organizations o
		      WHERE o.id = m.organization_id AND o.status <> 'deleted'))`, authSub); err != nil {
		return 0, fmt.Errorf("organization.removeAllMemberships: %w", err)
	}
	var kept int
	if err := q.QueryRow(ctx, `
		SELECT count(*) FROM organization.memberships m
		WHERE m.auth_sub = $1
		  AND m.role = 'owner' AND EXISTS (
		      SELECT 1 FROM organization.organizations o
		      WHERE o.id = m.organization_id AND o.status <> 'deleted')`, authSub).Scan(&kept); err != nil {
		return 0, fmt.Errorf("organization.removeAllMemberships: count kept: %w", err)
	}
	return kept, nil
}

func (r *repository) listMembers(ctx context.Context, q db.Querier, organizationID string) ([]membershipRecord, error) {
	rows, err := q.Query(ctx, `
		SELECT id, organization_id, auth_sub, role, status, joined_at
		FROM organization.memberships
		WHERE organization_id = $1
		ORDER BY joined_at`,
		organizationID,
	)
	if err != nil {
		return nil, fmt.Errorf("organization.listMembers: %w", err)
	}
	defer rows.Close()

	var out []membershipRecord
	for rows.Next() {
		var m membershipRecord
		if err := rows.Scan(&m.ID, &m.OrganizationID, &m.AuthSub, &m.Role, &m.Status, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("organization.listMembers: scan: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("organization.listMembers: %w", err)
	}
	return out, nil
}

func (r *repository) listMemberAuthSubs(ctx context.Context, q db.Querier, organizationID string) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT auth_sub FROM organization.memberships WHERE organization_id = $1 AND status = 'active'`,
		organizationID,
	)
	if err != nil {
		return nil, fmt.Errorf("organization.listMemberAuthSubs: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var sub string
		if err := rows.Scan(&sub); err != nil {
			return nil, fmt.Errorf("organization.listMemberAuthSubs: scan: %w", err)
		}
		out = append(out, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("organization.listMemberAuthSubs: %w", err)
	}
	return out, nil
}

func (r *repository) insertMembership(
	ctx context.Context, q db.Querier,
	organizationID, authSub, role string,
) (*membershipRecord, error) {
	m := new(membershipRecord)
	err := q.QueryRow(ctx, `
		INSERT INTO organization.memberships (organization_id, auth_sub, role)
		VALUES ($1, $2, $3)
		RETURNING id, organization_id, auth_sub, role, joined_at`,
		organizationID, authSub, role,
	).Scan(&m.ID, &m.OrganizationID, &m.AuthSub, &m.Role, &m.JoinedAt)
	if err != nil {
		return nil, fmt.Errorf("organization.insertMembership: %w", err)
	}
	return m, nil
}

// deleteMembership reports whether a row was actually removed, so a caller
// can tell a real removal apart from a no-op delete of a membership that was
// already gone.
func (r *repository) deleteMembership(ctx context.Context, q db.Querier, organizationID, authSub string) (bool, error) {
	tag, err := q.Exec(ctx, `
		DELETE FROM organization.memberships WHERE organization_id = $1 AND auth_sub = $2 AND role != 'owner'`,
		organizationID, authSub,
	)
	if err != nil {
		return false, fmt.Errorf("organization.deleteMembership: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// updateMemberRole sets any membership's role, the owner's included; only a
// transfer, which moves ownership under the organization lock, may call it.
func (r *repository) updateMemberRole(ctx context.Context, q db.Querier, organizationID, authSub, role string) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE organization.memberships SET role = $3
		WHERE organization_id = $1 AND auth_sub = $2`,
		organizationID, authSub, role,
	)
	if err != nil {
		return false, fmt.Errorf("organization.updateMemberRole: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// updateNonOwnerRole changes a member's role and never an owner membership's.
func (r *repository) updateNonOwnerRole(ctx context.Context, q db.Querier, organizationID, authSub, role string) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE organization.memberships SET role = $3
		WHERE organization_id = $1 AND auth_sub = $2 AND role <> 'owner'`,
		organizationID, authSub, role,
	)
	if err != nil {
		return false, fmt.Errorf("organization.updateNonOwnerRole: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// setMemberStatus flips a membership between 'active' and 'suspended', but
// only when the row is currently in expectStatus — so a concurrent caller
// that already made the transition loses the race cleanly (RowsAffected 0)
// instead of both sides believing they did it. An owner membership never
// moves. Reports whether a row moved.
func (r *repository) setMemberStatus(ctx context.Context, q db.Querier, organizationID, authSub, newStatus, expectStatus string) (bool, error) {
	tag, err := q.Exec(ctx, `
		UPDATE organization.memberships SET status = $3
		WHERE organization_id = $1 AND auth_sub = $2 AND status = $4 AND role <> 'owner'`,
		organizationID, authSub, newStatus, expectStatus,
	)
	if err != nil {
		return false, fmt.Errorf("organization.setMemberStatus: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// getMemberStatus reads a membership's status with no filter on it — used to
// tell "no such member" apart from "already in the target state" when
// setMemberStatus's guarded UPDATE matches nothing.
func (r *repository) getMemberStatus(ctx context.Context, q db.Querier, organizationID, authSub string) (string, error) {
	var status string
	err := q.QueryRow(ctx, `
		SELECT status FROM organization.memberships
		WHERE organization_id = $1 AND auth_sub = $2`,
		organizationID, authSub,
	).Scan(&status)
	if err != nil {
		return "", fmt.Errorf("organization.getMemberStatus: %w", err)
	}
	return status, nil
}

func (r *repository) getMemberRole(ctx context.Context, q db.Querier, organizationID, authSub string) (string, error) {
	var role string
	err := q.QueryRow(ctx, `
		SELECT role FROM organization.memberships
		WHERE organization_id = $1 AND auth_sub = $2 AND status = 'active'`,
		organizationID, authSub,
	).Scan(&role)
	if err != nil {
		return "", fmt.Errorf("organization.getMemberRole: %w", err)
	}
	return role, nil
}

// getMemberAccess reads an active member's built-in role and every custom role granted to them,
// in one query. A member with no grant is one row whose grant columns are NULL; no row at all
// (not an active member) is pgx.ErrNoRows.
func (r *repository) getMemberAccess(ctx context.Context, q db.Querier, organizationID, authSub string) (string, []roleGrant, error) {
	rows, err := q.Query(ctx, `
		SELECT m.role, COALESCE(g.webhook_endpoint_id::text, ''), r.capabilities
		FROM organization.memberships m
		LEFT JOIN organization.role_grants g ON g.organization_id = m.organization_id AND g.auth_sub = m.auth_sub
		LEFT JOIN organization.roles r ON r.organization_id = g.organization_id AND r.id = g.role_id
		WHERE m.organization_id = $1 AND m.auth_sub = $2 AND m.status = 'active'`,
		organizationID, authSub,
	)
	if err != nil {
		return "", nil, fmt.Errorf("organization.getMemberAccess: %w", err)
	}
	defer rows.Close()

	var role string
	var grants []roleGrant
	found := false
	for rows.Next() {
		var endpointID string
		var capabilities []string
		if err := rows.Scan(&role, &endpointID, &capabilities); err != nil {
			return "", nil, fmt.Errorf("organization.getMemberAccess: scan: %w", err)
		}
		found = true
		if capabilities != nil {
			grants = append(grants, roleGrant{webhookEndpointID: endpointID, capabilities: toCapabilities(capabilities)})
		}
	}
	if err := rows.Err(); err != nil {
		return "", nil, fmt.Errorf("organization.getMemberAccess: %w", err)
	}
	if !found {
		return "", nil, fmt.Errorf("organization.getMemberAccess: %w", pgx.ErrNoRows)
	}
	return role, grants, nil
}

// lockActiveMemberRole reads an active member's role and locks the membership
// row, so the member cannot be suspended, removed or leave before the caller's
// transaction commits. No row (not an active member) is pgx.ErrNoRows.
func (r *repository) lockActiveMemberRole(ctx context.Context, q db.Querier, organizationID, authSub string) (string, error) {
	db.RequireTx(q)
	var role string
	if err := q.QueryRow(ctx, `
		SELECT role FROM organization.memberships
		WHERE organization_id = $1 AND auth_sub = $2 AND status = 'active'
		FOR UPDATE`,
		organizationID, authSub,
	).Scan(&role); err != nil {
		return "", fmt.Errorf("organization.lockActiveMemberRole: %w", err)
	}
	return role, nil
}

func (r *repository) updateOrganizationOwner(ctx context.Context, q db.Querier, id, newOwnerAuthSub string) error {
	_, err := q.Exec(ctx, `
		UPDATE organization.organizations SET owner_id = $2, updated_at = now()
		WHERE id = $1`,
		id, newOwnerAuthSub,
	)
	if err != nil {
		return fmt.Errorf("organization.updateOrganizationOwner: %w", err)
	}
	return nil
}

func (r *repository) countActiveMembers(ctx context.Context, q db.Querier, organizationID string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx,
		`SELECT COUNT(*) FROM organization.memberships WHERE organization_id = $1 AND status = 'active'`,
		organizationID,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("organization.countActiveMembers: %w", err)
	}
	return n, nil
}

func (r *repository) selectMembersForRemoval(ctx context.Context, q db.Querier, organizationID string, excludeAuthSubs []string, limit int) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT auth_sub FROM organization.memberships
		WHERE organization_id = $1 AND role != 'owner' AND NOT (auth_sub = ANY(COALESCE($2, '{}'::text[])))
		ORDER BY joined_at DESC
		LIMIT $3`,
		organizationID, excludeAuthSubs, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("organization.selectMembersForRemoval: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var sub string
		if err := rows.Scan(&sub); err != nil {
			return nil, fmt.Errorf("organization.selectMembersForRemoval: scan: %w", err)
		}
		out = append(out, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("organization.selectMembersForRemoval: %w", err)
	}
	return out, nil
}

func (r *repository) bulkRemoveMembers(ctx context.Context, q db.Querier, organizationID string, authSubs []string) ([]string, error) {
	rows, err := q.Query(ctx, `
		DELETE FROM organization.memberships
		WHERE organization_id = $1 AND role != 'owner' AND auth_sub = ANY(COALESCE($2, '{}'::text[]))
		RETURNING auth_sub`,
		organizationID, authSubs,
	)
	if err != nil {
		return nil, fmt.Errorf("organization.bulkRemoveMembers: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var sub string
		if err := rows.Scan(&sub); err != nil {
			return nil, fmt.Errorf("organization.bulkRemoveMembers: scan: %w", err)
		}
		out = append(out, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("organization.bulkRemoveMembers: %w", err)
	}
	return out, nil
}

func (r *repository) filterRemovableMembers(ctx context.Context, q db.Querier, organizationID string, authSubs []string) ([]string, error) {
	if len(authSubs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `
		SELECT auth_sub FROM organization.memberships
		WHERE organization_id = $1 AND role != 'owner' AND auth_sub = ANY($2)
		ORDER BY array_position($2::text[], auth_sub)`,
		organizationID, authSubs,
	)
	if err != nil {
		return nil, fmt.Errorf("organization.filterRemovableMembers: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var sub string
		if err := rows.Scan(&sub); err != nil {
			return nil, fmt.Errorf("organization.filterRemovableMembers: scan: %w", err)
		}
		out = append(out, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("organization.filterRemovableMembers: %w", err)
	}
	return out, nil
}
