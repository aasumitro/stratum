package organization

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/db"
)

// roleRecord is a custom role with the grants that give it to members.
type roleRecord struct {
	ID           string                 `json:"id"`
	Name         string                 `json:"name"`
	Capabilities []contracts.Capability `json:"capabilities"`
	CreatedAt    time.Time              `json:"created_at"`
	Grants       []grantRecord          `json:"grants"`
}

// grantRecord is one custom role given to one member: on the whole organization when
// WebhookEndpointID is nil, else on that endpoint alone.
type grantRecord struct {
	ID                string    `json:"id"`
	RoleID            string    `json:"role_id"`
	AuthSub           string    `json:"auth_sub"`
	WebhookEndpointID *string   `json:"webhook_endpoint_id"`
	CreatedAt         time.Time `json:"created_at"`
}

const roleCols = `id, name, capabilities, created_at`

func scanRole(row pgx.Row) (roleRecord, error) {
	var r roleRecord
	var capabilities []string
	if err := row.Scan(&r.ID, &r.Name, &capabilities, &r.CreatedAt); err != nil {
		return roleRecord{}, err
	}
	r.Capabilities = toCapabilities(capabilities)
	r.Grants = []grantRecord{}
	return r, nil
}

const grantCols = `id, role_id, auth_sub, webhook_endpoint_id, created_at`

func scanGrant(row pgx.Row) (grantRecord, error) {
	var g grantRecord
	err := row.Scan(&g.ID, &g.RoleID, &g.AuthSub, &g.WebhookEndpointID, &g.CreatedAt)
	return g, err
}

// listRoles reads every custom role of the organization with its grants, oldest first.
func (r *repository) listRoles(ctx context.Context, q db.Querier, organizationID string) ([]roleRecord, error) {
	rows, err := q.Query(ctx, `SELECT `+roleCols+` FROM organization.roles
		WHERE organization_id = $1 ORDER BY created_at, id`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("organization.listRoles: %w", err)
	}
	roles, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (roleRecord, error) { return scanRole(row) })
	if err != nil {
		return nil, fmt.Errorf("organization.listRoles: %w", err)
	}

	rows, err = q.Query(ctx, `SELECT `+grantCols+` FROM organization.role_grants
		WHERE organization_id = $1 ORDER BY created_at, id`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("organization.listRoles: grants: %w", err)
	}
	grants, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (grantRecord, error) { return scanGrant(row) })
	if err != nil {
		return nil, fmt.Errorf("organization.listRoles: grants: %w", err)
	}
	byRole := make(map[string]int, len(roles))
	for i, role := range roles {
		byRole[role.ID] = i
	}
	for _, g := range grants {
		if i, ok := byRole[g.RoleID]; ok {
			roles[i].Grants = append(roles[i].Grants, g)
		}
	}
	return roles, nil
}

func (r *repository) countRoles(ctx context.Context, q db.Querier, organizationID string) (int, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM organization.roles WHERE organization_id = $1`, organizationID).Scan(&n); err != nil {
		return 0, fmt.Errorf("organization.countRoles: %w", err)
	}
	return n, nil
}

func (r *repository) insertRole(ctx context.Context, q db.Querier, organizationID, name string, capabilities []contracts.Capability) (roleRecord, error) {
	rec, err := scanRole(q.QueryRow(ctx, `
		INSERT INTO organization.roles (organization_id, name, capabilities) VALUES ($1, $2, $3)
		RETURNING `+roleCols, organizationID, name, capabilitiesArg(capabilities)))
	if err != nil {
		return roleRecord{}, fmt.Errorf("organization.insertRole: %w", err)
	}
	return rec, nil
}

// lockRole reads a role and locks its row, so an edit and a new grant of it run one after the
// other. No row is pgx.ErrNoRows.
func (r *repository) lockRole(ctx context.Context, q db.Querier, organizationID, roleID string) (roleRecord, error) {
	db.RequireTx(q)
	rec, err := scanRole(q.QueryRow(ctx, `SELECT `+roleCols+` FROM organization.roles
		WHERE organization_id = $1 AND id = $2 FOR UPDATE`, organizationID, roleID))
	if err != nil {
		return roleRecord{}, fmt.Errorf("organization.lockRole: %w", err)
	}
	return rec, nil
}

func (r *repository) updateRole(ctx context.Context, q db.Querier, organizationID, roleID, name string, capabilities []contracts.Capability) (roleRecord, error) {
	rec, err := scanRole(q.QueryRow(ctx, `
		UPDATE organization.roles SET name = $3, capabilities = $4
		WHERE organization_id = $1 AND id = $2
		RETURNING `+roleCols, organizationID, roleID, name, capabilitiesArg(capabilities)))
	if err != nil {
		return roleRecord{}, fmt.Errorf("organization.updateRole: %w", err)
	}
	return rec, nil
}

func (r *repository) deleteRole(ctx context.Context, q db.Querier, organizationID, roleID string) error {
	if _, err := q.Exec(ctx, `DELETE FROM organization.roles WHERE organization_id = $1 AND id = $2`, organizationID, roleID); err != nil {
		return fmt.Errorf("organization.deleteRole: %w", err)
	}
	return nil
}

func (r *repository) listRoleGrants(ctx context.Context, q db.Querier, organizationID, roleID string) ([]grantRecord, error) {
	rows, err := q.Query(ctx, `SELECT `+grantCols+` FROM organization.role_grants
		WHERE organization_id = $1 AND role_id = $2 ORDER BY created_at, id`, organizationID, roleID)
	if err != nil {
		return nil, fmt.Errorf("organization.listRoleGrants: %w", err)
	}
	grants, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (grantRecord, error) { return scanGrant(row) })
	if err != nil {
		return nil, fmt.Errorf("organization.listRoleGrants: %w", err)
	}
	return grants, nil
}

// insertGrant gives a role to a member. An empty webhookEndpointID grants it on the whole
// organization.
func (r *repository) insertGrant(ctx context.Context, q db.Querier, organizationID, roleID, authSub, webhookEndpointID string) (grantRecord, error) {
	var endpoint *string
	if webhookEndpointID != "" {
		endpoint = &webhookEndpointID
	}
	g, err := scanGrant(q.QueryRow(ctx, `
		INSERT INTO organization.role_grants (organization_id, role_id, auth_sub, webhook_endpoint_id)
		VALUES ($1, $2, $3, $4)
		RETURNING `+grantCols, organizationID, roleID, authSub, endpoint))
	if err != nil {
		return grantRecord{}, fmt.Errorf("organization.insertGrant: %w", err)
	}
	return g, nil
}

// deleteGrant removes one grant of a role and returns it; found is false when no such grant exists.
func (r *repository) deleteGrant(ctx context.Context, q db.Querier, organizationID, roleID, grantID string) (grantRecord, bool, error) {
	g, err := scanGrant(q.QueryRow(ctx, `
		DELETE FROM organization.role_grants WHERE organization_id = $1 AND role_id = $2 AND id = $3
		RETURNING `+grantCols, organizationID, roleID, grantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return grantRecord{}, false, nil
	}
	if err != nil {
		return grantRecord{}, false, fmt.Errorf("organization.deleteGrant: %w", err)
	}
	return g, true, nil
}

// deleteMemberGrants removes every grant a member holds in an organization.
func (r *repository) deleteMemberGrants(ctx context.Context, q db.Querier, organizationID, authSub string) error {
	if _, err := q.Exec(ctx, `DELETE FROM organization.role_grants WHERE organization_id = $1 AND auth_sub = $2`,
		organizationID, authSub); err != nil {
		return fmt.Errorf("organization.deleteMemberGrants: %w", err)
	}
	return nil
}

func capabilitiesArg(capabilities []contracts.Capability) []string {
	out := make([]string, len(capabilities))
	for i, c := range capabilities {
		out[i] = string(c)
	}
	return out
}
