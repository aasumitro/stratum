package organization_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/internal/modules/organization"
	"github.com/aasumitro/stratum/internal/testsupport"
)

// orgBase returns the mount prefix for organizationID's scoped routes, as
// registered by organization.NewModuleEngine (module.go's Register mounts
// under /organizations on the /api group export_test.go's helpers build).
func orgBase(organizationID string) string {
	return "/api/organizations/" + organizationID
}

// seedOrgMember adds a second, non-owner member directly via SQL — used by
// the sub-resource cases below (removeMember/updateMemberRole), which need
// a real target auth_sub distinct from either org's owner.
func seedOrgMember(t *testing.T, pool *pgxpool.Pool, organizationID, authSub, role string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO organization.memberships (organization_id, auth_sub, role, joined_at)
		VALUES ($1, $2, $3, now())`, organizationID, authSub, role); err != nil {
		t.Fatalf("seed org member: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM organization.memberships WHERE organization_id = $1 AND auth_sub = $2`, organizationID, authSub)
	})
}

// assertMembershipRole reads back a membership row's role, failing the test
// if the row is gone or the role changed — proves a cross-tenant call that
// returned a "success" status (204s that are really no-ops) didn't actually
// mutate the victim's data.
func assertMembershipRole(organizationID, authSub, wantRole string) func(t *testing.T, pool *pgxpool.Pool) {
	return func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		var role string
		err := pool.QueryRow(context.Background(),
			`SELECT role FROM organization.memberships WHERE organization_id = $1 AND auth_sub = $2`,
			organizationID, authSub,
		).Scan(&role)
		if err != nil {
			t.Fatalf("membership %s/%s: want to still exist, query failed: %v", organizationID, authSub, err)
		}
		if role != wantRole {
			t.Errorf("membership %s/%s: want role=%q (unchanged), got %q", organizationID, authSub, wantRole, role)
		}
	}
}

// TestCrossTenant_OrganizationManagement covers every organization/member/
// audit/invitation route not already covered by revokeInvitation's own
// dedicated cross-tenant test. Org A's owner must be denied acting on
// Org B's organization ID (membership-gate 403) or, for the two
// authSub-shaped sub-resource routes, on a member that belongs to Org B.
func TestCrossTenant_OrganizationManagement(t *testing.T) {
	pool := testPool(t)
	two := testsupport.SeedTwoOrgs(t, pool)
	memberB := "ct_member_b_" + two.OrgB
	seedOrgMember(t, pool, two.OrgB, memberB, "member")

	engine := organization.NewModuleEngine(pool, two.OwnerA)

	membershipOnly := []struct {
		name, method, path string
	}{
		{"updateOrganization", http.MethodPatch, orgBase(two.OrgB)},
		{"deleteOrganization", http.MethodDelete, orgBase(two.OrgB)},
		{"leaveOrganization", http.MethodDelete, orgBase(two.OrgB) + "/leave"},
		{"transferOwnership", http.MethodPost, orgBase(two.OrgB) + "/transfer"},
		{"updateSettings", http.MethodPatch, orgBase(two.OrgB) + "/settings"},
		{"suspendOrganization", http.MethodPost, orgBase(two.OrgB) + "/suspend"},
		{"unsuspendOrganization", http.MethodPost, orgBase(two.OrgB) + "/unsuspend"},
		{"regenerateInviteCode", http.MethodPost, orgBase(two.OrgB) + "/invite-code"},
		{"toggleInviteCode", http.MethodPatch, orgBase(two.OrgB) + "/invite-code"},
		{"listMembers", http.MethodGet, orgBase(two.OrgB) + "/members"},
		{"addMember", http.MethodPost, orgBase(two.OrgB) + "/members"},
		{"importMembers", http.MethodPost, orgBase(two.OrgB) + "/members/import"},
		{"removeMember_membershipOnly", http.MethodDelete, orgBase(two.OrgB) + "/members/" + memberB},
		{"updateMemberRole_membershipOnly", http.MethodPatch, orgBase(two.OrgB) + "/members/" + memberB + "/role"},
		{"auditLog", http.MethodGet, orgBase(two.OrgB) + "/audit-log"},
		{"exportAuditLog", http.MethodGet, orgBase(two.OrgB) + "/audit-log/export"},
		{"listInvitations", http.MethodGet, orgBase(two.OrgB) + "/invitations"},
		{"createInvitation", http.MethodPost, orgBase(two.OrgB) + "/invitations"},
		{"uploadLogo", http.MethodPost, orgBase(two.OrgB) + "/logo"},
	}

	cases := make([]testsupport.CrossTenantCase, 0, len(membershipOnly)+2)
	for _, r := range membershipOnly {
		cases = append(cases, testsupport.CrossTenantCase{
			Name: r.name, Method: r.method, Path: r.path, WantStatus: http.StatusForbidden,
		})
	}

	// Sub-resource cases: org A's own ID, but a member (authSub) that
	// belongs to org B. Both removeMember and updateMemberRole scope their
	// SQL by organization_id, so a member of a different org matches zero
	// rows — the repository layer reports that back and the service maps
	// it to 404, not a silent success. AssertNoMutation still proves org
	// B's membership survives untouched, independent of the status code.
	cases = append(cases,
		testsupport.CrossTenantCase{
			Name: "removeMember_crossOrgAuthSub", Method: http.MethodDelete,
			Path: orgBase(two.OrgA) + "/members/" + memberB, WantStatus: http.StatusNotFound,
			AssertNoMutation: assertMembershipRole(two.OrgB, memberB, "member"),
		},
		testsupport.CrossTenantCase{
			Name: "updateMemberRole_crossOrgAuthSub", Method: http.MethodPatch,
			Path: orgBase(two.OrgA) + "/members/" + memberB + "/role", Body: `{"role":"admin"}`,
			WantStatus:       http.StatusNotFound,
			AssertNoMutation: assertMembershipRole(two.OrgB, memberB, "member"),
		},
	)

	testsupport.RunCrossTenantCases(t, engine, pool, two.OwnerA, cases)
}

// seedWebhookEndpoint inserts an organization.webhook_endpoints row directly
// via SQL (columns per db/migrations/000002_organization.up.sql) and
// registers its own cleanup.
func seedWebhookEndpoint(t *testing.T, pool *pgxpool.Pool, organizationID, url string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(), `
		INSERT INTO organization.webhook_endpoints (organization_id, url, secret_encrypted)
		VALUES ($1, $2, pgp_sym_encrypt('cross-tenant-test-secret', $3)) RETURNING id`,
		organizationID, url, testWebhookEncryptionKey,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed webhook endpoint: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM organization.webhook_endpoints WHERE id = $1`, id)
	})
	return id
}

// assertWebhookEndpointExists fails the test if endpointID's row is gone —
// proves a cross-tenant call that returned a "success" status (204s that
// are really no-ops, see deleteWebhook below) didn't actually delete it.
func assertWebhookEndpointExists(endpointID string) func(t *testing.T, pool *pgxpool.Pool) {
	return func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		var exists bool
		if err := pool.QueryRow(context.Background(),
			`SELECT EXISTS(SELECT 1 FROM organization.webhook_endpoints WHERE id = $1)`, endpointID,
		).Scan(&exists); err != nil {
			t.Fatalf("query webhook endpoint existence: %v", err)
		}
		if !exists {
			t.Errorf("webhook endpoint %s: want to still exist, but it was deleted", endpointID)
		}
	}
}

// TestCrossTenant_Webhooks covers organization's webhook-management routes.
// The two membership-only routes (create/list) get the standard 403 case;
// the seven :webhookID sub-resource routes each also get a case where org
// A's owner calls with org A's own ID but org B's webhook ID — every one
// of them now reports 404, uniformly, whether the not-found comes from a
// SELECT (findWebhookEndpoint), an UPDATE...RETURNING, or a scoped DELETE
// that matched zero rows. AssertNoMutation on deleteWebhook still proves
// org B's row survives, independent of the status code.
func TestCrossTenant_Webhooks(t *testing.T) {
	pool := testPool(t)
	two := testsupport.SeedTwoOrgs(t, pool)
	webhookB := seedWebhookEndpoint(t, pool, two.OrgB, "https://example.com/hook")

	engine := organization.NewModuleEngine(pool, two.OwnerA)
	webhooksBaseB := orgBase(two.OrgB) + "/webhooks"
	webhooksBaseA := orgBase(two.OrgA) + "/webhooks"

	cases := []testsupport.CrossTenantCase{
		{Name: "createWebhook", Method: http.MethodPost, Path: webhooksBaseB, Body: `{"url":"https://example.com/hook"}`, WantStatus: http.StatusForbidden},
		{Name: "listWebhooks", Method: http.MethodGet, Path: webhooksBaseB, WantStatus: http.StatusForbidden},

		// enabled:false deliberately, not true — enabled:true would route
		// through the service's own pre-check (findWebhookEndpoint, already
		// exercised by the sub-resource cases below) before ever reaching
		// this UPDATE, masking whether the UPDATE's own WHERE clause is
		// independently scoped.
		{Name: "updateWebhook_crossOrgWebhookID", Method: http.MethodPatch, Path: webhooksBaseA + "/" + webhookB,
			Body: `{"url":"https://example.com/other","enabled":false}`, WantStatus: http.StatusNotFound},
		{Name: "rotateWebhookSecret_crossOrgWebhookID", Method: http.MethodPost, Path: webhooksBaseA + "/" + webhookB + "/rotate-secret",
			WantStatus: http.StatusNotFound},
		{Name: "sendWebhookTestEvent_crossOrgWebhookID", Method: http.MethodPost, Path: webhooksBaseA + "/" + webhookB + "/test-event",
			WantStatus: http.StatusNotFound},
		{Name: "listWebhookDeliveries_crossOrgWebhookID", Method: http.MethodGet, Path: webhooksBaseA + "/" + webhookB + "/deliveries",
			WantStatus: http.StatusNotFound},
		{Name: "retryWebhookDelivery_crossOrgWebhookID", Method: http.MethodPost,
			Path:       webhooksBaseA + "/" + webhookB + "/deliveries/00000000-0000-0000-0000-000000000000/retry",
			WantStatus: http.StatusNotFound},
		{Name: "retryAllFailedWebhookDeliveries_crossOrgWebhookID", Method: http.MethodPost,
			Path: webhooksBaseA + "/" + webhookB + "/deliveries/retry-failed", WantStatus: http.StatusNotFound},
		{Name: "deleteWebhook_crossOrgWebhookID", Method: http.MethodDelete, Path: webhooksBaseA + "/" + webhookB,
			WantStatus: http.StatusNotFound, AssertNoMutation: assertWebhookEndpointExists(webhookB)},
	}

	testsupport.RunCrossTenantCases(t, engine, pool, two.OwnerA, cases)
}

// seedRole inserts a custom role holding webhooks.view directly via SQL; it goes with its
// organization.
func seedRole(t *testing.T, pool *pgxpool.Pool, organizationID, name string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO organization.roles (organization_id, name, capabilities)
		VALUES ($1, $2, '{webhooks.view}') RETURNING id`, organizationID, name).Scan(&id); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	return id
}

// assertRoleRows fails the test unless the role still has its name and wantGrants grants — proof
// a refused call changed nothing.
func assertRoleRows(roleID, wantName string, wantGrants int) func(t *testing.T, pool *pgxpool.Pool) {
	return func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		var name string
		var grants int
		err := pool.QueryRow(context.Background(), `
			SELECT r.name, (SELECT count(*) FROM organization.role_grants g WHERE g.role_id = r.id)
			FROM organization.roles r WHERE r.id = $1`, roleID).Scan(&name, &grants)
		if err != nil {
			t.Fatalf("role %s: want it to still exist, query failed: %v", roleID, err)
		}
		if name != wantName || grants != wantGrants {
			t.Errorf("role %s: want %q with %d grants (unchanged), got %q with %d", roleID, wantName, wantGrants, name, grants)
		}
	}
}

// TestCrossTenant_Roles covers the roles routes. Org A's owner is refused on org B's organization
// ID by the membership gate, and through org A's own ID every role, grant, member and endpoint of
// org B is not found: each lookup and composite foreign key is scoped to org A.
func TestCrossTenant_Roles(t *testing.T) {
	pool := testPool(t)
	two := testsupport.SeedTwoOrgs(t, pool)
	memberA := "ct_role_member_a_" + two.OrgA
	memberB := "ct_role_member_b_" + two.OrgB
	seedOrgMember(t, pool, two.OrgA, memberA, "member")
	seedOrgMember(t, pool, two.OrgB, memberB, "member")
	endpointB := seedWebhookEndpoint(t, pool, two.OrgB, "https://example.com/ct-roles")
	roleA := seedRole(t, pool, two.OrgA, "Hooks A")
	roleB := seedRole(t, pool, two.OrgB, "Hooks B")
	var grantB string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO organization.role_grants (organization_id, role_id, auth_sub)
		VALUES ($1, $2, $3) RETURNING id`, two.OrgB, roleB, memberB).Scan(&grantB); err != nil {
		t.Fatalf("seed grant: %v", err)
	}

	engine := organization.NewModuleEngine(pool, two.OwnerA)
	rolesA, rolesB := orgBase(two.OrgA)+"/roles", orgBase(two.OrgB)+"/roles"
	roleBody := `{"name":"Renamed","capabilities":["webhooks.view"]}`
	roleBUnchanged := assertRoleRows(roleB, "Hooks B", 1)
	roleAUngranted := assertRoleRows(roleA, "Hooks A", 0)

	cases := []testsupport.CrossTenantCase{
		{Name: "listRoles", Method: http.MethodGet, Path: rolesB, WantStatus: http.StatusForbidden},
		{Name: "createRole", Method: http.MethodPost, Path: rolesB, Body: roleBody, WantStatus: http.StatusForbidden},
		{Name: "updateRole", Method: http.MethodPatch, Path: rolesB + "/" + roleB, Body: roleBody, WantStatus: http.StatusForbidden, AssertNoMutation: roleBUnchanged},
		{Name: "deleteRole", Method: http.MethodDelete, Path: rolesB + "/" + roleB, WantStatus: http.StatusForbidden, AssertNoMutation: roleBUnchanged},
		{Name: "grantRole", Method: http.MethodPost, Path: rolesB + "/" + roleB + "/grants", Body: `{"auth_sub":"` + memberB + `"}`, WantStatus: http.StatusForbidden},
		{Name: "revokeGrant", Method: http.MethodDelete, Path: rolesB + "/" + roleB + "/grants/" + grantB, WantStatus: http.StatusForbidden, AssertNoMutation: roleBUnchanged},

		{Name: "updateRole_crossOrgRole", Method: http.MethodPatch, Path: rolesA + "/" + roleB, Body: roleBody, WantStatus: http.StatusNotFound, AssertNoMutation: roleBUnchanged},
		{Name: "deleteRole_crossOrgRole", Method: http.MethodDelete, Path: rolesA + "/" + roleB, WantStatus: http.StatusNotFound, AssertNoMutation: roleBUnchanged},
		{Name: "grantRole_crossOrgRole", Method: http.MethodPost, Path: rolesA + "/" + roleB + "/grants", Body: `{"auth_sub":"` + memberA + `"}`, WantStatus: http.StatusNotFound, AssertNoMutation: roleBUnchanged},
		{Name: "revokeGrant_crossOrgGrant", Method: http.MethodDelete, Path: rolesA + "/" + roleB + "/grants/" + grantB, WantStatus: http.StatusNotFound, AssertNoMutation: roleBUnchanged},
		{Name: "grantRole_crossOrgMember", Method: http.MethodPost, Path: rolesA + "/" + roleA + "/grants", Body: `{"auth_sub":"` + memberB + `"}`, WantStatus: http.StatusNotFound, AssertNoMutation: roleAUngranted},
		{Name: "grantRole_crossOrgEndpoint", Method: http.MethodPost, Path: rolesA + "/" + roleA + "/grants", Body: `{"auth_sub":"` + memberA + `","webhook_endpoint_id":"` + endpointB + `"}`, WantStatus: http.StatusNotFound, AssertNoMutation: roleAUngranted},
	}
	testsupport.RunCrossTenantCases(t, engine, pool, two.OwnerA, cases)
}
