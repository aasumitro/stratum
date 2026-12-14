package organization_test

// Integration tests for custom roles and their grants: the schema's guarantees, every error code
// of the roles API, the two locking races, cache invalidation, the webhook list filter and the
// audit rows.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/modules/organization"
	"github.com/aasumitro/stratum/internal/platform/audit"
	"github.com/aasumitro/stratum/internal/platform/cache"
	"github.com/aasumitro/stratum/internal/platform/config"
	"github.com/aasumitro/stratum/internal/platform/httpserver"
	"github.com/aasumitro/stratum/internal/platform/httpserver/middleware"
	"github.com/aasumitro/stratum/internal/testsupport"
)

// missingID is a well-formed id that names no row.
const missingID = "8f14e45f-ceea-4e7a-9b9e-1c2d3e4f5a6b"

type apiRole struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Capabilities []string   `json:"capabilities"`
	CreatedAt    time.Time  `json:"created_at"`
	Grants       []apiGrant `json:"grants"`
}

type apiGrant struct {
	ID                string    `json:"id"`
	RoleID            string    `json:"role_id"`
	AuthSub           string    `json:"auth_sub"`
	WebhookEndpointID *string   `json:"webhook_endpoint_id"`
	CreatedAt         time.Time `json:"created_at"`
}

// apiResult is one response: the status, the error code of a failure and the data of a success.
type apiResult struct {
	status int
	code   string
	data   json.RawMessage
}

func call(engine http.Handler, method, path, body string) apiResult {
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httpserver.JSONTestRequest(method, path, body))
	var p struct {
		Data   json.RawMessage `json:"data"`
		Status *struct {
			Code string `json:"code"`
		} `json:"status"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	r := apiResult{status: w.Code, data: p.Data}
	if p.Status != nil {
		r.code = p.Status.Code
	}
	return r
}

func decodeAs[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return v
}

func roleBody(name string, capabilities ...string) string {
	b, _ := json.Marshal(map[string]any{"name": name, "capabilities": capabilities})
	return string(b)
}

func grantBody(authSub, endpointID string) string {
	body := map[string]any{"auth_sub": authSub}
	if endpointID != "" {
		body["webhook_endpoint_id"] = endpointID
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// roleFixture is organization A of two, with two members and two webhook endpoints, and its
// owner's engine.
type roleFixture struct {
	testsupport.TwoOrgs
	memberA, memberB     string
	endpointX, endpointY string
	engine               *gin.Engine
}

func newRoleFixture(t *testing.T, pool *pgxpool.Pool) roleFixture {
	t.Helper()
	f := roleFixture{TwoOrgs: testsupport.SeedTwoOrgs(t, pool)}
	f.memberA = "role_member_a_" + f.OrgA
	f.memberB = "role_member_b_" + f.OrgA
	seedOrgMember(t, pool, f.OrgA, f.memberA, "member")
	seedOrgMember(t, pool, f.OrgA, f.memberB, "member")
	f.endpointX = seedWebhookEndpoint(t, pool, f.OrgA, "https://example.com/x")
	f.endpointY = seedWebhookEndpoint(t, pool, f.OrgA, "https://example.com/y")
	f.engine = organization.NewModuleEngine(pool, f.OwnerA)
	return f
}

func (f roleFixture) roles() string { return orgBase(f.OrgA) + "/roles" }

func (f roleFixture) createRole(t *testing.T, name string, capabilities ...string) apiRole {
	t.Helper()
	r := call(f.engine, http.MethodPost, f.roles(), roleBody(name, capabilities...))
	if r.status != http.StatusCreated {
		t.Fatalf("create role %q: want 201, got %d %s", name, r.status, r.code)
	}
	return decodeAs[apiRole](t, r.data)
}

func (f roleFixture) grant(roleID, authSub, endpointID string) apiResult {
	return call(f.engine, http.MethodPost, f.roles()+"/"+roleID+"/grants", grantBody(authSub, endpointID))
}

func (f roleFixture) mustGrant(t *testing.T, roleID, authSub, endpointID string) apiGrant {
	t.Helper()
	r := f.grant(roleID, authSub, endpointID)
	if r.status != http.StatusCreated {
		t.Fatalf("grant role %s to %s: want 201, got %d %s", roleID, authSub, r.status, r.code)
	}
	return decodeAs[apiGrant](t, r.data)
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestIntegration_RoleSchema_Guarantees(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	f := newRoleFixture(t, pool)
	memberOfB := "role_member_of_b_" + f.OrgB
	seedOrgMember(t, pool, f.OrgB, memberOfB, "member")
	endpointOfB := seedWebhookEndpoint(t, pool, f.OrgB, "https://example.com/b")

	insertRole := func(org, name string, capabilities []string) (string, error) {
		var id string
		err := pool.QueryRow(ctx, `INSERT INTO organization.roles (organization_id, name, capabilities)
			VALUES ($1, $2, $3) RETURNING id`, org, name, capabilities).Scan(&id)
		return id, err
	}
	insertGrant := func(org, roleID, authSub string, endpointID any) error {
		_, err := pool.Exec(ctx, `INSERT INTO organization.role_grants (organization_id, role_id, auth_sub, webhook_endpoint_id)
			VALUES ($1, $2, $3, $4)`, org, roleID, authSub, endpointID)
		return err
	}
	wantViolation := func(what string, err error, sqlState, constraint string) {
		t.Helper()
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		if !ok || pgErr.Code != sqlState || pgErr.ConstraintName != constraint {
			t.Errorf("%s: want %s on %s, got %v", what, sqlState, constraint, err)
		}
	}
	mustRole := func(org, name string, capabilities ...string) string {
		t.Helper()
		id, err := insertRole(org, name, capabilities)
		if err != nil {
			t.Fatalf("insert role %q: %v", name, err)
		}
		return id
	}
	mustGrant := func(org, roleID, authSub string, endpointID any) {
		t.Helper()
		if err := insertGrant(org, roleID, authSub, endpointID); err != nil {
			t.Fatalf("insert grant of %s to %s: %v", roleID, authSub, err)
		}
	}

	for name, capabilities := range map[string][]string{
		"an owner-only capability":            {"members.manage"},
		"roles.manage":                        {"roles.manage"},
		"webhooks.manage without view":        {"webhooks.manage"},
		"no capability":                       {},
		"a grantable and an owner-only power": {"auditLog.view", "settingsDanger.delete"},
	} {
		_, err := insertRole(f.OrgA, "Check "+name, capabilities)
		wantViolation(name, err, "23514", "ck_roles_capabilities")
	}
	for _, name := range []string{"Admin", "OWNER", " padded", "padded ", "", strings.Repeat("r", 51)} {
		_, err := insertRole(f.OrgA, name, []string{"auditLog.view"})
		wantViolation(fmt.Sprintf("name %q", name), err, "23514", "ck_roles_name")
	}

	ops := mustRole(f.OrgA, "Ops", "webhooks.view")
	_, err := insertRole(f.OrgA, "OPS", []string{"auditLog.view"})
	wantViolation("a name taken in another case", err, "23505", "uq_roles_organization_id_name")
	opsOfB := mustRole(f.OrgB, "ops", "webhooks.view")

	wantViolation("another organization's role", insertGrant(f.OrgA, opsOfB, f.memberA, nil), "23503", "fk_role_grants_role")
	wantViolation("another organization's member", insertGrant(f.OrgA, ops, memberOfB, nil), "23503", "fk_role_grants_membership")
	wantViolation("another organization's endpoint", insertGrant(f.OrgA, ops, f.memberA, endpointOfB), "23503", "fk_role_grants_webhook_endpoint")

	mustGrant(f.OrgA, ops, f.memberA, nil)
	wantViolation("the organization-wide grant twice", insertGrant(f.OrgA, ops, f.memberA, nil), "23505", "uq_role_grants_scope")
	mustGrant(f.OrgA, ops, f.memberA, f.endpointX)
	wantViolation("the endpoint grant twice", insertGrant(f.OrgA, ops, f.memberA, f.endpointX), "23505", "uq_role_grants_scope")
	mustGrant(f.OrgA, ops, f.memberA, f.endpointY)

	grantsOf := func(org string) int {
		return countRows(t, pool, `SELECT count(*) FROM organization.role_grants WHERE organization_id = $1`, org)
	}

	// An endpoint takes only its own grants; the same role's other grants stay.
	if _, err := pool.Exec(ctx, `DELETE FROM organization.webhook_endpoints WHERE id = $1`, f.endpointY); err != nil {
		t.Fatalf("delete endpoint: %v", err)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.role_grants WHERE organization_id = $1 AND webhook_endpoint_id = $2`, f.OrgA, f.endpointY); n != 0 {
		t.Errorf("endpoint delete: want its grants gone, got %d", n)
	}
	if n := grantsOf(f.OrgA); n != 2 {
		t.Errorf("endpoint delete: want the role's 2 other grants kept, got %d", n)
	}

	// A role takes every grant of it.
	temp := mustRole(f.OrgA, "Temp", "auditLog.view")
	mustGrant(f.OrgA, temp, f.memberB, nil)
	if _, err := pool.Exec(ctx, `DELETE FROM organization.roles WHERE id = $1`, temp); err != nil {
		t.Fatalf("delete role: %v", err)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.role_grants WHERE role_id = $1`, temp); n != 0 {
		t.Errorf("role delete: want its grants gone, got %d", n)
	}

	// Removing a member through the API takes their grants.
	mustGrant(f.OrgA, ops, f.memberB, nil)
	if r := call(f.engine, http.MethodDelete, orgBase(f.OrgA)+"/members/"+f.memberB, ""); r.status != http.StatusNoContent {
		t.Fatalf("remove member: want 204, got %d %s", r.status, r.code)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.role_grants WHERE auth_sub = $1`, f.memberB); n != 0 {
		t.Errorf("member remove: want their grants gone, got %d", n)
	}

	// The purge deletes the organization row, which takes its roles and grants.
	mustGrant(f.OrgB, opsOfB, memberOfB, nil)
	if _, err := pool.Exec(ctx, `DELETE FROM organization.organizations WHERE id = $1`, f.OrgB); err != nil {
		t.Fatalf("purge organization: %v", err)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.roles WHERE organization_id = $1`, f.OrgB) + grantsOf(f.OrgB); n != 0 {
		t.Errorf("organization purge: want its roles and grants gone, got %d rows", n)
	}
}

func TestIntegration_RolesAPI_Lifecycle(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)

	ops := f.createRole(t, "  Ops  ", "webhooks.view", "webhooks.view", "auditLog.view")
	if ops.Name != "Ops" || !slices.Equal(ops.Capabilities, []string{"auditLog.view", "webhooks.view"}) || len(ops.Grants) != 0 {
		t.Errorf("create: want Ops, [auditLog.view webhooks.view], no grants; got %+v", ops)
	}
	if d := time.Since(ops.CreatedAt).Abs(); d > time.Minute {
		t.Errorf("create: created_at %v is %v from now", ops.CreatedAt, d)
	}

	// The same role may be held on the whole organization and on an endpoint.
	wide := f.mustGrant(t, ops.ID, f.memberA, "")
	onX := f.mustGrant(t, ops.ID, f.memberA, f.endpointX)
	if wide.RoleID != ops.ID || wide.AuthSub != f.memberA || wide.WebhookEndpointID != nil {
		t.Errorf("organization-wide grant: got %+v", wide)
	}
	if onX.WebhookEndpointID == nil || *onX.WebhookEndpointID != f.endpointX {
		t.Errorf("endpoint grant: want endpoint %s, got %+v", f.endpointX, onX)
	}

	list := call(f.engine, http.MethodGet, f.roles(), "")
	if list.status != http.StatusOK {
		t.Fatalf("list: want 200, got %d %s", list.status, list.code)
	}
	view := decodeAs[struct {
		Roles               []apiRole `json:"roles"`
		Grantable           []string  `json:"grantable"`
		WebhookCapabilities []string  `json:"webhook_capabilities"`
		Limit               int       `json:"limit"`
	}](t, list.data)
	if len(view.Roles) != 1 || len(view.Roles[0].Grants) != 2 || view.Roles[0].Grants[0].ID != wide.ID {
		t.Errorf("list: want Ops with its 2 grants oldest first, got %+v", view.Roles)
	}
	if !slices.Equal(view.Grantable, []string{"auditLog.view", "billing.view", "webhooks.manage", "webhooks.view"}) ||
		!slices.Equal(view.WebhookCapabilities, []string{"webhooks.manage", "webhooks.view"}) || view.Limit != 10 {
		t.Errorf("list: grantable %v, webhook capabilities %v, limit %d", view.Grantable, view.WebhookCapabilities, view.Limit)
	}

	upd := call(f.engine, http.MethodPatch, f.roles()+"/"+ops.ID, roleBody("Operations", "webhooks.manage", "webhooks.view"))
	if upd.status != http.StatusOK {
		t.Fatalf("update: want 200, got %d %s", upd.status, upd.code)
	}
	if got := decodeAs[apiRole](t, upd.data); got.Name != "Operations" ||
		!slices.Equal(got.Capabilities, []string{"webhooks.manage", "webhooks.view"}) || len(got.Grants) != 2 {
		t.Errorf("update: got %+v", got)
	}

	revoke := f.roles() + "/" + ops.ID + "/grants/" + wide.ID
	if r := call(f.engine, http.MethodDelete, revoke, ""); r.status != http.StatusNoContent {
		t.Errorf("revoke: want 204, got %d %s", r.status, r.code)
	}
	if r := call(f.engine, http.MethodDelete, revoke, ""); r.status != http.StatusNotFound || r.code != "GRANT_NOT_FOUND" {
		t.Errorf("revoke twice: want 404 GRANT_NOT_FOUND, got %d %s", r.status, r.code)
	}
	if r := call(f.engine, http.MethodDelete, f.roles()+"/"+ops.ID, ""); r.status != http.StatusNoContent {
		t.Errorf("delete: want 204, got %d %s", r.status, r.code)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.roles WHERE organization_id = $1`, f.OrgA); n != 0 {
		t.Errorf("delete: want no role left, got %d", n)
	}
}

func TestIntegration_RolesAPI_ErrorCodes(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)
	hooks := f.createRole(t, "Hooks", "webhooks.view")
	auditors := f.createRole(t, "Auditors", "auditLog.view")
	onX := f.mustGrant(t, hooks.ID, f.memberA, f.endpointX)
	roles := f.roles()

	cases := []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"malformed body", http.MethodPost, roles, `{`, 422, "INVALID_REQUEST"},
		{"no name", http.MethodPost, roles, `{"capabilities":["auditLog.view"]}`, 422, "VALIDATION_FAILED"},
		{"blank name", http.MethodPost, roles, roleBody("   ", "auditLog.view"), 422, "VALIDATION_FAILED"},
		{"long name", http.MethodPost, roles, roleBody(strings.Repeat("r", 51), "auditLog.view"), 422, "VALIDATION_FAILED"},
		{"reserved name", http.MethodPost, roles, roleBody(" ADMIN ", "auditLog.view"), 422, "ROLE_NAME_RESERVED"},
		{"no capabilities", http.MethodPost, roles, `{"name":"Empty","capabilities":[]}`, 422, "INVALID_CAPABILITIES"},
		{"unknown capability", http.MethodPost, roles, roleBody("Odd", "nope"), 422, "INVALID_CAPABILITIES"},
		{"owner-only capability", http.MethodPost, roles, roleBody("Danger", "settingsDanger.delete"), 422, "INVALID_CAPABILITIES"},
		{"manage without view", http.MethodPost, roles, roleBody("Writers", "webhooks.manage"), 422, "INVALID_CAPABILITIES"},
		{"name taken", http.MethodPost, roles, roleBody("HOOKS", "auditLog.view"), 409, "ROLE_NAME_TAKEN"},
		{"renamed to a taken name", http.MethodPatch, roles + "/" + auditors.ID, roleBody("hooks", "auditLog.view"), 409, "ROLE_NAME_TAKEN"},
		{"update an unknown role", http.MethodPatch, roles + "/" + missingID, roleBody("X", "auditLog.view"), 404, "ROLE_NOT_FOUND"},
		{"update a malformed id", http.MethodPatch, roles + "/not-a-uuid", roleBody("X", "auditLog.view"), 404, "ROLE_NOT_FOUND"},
		{"update a urn id Postgres rejects", http.MethodPatch, roles + "/urn:uuid:" + missingID, roleBody("X", "auditLog.view"), 404, "ROLE_NOT_FOUND"},
		{"edit away the webhook capability of a role granted on an endpoint", http.MethodPatch, roles + "/" + hooks.ID, roleBody("Hooks", "auditLog.view"), 422, "ROLE_NOT_APPLICABLE"},
		{"delete an unknown role", http.MethodDelete, roles + "/" + missingID, "", 404, "ROLE_NOT_FOUND"},
		{"delete a malformed id", http.MethodDelete, roles + "/not-a-uuid", "", 404, "ROLE_NOT_FOUND"},
		{"grant an unknown role", http.MethodPost, roles + "/" + missingID + "/grants", grantBody(f.memberA, ""), 404, "ROLE_NOT_FOUND"},
		{"grant a malformed role id", http.MethodPost, roles + "/not-a-uuid/grants", grantBody(f.memberA, ""), 404, "ROLE_NOT_FOUND"},
		{"grant without auth_sub", http.MethodPost, roles + "/" + hooks.ID + "/grants", `{}`, 422, "VALIDATION_FAILED"},
		{"grant on a malformed endpoint id", http.MethodPost, roles + "/" + hooks.ID + "/grants", `{"auth_sub":"x","webhook_endpoint_id":"nope"}`, 422, "VALIDATION_FAILED"},
		{"grant to the owner", http.MethodPost, roles + "/" + hooks.ID + "/grants", grantBody(f.OwnerA, ""), 422, "CANNOT_GRANT_OWNER"},
		{"grant to a non-member", http.MethodPost, roles + "/" + hooks.ID + "/grants", grantBody("not_a_member", ""), 404, "MEMBER_NOT_FOUND"},
		{"grant on an unknown endpoint", http.MethodPost, roles + "/" + hooks.ID + "/grants", grantBody(f.memberA, missingID), 404, "WEBHOOK_NOT_FOUND"},
		{"grant on an endpoint a role without a webhook capability", http.MethodPost, roles + "/" + auditors.ID + "/grants", grantBody(f.memberA, f.endpointX), 422, "ROLE_NOT_APPLICABLE"},
		{"grant the same scope twice", http.MethodPost, roles + "/" + hooks.ID + "/grants", grantBody(f.memberA, f.endpointX), 409, "GRANT_EXISTS"},
		{"revoke an unknown grant", http.MethodDelete, roles + "/" + hooks.ID + "/grants/" + missingID, "", 404, "GRANT_NOT_FOUND"},
		{"revoke a malformed grant id", http.MethodDelete, roles + "/" + hooks.ID + "/grants/not-a-uuid", "", 404, "GRANT_NOT_FOUND"},
		{"revoke through a malformed role id", http.MethodDelete, roles + "/not-a-uuid/grants/" + onX.ID, "", 404, "ROLE_NOT_FOUND"},
		{"revoke a grant through another role", http.MethodDelete, roles + "/" + auditors.ID + "/grants/" + onX.ID, "", 404, "GRANT_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r := call(f.engine, tc.method, tc.path, tc.body); r.status != tc.status || r.code != tc.code {
				t.Errorf("want %d %s, got %d %s", tc.status, tc.code, r.status, r.code)
			}
		})
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.role_grants WHERE id = $1`, onX.ID); n != 1 {
		t.Errorf("after the refused requests: want the grant on X kept, got %d rows", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.roles WHERE id = $1 AND capabilities = '{webhooks.view}'`, hooks.ID); n != 1 {
		t.Errorf("after the refused edit: want Hooks unchanged")
	}
}

func TestIntegration_RoleCreate_ConcurrentCreatesStopAtTheLimit(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)

	results := make([]apiResult, 12)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			results[i] = call(f.engine, http.MethodPost, f.roles(), roleBody(fmt.Sprintf("Role %02d", i), "auditLog.view"))
		})
	}
	wg.Wait()

	created, limited := 0, 0
	for _, r := range results {
		switch {
		case r.status == http.StatusCreated:
			created++
		case r.status == http.StatusUnprocessableEntity && r.code == "ROLE_LIMIT_REACHED":
			limited++
		default:
			t.Errorf("unexpected answer %d %s", r.status, r.code)
		}
	}
	if created != 10 || limited != 2 {
		t.Errorf("want 10 created and 2 ROLE_LIMIT_REACHED, got %d and %d", created, limited)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM organization.roles WHERE organization_id = $1`, f.OrgA); n != 10 {
		t.Errorf("want exactly 10 roles stored, got %d", n)
	}
}

// An edit that removes a role's webhook capability and a grant of that role on an endpoint lock the
// same role row, so one of them always sees the other.
func TestIntegration_RoleEditRacingAnEndpointGrant_LeavesNoInertGrant(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)

	for i := range 8 {
		role := f.createRole(t, fmt.Sprintf("Race %d", i), "webhooks.view")
		var edit, grant apiResult
		var wg sync.WaitGroup
		wg.Go(func() {
			edit = call(f.engine, http.MethodPatch, f.roles()+"/"+role.ID, roleBody(role.Name, "auditLog.view"))
		})
		wg.Go(func() { grant = f.grant(role.ID, f.memberA, f.endpointX) })
		wg.Wait()

		editWon := edit.status == http.StatusOK && grant.code == "ROLE_NOT_APPLICABLE"
		grantWon := grant.status == http.StatusCreated && edit.code == "ROLE_NOT_APPLICABLE"
		if !editWon && !grantWon {
			t.Errorf("round %d: want exactly one to win and the other ROLE_NOT_APPLICABLE, got edit %d %s, grant %d %s",
				i, edit.status, edit.code, grant.status, grant.code)
		}
		if n := countRows(t, pool, `
			SELECT count(*) FROM organization.role_grants g
			JOIN organization.roles r ON r.organization_id = g.organization_id AND r.id = g.role_id
			WHERE g.organization_id = $1 AND g.webhook_endpoint_id IS NOT NULL
			  AND NOT r.capabilities && ARRAY['webhooks.view', 'webhooks.manage']`, f.OrgA); n != 0 {
			t.Errorf("round %d: %d endpoint grants of a role with no webhook capability", i, n)
		}
		if r := call(f.engine, http.MethodDelete, f.roles()+"/"+role.ID, ""); r.status != http.StatusNoContent {
			t.Fatalf("round %d: delete role: %d %s", i, r.status, r.code)
		}
	}
}

func TestIntegration_RoleChanges_ClearGranteesCachedAccess(t *testing.T) {
	pool := testPool(t)
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set")
	}
	client, err := cache.NewClient(t.Context(), config.RedisConfig{URL: url})
	if err != nil {
		t.Fatalf("redis client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	f := newRoleFixture(t, pool)
	// The handlers take the invalidator when the routes are registered, so this engine is built
	// after it is set, with the cached reader in front of the organization middleware as in cmd/api.
	mod := organization.NewModuleForTest(pool)
	cached := cache.NewCachedOrganizationReader(mod, client)
	mod.SetCacheInvalidator(cached)
	gin.SetMode(gin.TestMode)
	f.engine = gin.New()
	pass := func(c *gin.Context) { c.Next() }
	mod.Register(f.engine.Group("/api"), httpserver.RouteDeps{
		Auth: func(c *gin.Context) {
			c.Set("auth.claims", middleware.Claims{Subject: f.OwnerA})
			c.Next()
		},
		RateLimit: pass, Org: middleware.NewOrganizationMiddleware(cached), MFA: pass,
	})
	// Reading through the cache stores the answer for 10 s, so a stale answer below means the
	// change did not clear it.
	access := func() contracts.Access {
		t.Helper()
		a, err := cached.GetMemberAccess(t.Context(), f.OrgA, f.memberA)
		if err != nil {
			t.Fatalf("GetMemberAccess: %v", err)
		}
		return a
	}

	role := f.createRole(t, "Auditors", "auditLog.view")
	if access().Can(contracts.CapAuditLogView, "") {
		t.Fatal("before the grant: want no auditLog.view")
	}
	grant := f.mustGrant(t, role.ID, f.memberA, "")
	if !access().Can(contracts.CapAuditLogView, "") {
		t.Error("after the grant: the cached access still lacks auditLog.view")
	}
	if r := call(f.engine, http.MethodPatch, f.roles()+"/"+role.ID, roleBody("Billing", "billing.view")); r.status != http.StatusOK {
		t.Fatalf("edit: %d %s", r.status, r.code)
	}
	if a := access(); a.Can(contracts.CapAuditLogView, "") || !a.Can(contracts.CapBillingView, "") {
		t.Errorf("after the edit: the cached access is stale: %+v", a)
	}
	if r := call(f.engine, http.MethodDelete, f.roles()+"/"+role.ID+"/grants/"+grant.ID, ""); r.status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", r.status, r.code)
	}
	if access().Can(contracts.CapBillingView, "") {
		t.Error("after the revoke: the cached access still holds billing.view")
	}
	f.mustGrant(t, role.ID, f.memberA, "")
	if !access().Can(contracts.CapBillingView, "") {
		t.Error("after the second grant: the cached access lacks billing.view")
	}
	if r := call(f.engine, http.MethodDelete, f.roles()+"/"+role.ID, ""); r.status != http.StatusNoContent {
		t.Fatalf("delete role: %d %s", r.status, r.code)
	}
	if access().Can(contracts.CapBillingView, "") {
		t.Error("after the role delete: the cached access still holds billing.view")
	}
}

func TestIntegration_ListWebhooks_FollowsGrants(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)
	member := organization.NewModuleEngine(pool, f.memberA)
	hooks := orgBase(f.OrgA) + "/webhooks"
	listed := func() (int, []string) {
		t.Helper()
		r := call(member, http.MethodGet, hooks, "")
		if r.status != http.StatusOK {
			return r.status, nil
		}
		var ids []string
		for _, e := range decodeAs[[]struct {
			ID string `json:"id"`
		}](t, r.data) {
			ids = append(ids, e.ID)
		}
		slices.Sort(ids)
		return r.status, ids
	}

	w := httptest.NewRecorder()
	member.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodGet, hooks, ""))
	if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != `{"error":"insufficient permissions"}` {
		t.Errorf("no grant: want the RBAC denial, got %d %s", w.Code, w.Body)
	}

	viewers := f.createRole(t, "Viewers", "webhooks.view")
	f.mustGrant(t, viewers.ID, f.memberA, f.endpointX)
	if status, ids := listed(); status != http.StatusOK || !slices.Equal(ids, []string{f.endpointX}) {
		t.Errorf("grant on X: want only X, got %d %v", status, ids)
	}
	for path, want := range map[string]int{
		hooks + "/" + f.endpointX + "/deliveries": http.StatusOK,
		hooks + "/" + f.endpointY + "/deliveries": http.StatusForbidden,
	} {
		if r := call(member, http.MethodGet, path, ""); r.status != want {
			t.Errorf("grant on X, GET %s: want %d, got %d %s", path, want, r.status, r.code)
		}
	}
	if r := call(member, http.MethodPatch, hooks+"/"+f.endpointX, `{"url":"https://example.com/x2"}`); r.status != http.StatusForbidden {
		t.Errorf("view-only grant on X, PATCH X: want 403, got %d %s", r.status, r.code)
	}

	f.mustGrant(t, viewers.ID, f.memberA, "")
	want := []string{f.endpointX, f.endpointY}
	slices.Sort(want)
	if status, ids := listed(); status != http.StatusOK || !slices.Equal(ids, want) {
		t.Errorf("organization-wide grant: want every endpoint, got %d %v", status, ids)
	}
}

func TestIntegration_RoleChanges_AreAudited(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)
	writer := audit.NewWriter(pool, slog.Default(), 90)
	stopWriter := sync.OnceFunc(writer.Stop)
	t.Cleanup(func() {
		stopWriter()
		pool.Exec(context.Background(), `DELETE FROM audit.events WHERE organization_id = $1`, f.OrgA)
	})
	engine := auditEngine(pool, f.OwnerA, writer)
	roles := f.roles()

	created := call(engine, http.MethodPost, roles, roleBody("Auditors", "auditLog.view"))
	if created.status != http.StatusCreated {
		t.Fatalf("create: %d %s", created.status, created.code)
	}
	role := decodeAs[apiRole](t, created.data)
	steps := []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPatch, roles + "/" + role.ID, roleBody("Billing", "billing.view"), http.StatusOK},
		{http.MethodPost, roles + "/" + role.ID + "/grants", grantBody(f.memberA, ""), http.StatusCreated},
	}
	for _, s := range steps {
		if r := call(engine, s.method, s.path, s.body); r.status != s.status {
			t.Fatalf("%s %s: want %d, got %d %s", s.method, s.path, s.status, r.status, r.code)
		}
	}
	grantID := ""
	if err := pool.QueryRow(t.Context(), `SELECT id FROM organization.role_grants WHERE role_id = $1`, role.ID).Scan(&grantID); err != nil {
		t.Fatalf("read grant: %v", err)
	}
	if r := call(engine, http.MethodDelete, roles+"/"+role.ID+"/grants/"+grantID, ""); r.status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", r.status, r.code)
	}
	regrant := f.mustGrant(t, role.ID, f.memberA, "")
	if r := call(engine, http.MethodDelete, roles+"/"+role.ID, ""); r.status != http.StatusNoContent {
		t.Fatalf("delete: %d %s", r.status, r.code)
	}
	// A grantee may act on single endpoints, and an endpoint delete or a member removal ends grants, so
	// each of these rows names its endpoint or member.
	hooks := orgBase(f.OrgA) + "/webhooks"
	added := call(engine, http.MethodPost, hooks, `{"url":"https://example.com/z"}`)
	if added.status != http.StatusCreated {
		t.Fatalf("create endpoint: %d %s", added.status, added.code)
	}
	newEndpoint := decodeAs[struct {
		ID string `json:"id"`
	}](t, added.data).ID
	for _, s := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPatch, hooks + "/" + f.endpointX, `{"url":"https://example.com/x2"}`, http.StatusOK},
		{http.MethodPost, hooks + "/" + f.endpointX + "/rotate-secret", "", http.StatusOK},
		{http.MethodPost, hooks + "/" + f.endpointX + "/deliveries/retry-failed", "", http.StatusOK},
		{http.MethodDelete, hooks + "/" + f.endpointY, "", http.StatusNoContent},
		{http.MethodDelete, orgBase(f.OrgA) + "/members/" + f.memberB, "", http.StatusNoContent},
	} {
		if r := call(engine, s.method, s.path, s.body); r.status != s.status {
			t.Fatalf("%s %s: want %d, got %d %s", s.method, s.path, s.status, r.status, r.code)
		}
	}
	stopWriter()

	type meta struct {
		Before json.RawMessage `json:"before"`
		After  json.RawMessage `json:"after"`
	}
	rows, err := pool.Query(t.Context(), `SELECT action, resource, metadata FROM audit.events
		WHERE organization_id = $1 ORDER BY created_at`, f.OrgA)
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	got := map[string]meta{}
	for rows.Next() {
		var action, resource string
		var raw []byte
		if err := rows.Scan(&action, &resource, &raw); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		var m meta
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("audit metadata %s: %v", raw, err)
		}
		got[action+" "+resource] = m
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read audit rows: %v", err)
	}

	const orgPrefix = "/api/organizations/:organizationID"
	const prefix = orgPrefix + "/roles"
	sameJSON := func(raw json.RawMessage, want string) bool {
		var a, b any
		return json.Unmarshal(raw, &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
	}
	checks := []struct {
		key, before, after string
	}{
		{"POST " + prefix, "", fmt.Sprintf(`{"id":%q,"name":"Auditors","capabilities":["auditLog.view"]}`, role.ID)},
		{"PATCH " + prefix + "/:roleID", fmt.Sprintf(`{"id":%q,"name":"Auditors","capabilities":["auditLog.view"]}`, role.ID),
			fmt.Sprintf(`{"id":%q,"name":"Billing","capabilities":["billing.view"]}`, role.ID)},
		{"POST " + prefix + "/:roleID/grants", "", fmt.Sprintf(`{"id":%q,"role_id":%q,"role_name":"Billing","auth_sub":%q,"webhook_endpoint_id":null}`, grantID, role.ID, f.memberA)},
		{"DELETE " + prefix + "/:roleID", fmt.Sprintf(`{"id":%q,"name":"Billing","capabilities":["billing.view"],"grants":[{"id":%q,"auth_sub":%q,"webhook_endpoint_id":null}]}`, role.ID, regrant.ID, f.memberA), ""},
		{"POST " + orgPrefix + "/webhooks", "", fmt.Sprintf(`{"id":%q}`, newEndpoint)},
		{"PATCH " + orgPrefix + "/webhooks/:webhookID", fmt.Sprintf(`{"id":%q}`, f.endpointX), ""},
		{"webhook.secret_rotated " + orgPrefix + "/webhooks/:webhookID/rotate-secret", fmt.Sprintf(`{"id":%q}`, f.endpointX), ""},
		{"POST " + orgPrefix + "/webhooks/:webhookID/deliveries/retry-failed", fmt.Sprintf(`{"id":%q}`, f.endpointX), ""},
		{"DELETE " + orgPrefix + "/webhooks/:webhookID", fmt.Sprintf(`{"id":%q}`, f.endpointY), ""},
		{"member.removed " + orgPrefix + "/members/:authSub", fmt.Sprintf(`{"auth_sub":%q}`, f.memberB), ""},
	}
	for _, c := range checks {
		m, ok := got[c.key]
		if !ok {
			t.Errorf("%s: no audit row", c.key)
			continue
		}
		if (c.before == "" && m.Before != nil) || (c.before != "" && !sameJSON(m.Before, c.before)) {
			t.Errorf("%s: before = %s, want %s", c.key, m.Before, c.before)
		}
		if (c.after == "" && m.After != nil) || (c.after != "" && !sameJSON(m.After, c.after)) {
			t.Errorf("%s: after = %s, want %s", c.key, m.After, c.after)
		}
	}
	revoked, ok := got["DELETE "+prefix+"/:roleID/grants/:grantID"]
	if !ok {
		t.Fatal("revoke: no audit row")
	}
	if g := decodeAs[apiGrant](t, revoked.Before); g.ID != grantID || g.RoleID != role.ID || g.AuthSub != f.memberA || revoked.After != nil {
		t.Errorf("revoke: before = %s, after = %s", revoked.Before, revoked.After)
	}
}

// A member who becomes owner loses their grants, so none of them comes back when ownership moves on.
func TestIntegration_TransferOwnership_ClearsTheNewOwnersGrants(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)
	hooks := f.createRole(t, "Hooks", "webhooks.manage", "webhooks.view")
	f.mustGrant(t, hooks.ID, f.memberA, "")
	f.mustGrant(t, hooks.ID, f.memberA, f.endpointX)
	f.mustGrant(t, hooks.ID, f.memberB, "")

	if r := call(f.engine, http.MethodPost, orgBase(f.OrgA)+"/transfer", fmt.Sprintf(`{"auth_sub":%q}`, f.memberA)); r.status != http.StatusNoContent {
		t.Fatalf("transfer: want 204, got %d %s", r.status, r.code)
	}
	grantsOf := func(authSub string) int {
		return countRows(t, pool, `SELECT count(*) FROM organization.role_grants WHERE organization_id = $1 AND auth_sub = $2`, f.OrgA, authSub)
	}
	if n := grantsOf(f.memberA); n != 0 {
		t.Errorf("new owner: want no grants, got %d", n)
	}
	if n := grantsOf(f.memberB); n != 1 {
		t.Errorf("another member: want the grant kept, got %d", n)
	}
}

// A GET /organizations/:id carries the caller's access, which is all the web app checks.
func TestIntegration_GetOrganization_CarriesTheCallersAccess(t *testing.T) {
	pool := testPool(t)
	f := newRoleFixture(t, pool)
	auditors := f.createRole(t, "Auditors", "auditLog.view")
	viewers := f.createRole(t, "Viewers", "webhooks.view")
	f.mustGrant(t, auditors.ID, f.memberA, "")
	f.mustGrant(t, viewers.ID, f.memberA, f.endpointX)

	accessOf := func(engine http.Handler) json.RawMessage {
		t.Helper()
		r := call(engine, http.MethodGet, orgBase(f.OrgA), "")
		if r.status != http.StatusOK {
			t.Fatalf("GET organization: want 200, got %d %s", r.status, r.code)
		}
		return decodeAs[struct {
			Access json.RawMessage `json:"access"`
		}](t, r.data).Access
	}

	owner := decodeAs[map[string]json.RawMessage](t, accessOf(f.engine))
	if string(owner["role"]) != `"owner"` || string(owner["resources"]) != "{}" {
		t.Errorf("owner: want role owner and resources {}, got role %s, resources %s", owner["role"], owner["resources"])
	}

	capabilities := append(slices.Clone(contracts.BuiltInCapabilities(contracts.RoleMember)), contracts.CapAuditLogView)
	slices.Sort(capabilities)
	want := contracts.Access{
		Role:         contracts.RoleMember,
		Capabilities: capabilities,
		Resources:    map[string][]contracts.Capability{f.endpointX: {contracts.CapWebhooksView}},
	}
	if got := decodeAs[contracts.Access](t, accessOf(organization.NewModuleEngine(pool, f.memberA))); !reflect.DeepEqual(got, want) {
		t.Errorf("member with grants: got %+v, want %+v", got, want)
	}
}
