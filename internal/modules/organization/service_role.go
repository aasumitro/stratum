package organization

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/apperr"
	"github.com/aasumitro/stratum/internal/platform/db"
)

// maxRolesPerOrganization caps custom roles per organization.
const maxRolesPerOrganization = 10

// rolesView is the Roles section's data: every custom role with its grants, and what a role
// may hold.
type rolesView struct {
	Roles               []roleRecord           `json:"roles"`
	Grantable           []contracts.Capability `json:"grantable"`
	WebhookCapabilities []contracts.Capability `json:"webhook_capabilities"`
	Limit               int                    `json:"limit"`
}

func (s *service) listRoles(ctx context.Context, organizationID string) (rolesView, error) {
	var roles []roleRecord
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, q db.Querier) error {
		var err error
		roles, err = s.repo.listRoles(ctx, q, organizationID)
		return err
	})
	if err != nil {
		return rolesView{}, apperr.Internal("ROLES_FETCH_FAILED", "failed to load custom roles", err)
	}
	return rolesView{
		Roles: roles, Grantable: grantableCapabilities, WebhookCapabilities: webhookCapabilities,
		Limit: maxRolesPerOrganization,
	}, nil
}

func (s *service) createRole(ctx context.Context, organizationID, name string, capabilities []string) (roleRecord, error) {
	name, caps, err := validateRole(name, capabilities)
	if err != nil {
		return roleRecord{}, err
	}
	var rec roleRecord
	err = db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		// Counted under the organization row lock, so concurrent creates cannot pass the limit together.
		if err := s.repo.lockOrganizationForUpdate(ctx, tx, organizationID); err != nil {
			return err
		}
		n, err := s.repo.countRoles(ctx, tx, organizationID)
		if err != nil {
			return err
		}
		if n >= maxRolesPerOrganization {
			return apperr.Validation("ROLE_LIMIT_REACHED",
				fmt.Sprintf("an organization can have at most %d custom roles", maxRolesPerOrganization))
		}
		rec, err = s.repo.insertRole(ctx, tx, organizationID, name, caps)
		return err
	})
	if err != nil {
		return roleRecord{}, roleWriteError(err, "ROLE_SAVE_FAILED", "failed to save the role")
	}
	return rec, nil
}

// updateRole replaces a role's name and capabilities. It returns the role before and after, each
// with the grants that give it, whose members' access changes.
func (s *service) updateRole(ctx context.Context, organizationID, roleID, name string, capabilities []string) (before, after roleRecord, err error) {
	roleID, ok := canonicalID(roleID)
	if !ok {
		return roleRecord{}, roleRecord{}, errRoleNotFound(nil)
	}
	name, caps, err := validateRole(name, capabilities)
	if err != nil {
		return roleRecord{}, roleRecord{}, err
	}
	err = db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		var err error
		if before, err = s.repo.lockRole(ctx, tx, organizationID, roleID); err != nil {
			return err
		}
		if before.Grants, err = s.repo.listRoleGrants(ctx, tx, organizationID, roleID); err != nil {
			return err
		}
		// A role granted on an endpoint must keep a webhook capability, or that grant would give nothing.
		if !holdsWebhookCapability(caps) && slices.ContainsFunc(before.Grants, func(g grantRecord) bool {
			return g.WebhookEndpointID != nil
		}) {
			return apperr.Validation("ROLE_NOT_APPLICABLE",
				"this role is granted on a webhook endpoint, so it must keep a webhook capability")
		}
		if after, err = s.repo.updateRole(ctx, tx, organizationID, roleID, name, caps); err != nil {
			return err
		}
		after.Grants = before.Grants
		return nil
	})
	if err != nil {
		return roleRecord{}, roleRecord{}, roleWriteError(err, "ROLE_SAVE_FAILED", "failed to save the role")
	}
	return before, after, nil
}

// deleteRole deletes a role and every grant of it. It returns the role with those grants.
func (s *service) deleteRole(ctx context.Context, organizationID, roleID string) (roleRecord, error) {
	roleID, ok := canonicalID(roleID)
	if !ok {
		return roleRecord{}, errRoleNotFound(nil)
	}
	var rec roleRecord
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		var err error
		if rec, err = s.repo.lockRole(ctx, tx, organizationID, roleID); err != nil {
			return err
		}
		if rec.Grants, err = s.repo.listRoleGrants(ctx, tx, organizationID, roleID); err != nil {
			return err
		}
		return s.repo.deleteRole(ctx, tx, organizationID, roleID)
	})
	if err != nil {
		return roleRecord{}, roleWriteError(err, "ROLE_DELETE_FAILED", "failed to delete the role")
	}
	return rec, nil
}

// grantRole gives a role to a member, on the whole organization or, with webhookEndpointID set,
// on that endpoint alone. It returns the grant and the role.
func (s *service) grantRole(ctx context.Context, organizationID, roleID, authSub, webhookEndpointID string) (grantRecord, roleRecord, error) {
	roleID, ok := canonicalID(roleID)
	if !ok {
		return grantRecord{}, roleRecord{}, errRoleNotFound(nil)
	}
	var grant grantRecord
	var role roleRecord
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		// The owner is checked under the organization lock a transfer takes, so a transfer cannot
		// make this member the owner between the check and the grant.
		owner, err := s.repo.lockOrganizationOwner(ctx, tx, organizationID)
		if err != nil {
			return err
		}
		if owner == authSub {
			return apperr.Validation("CANNOT_GRANT_OWNER", "the owner already holds every capability")
		}
		if role, err = s.repo.lockRole(ctx, tx, organizationID, roleID); err != nil {
			return err
		}
		if webhookEndpointID != "" && !holdsWebhookCapability(role.Capabilities) {
			return apperr.Validation("ROLE_NOT_APPLICABLE",
				"only a role with a webhook capability can be granted on a webhook endpoint")
		}
		grant, err = s.repo.insertGrant(ctx, tx, organizationID, roleID, authSub, webhookEndpointID)
		return err
	})
	if err != nil {
		return grantRecord{}, roleRecord{}, roleWriteError(err, "GRANT_SAVE_FAILED", "failed to grant the role")
	}
	return grant, role, nil
}

// revokeGrant removes one grant of a role and returns it.
func (s *service) revokeGrant(ctx context.Context, organizationID, roleID, grantID string) (grantRecord, error) {
	roleID, ok := canonicalID(roleID)
	if !ok {
		return grantRecord{}, apperr.NotFound("ROLE_NOT_FOUND", "role not found", nil)
	}
	grantID, ok = canonicalID(grantID)
	if !ok {
		return grantRecord{}, apperr.NotFound("GRANT_NOT_FOUND", "grant not found", nil)
	}
	var grant grantRecord
	var found bool
	err := db.WithOrgTx(ctx, s.pool, organizationID, func(ctx context.Context, tx db.Querier) error {
		var err error
		grant, found, err = s.repo.deleteGrant(ctx, tx, organizationID, roleID, grantID)
		return err
	})
	if err != nil {
		return grantRecord{}, apperr.Internal("GRANT_DELETE_FAILED", "failed to revoke the role", err)
	}
	if !found {
		return grantRecord{}, apperr.NotFound("GRANT_NOT_FOUND", "grant not found", nil)
	}
	return grant, nil
}

// validateRole trims a role's name and normalizes its capabilities. The roles table's checks hold
// the same rules.
func validateRole(name string, capabilities []string) (string, []contracts.Capability, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 50 {
		return "", nil, apperr.Validation("VALIDATION_FAILED", "a role name is 1 to 50 characters")
	}
	if isReservedRoleName(name) {
		return "", nil, apperr.Validation("ROLE_NAME_RESERVED", "owner, admin and member are built-in role names")
	}
	caps, err := normalizeCapabilities(capabilities)
	if err != nil {
		return "", nil, err
	}
	return name, caps, nil
}

func isReservedRoleName(name string) bool {
	switch strings.ToLower(name) {
	case contracts.RoleOwner, contracts.RoleAdmin, contracts.RoleMember:
		return true
	}
	return false
}

func holdsWebhookCapability(capabilities []contracts.Capability) bool {
	return slices.ContainsFunc(capabilities, func(c contracts.Capability) bool {
		return slices.Contains(webhookCapabilities, c)
	})
}

// canonicalID parses a path id into the hyphenated form Postgres accepts: uuid.Parse also takes
// forms Postgres rejects, such as a urn:uuid: prefix.
func canonicalID(s string) (string, bool) {
	u, err := uuid.Parse(s)
	if err != nil {
		return "", false
	}
	return u.String(), true
}

func errRoleNotFound(cause error) error {
	return apperr.NotFound("ROLE_NOT_FOUND", "role not found", cause)
}

// roleWriteError maps a failed role or grant write to its API error. An apperr passes through; a
// missing role row and each constraint name what the request got wrong; anything else is internal.
func roleWriteError(err error, internalCode, internalMessage string) error {
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errRoleNotFound(err)
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.ConstraintName {
		case "uq_roles_organization_id_name":
			return apperr.Conflict("ROLE_NAME_TAKEN", "a role with this name already exists")
		case "ck_roles_name":
			return apperr.Validation("ROLE_NAME_RESERVED", "owner, admin and member are built-in role names")
		case "ck_roles_capabilities":
			return apperr.Validation("INVALID_CAPABILITIES", "these capabilities cannot be given to a custom role")
		case "fk_role_grants_role":
			return errRoleNotFound(err)
		case "fk_role_grants_membership":
			return apperr.NotFound("MEMBER_NOT_FOUND", "member not found", err)
		case "fk_role_grants_webhook_endpoint":
			return apperr.NotFound("WEBHOOK_NOT_FOUND", "webhook not found", err)
		case "uq_role_grants_scope":
			return apperr.Conflict("GRANT_EXISTS", "the member already holds this role on this scope")
		}
		if isDataException(err) {
			return apperr.Validation("VALIDATION_FAILED", "the request holds a value that cannot be stored")
		}
	}
	return apperr.Internal(internalCode, internalMessage, err)
}
