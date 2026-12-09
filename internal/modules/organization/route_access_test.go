package organization

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/httpserver"
	"github.com/aasumitro/stratum/internal/platform/httpserver/middleware"
)

// rbacDeniedBody is the answer of the RBAC layer to a refused caller, written before any handler runs.
const rbacDeniedBody = `{"error":"insufficient permissions"}`

const (
	routeAccessOrgID = "0ac00000-0000-0000-0000-000000000001"
	// routeAccessParamID fills every other path parameter.
	routeAccessParamID = "0ac00000-0000-0000-0000-000000000002"
)

var (
	routeAccessEveryone  = []string{contracts.RoleOwner, contracts.RoleAdmin, contracts.RoleMember}
	routeAccessAdminUp   = []string{contracts.RoleOwner, contracts.RoleAdmin}
	routeAccessOwnerOnly = []string{contracts.RoleOwner}
)

// scopedRouteAccess is every route under /organizations/:organizationID with the built-in roles its RBAC check
// lets through. Every existing membership keeps exactly this access.
var scopedRouteAccess = map[string][]string{
	"GET /organizations/:organizationID":            routeAccessEveryone,
	"PATCH /organizations/:organizationID":          routeAccessOwnerOnly,
	"DELETE /organizations/:organizationID":         routeAccessOwnerOnly,
	"DELETE /organizations/:organizationID/leave":   routeAccessEveryone,
	"POST /organizations/:organizationID/transfer":  routeAccessOwnerOnly,
	"PATCH /organizations/:organizationID/settings": routeAccessOwnerOnly,
	"POST /organizations/:organizationID/suspend":   routeAccessOwnerOnly,
	"POST /organizations/:organizationID/unsuspend": routeAccessOwnerOnly,

	"POST /organizations/:organizationID/invite-code":  routeAccessOwnerOnly,
	"PATCH /organizations/:organizationID/invite-code": routeAccessOwnerOnly,

	"GET /organizations/:organizationID/members":                     routeAccessEveryone,
	"POST /organizations/:organizationID/members":                    routeAccessAdminUp,
	"POST /organizations/:organizationID/members/import":             routeAccessAdminUp,
	"DELETE /organizations/:organizationID/members/:authSub":         routeAccessAdminUp,
	"PATCH /organizations/:organizationID/members/:authSub/role":     routeAccessAdminUp,
	"POST /organizations/:organizationID/members/:authSub/suspend":   routeAccessAdminUp,
	"POST /organizations/:organizationID/members/:authSub/reinstate": routeAccessAdminUp,

	"GET /organizations/:organizationID/audit-log":        routeAccessAdminUp,
	"GET /organizations/:organizationID/audit-log/export": routeAccessAdminUp,

	"GET /organizations/:organizationID/invitations":                  routeAccessAdminUp,
	"POST /organizations/:organizationID/invitations":                 routeAccessAdminUp,
	"DELETE /organizations/:organizationID/invitations/:invitationID": routeAccessAdminUp,

	"POST /organizations/:organizationID/webhooks":                                         routeAccessOwnerOnly,
	"GET /organizations/:organizationID/webhooks":                                          routeAccessOwnerOnly,
	"PATCH /organizations/:organizationID/webhooks/:webhookID":                             routeAccessOwnerOnly,
	"DELETE /organizations/:organizationID/webhooks/:webhookID":                            routeAccessOwnerOnly,
	"POST /organizations/:organizationID/webhooks/:webhookID/rotate-secret":                routeAccessOwnerOnly,
	"POST /organizations/:organizationID/webhooks/:webhookID/test-event":                   routeAccessOwnerOnly,
	"GET /organizations/:organizationID/webhooks/:webhookID/deliveries":                    routeAccessOwnerOnly,
	"POST /organizations/:organizationID/webhooks/:webhookID/deliveries/:deliveryID/retry": routeAccessOwnerOnly,
	"POST /organizations/:organizationID/webhooks/:webhookID/deliveries/retry-failed":      routeAccessOwnerOnly,

	"POST /organizations/:organizationID/logo": routeAccessAdminUp,

	"GET /organizations/:organizationID/roles":                            routeAccessOwnerOnly,
	"POST /organizations/:organizationID/roles":                           routeAccessOwnerOnly,
	"PATCH /organizations/:organizationID/roles/:roleID":                  routeAccessOwnerOnly,
	"DELETE /organizations/:organizationID/roles/:roleID":                 routeAccessOwnerOnly,
	"POST /organizations/:organizationID/roles/:roleID/grants":            routeAccessOwnerOnly,
	"DELETE /organizations/:organizationID/roles/:roleID/grants/:grantID": routeAccessOwnerOnly,
}

var routeParam = regexp.MustCompile(`:[A-Za-z]+`)

// The callers with custom roles: two members, one with an organization-wide grant, the other with
// a grant on the endpoint the request names, and one with a grant on another endpoint.
const (
	memberWithAuditLog          = "member + auditLog.view"
	memberManagingThisEndpoint  = "member + webhooks.manage on the requested endpoint"
	memberManagingOtherEndpoint = "member + webhooks.manage on another endpoint"
	routeAccessOtherEndpointID  = "0ac00000-0000-0000-0000-000000000003"
)

var webhookManager = []contracts.Capability{contracts.CapWebhooksManage, contracts.CapWebhooksView}

// routeAccessCallers is the access the organization stub sets for each X-Test-Caller.
var routeAccessCallers = map[string]contracts.Access{
	contracts.RoleOwner:  newAccess(contracts.RoleOwner, nil),
	contracts.RoleAdmin:  newAccess(contracts.RoleAdmin, nil),
	contracts.RoleMember: newAccess(contracts.RoleMember, nil),
	memberWithAuditLog: newAccess(contracts.RoleMember, []roleGrant{
		{capabilities: []contracts.Capability{contracts.CapAuditLogView}},
	}),
	memberManagingThisEndpoint: newAccess(contracts.RoleMember, []roleGrant{
		{webhookEndpointID: routeAccessParamID, capabilities: webhookManager},
	}),
	memberManagingOtherEndpoint: newAccess(contracts.RoleMember, []roleGrant{
		{webhookEndpointID: routeAccessOtherEndpointID, capabilities: webhookManager},
	}),
}

// newRouteAccessEngine mounts the module's routes behind stub dependencies. The organization stub
// stores an active organization and the caller named by the X-Test-Caller header. A handler that
// reaches the nil service panics and answers 500, so every request either stops at the RBAC layer
// or passes it. A nil mfa lets every request through the MFA step-up.
func newRouteAccessEngine(register func(*gin.RouterGroup, httpserver.RouteDeps), mfa gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		c.AbortWithStatus(http.StatusInternalServerError)
	}))
	pass := func(c *gin.Context) { c.Next() }
	if mfa == nil {
		mfa = pass
	}
	deps := httpserver.RouteDeps{
		Auth: func(c *gin.Context) {
			c.Set("auth.claims", middleware.Claims{Subject: "sub_caller"})
			c.Next()
		},
		Org: func(c *gin.Context) {
			c.Set("organization.organization", contracts.OrganizationInfo{
				ID: routeAccessOrgID, Status: "active", OwnerID: "sub_owner",
			})
			middleware.SetAccess(c, routeAccessCallers[c.GetHeader("X-Test-Caller")])
			c.Next()
		},
		RateLimit: pass, MFA: mfa, RLS: pass, Idempotency: pass,
	}
	register(e.Group(""), deps)
	return e
}

// serveAs sends one request to the route pattern path, its parameters filled in, as caller.
func serveAs(e *gin.Engine, method, path, caller string) *httptest.ResponseRecorder {
	path = routeParam.ReplaceAllStringFunc(path, func(p string) string {
		if p == ":organizationID" {
			return routeAccessOrgID
		}
		return routeAccessParamID
	})
	req := httpserver.JSONTestRequest(method, path, "{}")
	req.Header.Set("X-Test-Caller", caller)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	return w
}

// deniedByRBAC reports whether the request stopped at the RBAC layer.
func deniedByRBAC(e *gin.Engine, method, path, caller string) bool {
	w := serveAs(e, method, path, caller)
	return w.Code == http.StatusForbidden && strings.TrimSpace(w.Body.String()) == rbacDeniedBody
}

// assertRouteAccess checks every registered route under prefix against access, and fails on a
// route missing from access or pinned but never registered.
func assertRouteAccess(t *testing.T, e *gin.Engine, prefix string, access map[string][]string) {
	t.Helper()
	seen := map[string]bool{}
	for _, r := range e.Routes() {
		if !strings.HasPrefix(r.Path, prefix) {
			continue
		}
		key := r.Method + " " + r.Path
		seen[key] = true
		allowed, ok := access[key]
		if !ok {
			t.Errorf("%s: route is not pinned", key)
			continue
		}
		for _, caller := range routeAccessEveryone {
			want := !slices.Contains(allowed, caller)
			if got := deniedByRBAC(e, r.Method, r.Path, caller); got != want {
				t.Errorf("%s as %s: denied = %v, want %v", key, caller, got, want)
			}
		}
	}
	for key := range access {
		if !seen[key] {
			t.Errorf("%s: pinned but not registered", key)
		}
	}
}

func TestScopedRoutesKeepBuiltInRoleAccess(t *testing.T) {
	e := newRouteAccessEngine((&Module{}).Register, nil)
	assertRouteAccess(t, e, "/organizations/:organizationID", scopedRouteAccess)
}

// TestScopedRoutesFollowCustomRoleGrants pins what a grant adds to a member: an organization-wide
// grant opens its routes, an endpoint grant opens that endpoint's routes alone, and neither opens
// POST /webhooks. GET /webhooks passes the RBAC layer for any webhook grant, as its handler filters.
func TestScopedRoutesFollowCustomRoleGrants(t *testing.T) {
	const p = "/organizations/:organizationID"
	endpointRoutes := []string{
		"GET " + p + "/webhooks",
		"PATCH " + p + "/webhooks/:webhookID",
		"DELETE " + p + "/webhooks/:webhookID",
		"POST " + p + "/webhooks/:webhookID/rotate-secret",
		"POST " + p + "/webhooks/:webhookID/test-event",
		"GET " + p + "/webhooks/:webhookID/deliveries",
		"POST " + p + "/webhooks/:webhookID/deliveries/:deliveryID/retry",
		"POST " + p + "/webhooks/:webhookID/deliveries/retry-failed",
	}
	added := map[string][]string{
		memberWithAuditLog:          {"GET " + p + "/audit-log", "GET " + p + "/audit-log/export"},
		memberManagingThisEndpoint:  endpointRoutes,
		memberManagingOtherEndpoint: {"GET " + p + "/webhooks"},
	}
	e := newRouteAccessEngine((&Module{}).Register, nil)
	for caller, extra := range added {
		for _, r := range e.Routes() {
			if !strings.HasPrefix(r.Path, p) {
				continue
			}
			key := r.Method + " " + r.Path
			allowed := slices.Contains(scopedRouteAccess[key], contracts.RoleMember) || slices.Contains(extra, key)
			if denied := deniedByRBAC(e, r.Method, r.Path, caller); denied == allowed {
				t.Errorf("%s as %s: denied = %v, want %v", key, caller, denied, !allowed)
			}
		}
	}
}

// TestScopedRoutesRequireMFA pins the routes behind the MFA step-up: a refusing step-up stops
// exactly these for the owner, who passes every RBAC check.
func TestScopedRoutesRequireMFA(t *testing.T) {
	const p = "/organizations/:organizationID"
	want := []string{
		"DELETE " + p,
		"POST " + p + "/transfer",
		"POST " + p + "/suspend",
		"POST " + p + "/unsuspend",
		"POST " + p + "/roles",
		"PATCH " + p + "/roles/:roleID",
		"DELETE " + p + "/roles/:roleID",
		"POST " + p + "/roles/:roleID/grants",
		"DELETE " + p + "/roles/:roleID/grants/:grantID",
	}
	e := newRouteAccessEngine((&Module{}).Register, func(c *gin.Context) { c.AbortWithStatus(http.StatusTeapot) })
	var got []string
	for _, r := range e.Routes() {
		if strings.HasPrefix(r.Path, p) && serveAs(e, r.Method, r.Path, contracts.RoleOwner).Code == http.StatusTeapot {
			got = append(got, r.Method+" "+r.Path)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("routes behind the MFA step-up:\n got %v\nwant %v", got, want)
	}
}
