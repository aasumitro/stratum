package billing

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

const rbacDeniedBody = `{"error":"insufficient permissions"}`

var (
	billingEveryone  = []string{contracts.RoleOwner, contracts.RoleAdmin, contracts.RoleMember}
	billingOwnerOnly = []string{contracts.RoleOwner}
)

// billingRouteAccess is every organization billing route with the built-in roles its RBAC check
// lets through. Reads stay open to every member: the billing-gate state is computed from them.
var billingRouteAccess = map[string][]string{
	"GET /organizations/:organizationID/billing":                         billingEveryone,
	"GET /organizations/:organizationID/billing/history":                 billingEveryone,
	"GET /organizations/:organizationID/billing/invoices":                billingEveryone,
	"GET /organizations/:organizationID/billing/payments":                billingEveryone,
	"GET /organizations/:organizationID/billing/invoices/:invoiceID/pdf": billingEveryone,
	"GET /organizations/:organizationID/billing/payment-links":           billingEveryone,
	"GET /organizations/:organizationID/billing/usage":                   billingEveryone,
	"GET /organizations/:organizationID/billing/features":                billingEveryone,
	"GET /organizations/:organizationID/billing/addons":                  billingEveryone,
	"GET /organizations/:organizationID/billing/plans/catalog":           billingEveryone,
	"GET /organizations/:organizationID/billing/addons/catalog":          billingEveryone,
	"GET /organizations/:organizationID/billing/coupons":                 billingEveryone,
	"GET /organizations/:organizationID/billing/preview":                 billingEveryone,

	"PATCH /organizations/:organizationID/billing/plan":                   billingOwnerOnly,
	"POST /organizations/:organizationID/billing/downgrade/undo":          billingOwnerOnly,
	"POST /organizations/:organizationID/billing/cancel":                  billingOwnerOnly,
	"POST /organizations/:organizationID/billing/cancel/undo":             billingOwnerOnly,
	"POST /organizations/:organizationID/billing/usage":                   billingOwnerOnly,
	"POST /organizations/:organizationID/billing/coupons/redeem":          billingOwnerOnly,
	"DELETE /organizations/:organizationID/billing/addons/:addonID":       billingOwnerOnly,
	"POST /organizations/:organizationID/billing/addons/:addonID/undo":    billingOwnerOnly,
	"POST /organizations/:organizationID/billing/resume":                  billingOwnerOnly,
	"POST /organizations/:organizationID/billing/extend":                  billingOwnerOnly,
	"POST /organizations/:organizationID/billing/activate":                billingOwnerOnly,
	"POST /organizations/:organizationID/billing/invoices/:invoiceID/pay": billingOwnerOnly,
	"POST /organizations/:organizationID/billing/addons":                  billingOwnerOnly,
	"POST /organizations/:organizationID/billing/downgrade":               billingOwnerOnly,
}

var billingRouteParam = regexp.MustCompile(`:[A-Za-z]+`)

// memberWithBillingView holds a custom role with billing.view. It only reveals the Billing page, so
// it reaches exactly the routes a member reaches.
const memberWithBillingView = "member + billing.view"

// TestBillingRoutesKeepBuiltInRoleAccess mounts the billing routes behind stub dependencies; the
// organization stub stores the caller named by X-Test-Caller. A handler that reaches the nil
// service panics and answers 500, so every request either stops at the RBAC layer or passes it.
func TestBillingRoutesKeepBuiltInRoleAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		c.AbortWithStatus(http.StatusInternalServerError)
	}))
	pass := func(c *gin.Context) { c.Next() }
	(&Module{}).Register(e.Group(""), httpserver.RouteDeps{
		Auth: func(c *gin.Context) {
			c.Set("auth.claims", middleware.Claims{Subject: "sub_caller"})
			c.Next()
		},
		Org: func(c *gin.Context) {
			c.Set("organization.organization", contracts.OrganizationInfo{
				ID: "0f6b1d6e-1c1e-4a39-9a51-6f3f0e0b2a10", Status: "active", OwnerID: "sub_owner",
			})
			role := c.GetHeader("X-Test-Caller")
			access := contracts.Access{Role: role, Capabilities: contracts.BuiltInCapabilities(role)}
			if role == memberWithBillingView {
				access = contracts.Access{Role: contracts.RoleMember, Capabilities: append(
					contracts.BuiltInCapabilities(contracts.RoleMember), contracts.CapBillingView)}
			}
			middleware.SetAccess(c, access)
			c.Next()
		},
		RateLimit: pass, MFA: pass, RLS: pass, Idempotency: pass,
	})

	seen := map[string]bool{}
	for _, r := range e.Routes() {
		if !strings.HasPrefix(r.Path, "/organizations/:organizationID/billing") {
			continue
		}
		key := r.Method + " " + r.Path
		seen[key] = true
		allowed, ok := billingRouteAccess[key]
		if !ok {
			t.Errorf("%s: route is not pinned", key)
			continue
		}
		path := billingRouteParam.ReplaceAllString(r.Path, "0f6b1d6e-1c1e-4a39-9a51-6f3f0e0b2a10")
		for _, caller := range slices.Concat(billingEveryone, []string{memberWithBillingView}) {
			req := httpserver.JSONTestRequest(r.Method, path, "{}")
			req.Header.Set("X-Test-Caller", caller)
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			denied := w.Code == http.StatusForbidden && strings.TrimSpace(w.Body.String()) == rbacDeniedBody
			role := caller
			if caller == memberWithBillingView {
				role = contracts.RoleMember
			}
			if want := !slices.Contains(allowed, role); denied != want {
				t.Errorf("%s as %s: denied = %v, want %v", key, caller, denied, want)
			}
		}
	}
	for key := range billingRouteAccess {
		if !seen[key] {
			t.Errorf("%s: pinned but not registered", key)
		}
	}
}
