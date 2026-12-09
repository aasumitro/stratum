package middleware_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	jwtgo "github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/httpserver/middleware"
)

// --- RequireMFAIfEnabled ---

type stubMFAUserReader struct {
	enabled bool
	err     error
}

func (s stubMFAUserReader) GetUserByAuthSub(_ context.Context, _ string) (*contracts.UserInfo, error) {
	return nil, nil
}
func (s stubMFAUserReader) GetUserByEmail(_ context.Context, _ string) (*contracts.UserInfo, error) {
	return nil, nil
}
func (s stubMFAUserReader) GetUsersByAuthSubs(_ context.Context, _ []string) (map[string]contracts.UserInfo, error) {
	return nil, nil
}
func (s stubMFAUserReader) IsMFAEnabled(_ context.Context, _ string) (bool, error) {
	return s.enabled, s.err
}

func makeMFAGateEngine(reader contracts.UserReader, aal string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		claims := middleware.Claims{Subject: "sub_test"}
		if aal != "" {
			claims.Raw = jwtgo.MapClaims{"aal": aal}
		}
		c.Set("auth.claims", claims)
		c.Next()
	})
	e.POST("/test", middleware.RequireMFAIfEnabled(reader), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	return e
}

func TestRequireMFAIfEnabled_NotEnabled_Passes(t *testing.T) {
	e := makeMFAGateEngine(stubMFAUserReader{enabled: false}, "aal1")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/test", nil))
	if w.Code != http.StatusOK {
		t.Errorf("MFA not enabled should pass regardless of aal, got %d", w.Code)
	}
}

func TestRequireMFAIfEnabled_Enabled_RejectsAAL1(t *testing.T) {
	e := makeMFAGateEngine(stubMFAUserReader{enabled: true}, "aal1")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/test", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("MFA enabled + aal1 should be rejected (403), got %d", w.Code)
	}
}

func TestRequireMFAIfEnabled_Enabled_PassesWithAAL2(t *testing.T) {
	e := makeMFAGateEngine(stubMFAUserReader{enabled: true}, "aal2")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/test", nil))
	if w.Code != http.StatusOK {
		t.Errorf("MFA enabled + aal2 should pass, got %d", w.Code)
	}
}

// TestRequireMFAIfEnabled_FailsClosed_OnLookupError regression-tests that a
// lookup error blocks the request rather than letting it through — this
// gate protects the highest-impact actions (delete account, transfer
// ownership, plan/addon changes), so a caller whose MFA status can't
// currently be verified must not be treated the same as a caller
// confirmed not to have MFA enabled.
func TestRequireMFAIfEnabled_FailsClosed_OnLookupError(t *testing.T) {
	e := makeMFAGateEngine(stubMFAUserReader{err: errors.New("db timeout")}, "aal1")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/test", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("lookup error should fail closed (503), got %d: %s", w.Code, w.Body)
	}
}

// --- RequireCapability ---

func makeCapabilityEngine(access *contracts.Access, capability contracts.Capability, resourceParam string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		if access != nil {
			middleware.SetAccess(c, *access)
		}
		c.Next()
	})
	e.GET("/test/:webhookID", middleware.RequireCapability(capability, resourceParam), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	return e
}

func TestRequireCapability(t *testing.T) {
	member := &contracts.Access{
		Role:         contracts.RoleMember,
		Capabilities: []contracts.Capability{contracts.CapAuditLogView},
		Resources:    map[string][]contracts.Capability{"wh-1": {contracts.CapWebhooksManage, contracts.CapWebhooksView}},
	}
	cases := []struct {
		name          string
		access        *contracts.Access
		capability    contracts.Capability
		resourceParam string
		path          string
		want          int
	}{
		{"held on the organization", member, contracts.CapAuditLogView, "", "/test/wh-2", http.StatusOK},
		{"not held", member, contracts.CapBillingManage, "", "/test/wh-1", http.StatusForbidden},
		{"held on the named resource", member, contracts.CapWebhooksManage, "webhookID", "/test/wh-1", http.StatusOK},
		{"held on another resource", member, contracts.CapWebhooksManage, "webhookID", "/test/wh-2", http.StatusForbidden},
		{"a resource grant is not organization-wide", member, contracts.CapWebhooksManage, "", "/test/wh-1", http.StatusForbidden},
		{"no access in context", nil, contracts.CapMembersView, "", "/test/wh-1", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			makeCapabilityEngine(tc.access, tc.capability, tc.resourceParam).
				ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if w.Code != tc.want {
				t.Fatalf("want %d, got %d", tc.want, w.Code)
			}
			if tc.want == http.StatusForbidden && strings.TrimSpace(w.Body.String()) != `{"error":"insufficient permissions"}` {
				t.Errorf("denial body = %s", w.Body)
			}
		})
	}
}

// --- NewOrganizationMiddleware ---

type stubWsReader struct {
	ws      *contracts.OrganizationInfo
	wsErr   error
	role    string
	roleErr error
}

func (s stubWsReader) GetOrganizationByID(_ context.Context, _ string) (*contracts.OrganizationInfo, error) {
	return s.ws, s.wsErr
}
func (s stubWsReader) GetMemberAccess(_ context.Context, _, _ string) (contracts.Access, error) {
	if s.roleErr != nil || s.role == "" {
		return contracts.Access{}, s.roleErr
	}
	return contracts.Access{Role: s.role, Capabilities: contracts.BuiltInCapabilities(s.role)}, nil
}
func (s stubWsReader) ListMemberAuthSubs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (s stubWsReader) GetFirstOrganizationIDForMember(_ context.Context, _ string) (string, error) {
	return "", nil
}
func (s stubWsReader) ListMembershipsForExport(_ context.Context, _ string) ([]contracts.OrgMembershipInfo, error) {
	return nil, nil
}
func (s stubWsReader) ListOwnedOrganizationIDs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (s stubWsReader) CountActiveOwnedOrganizations(_ context.Context, _ string) (int, error) {
	return 0, nil
}

func makeOrganizationEngine(reader contracts.OrganizationReader) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: "sub_test"})
		c.Next()
	})
	orgMW := middleware.NewOrganizationMiddleware(reader)
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	e.GET("/api/organizations/:organizationID/test", orgMW, ok)
	e.POST("/api/organizations/:organizationID/unsuspend", orgMW, ok)
	// route without :organizationID for missing-ID and header-fallback tests
	e.GET("/no-param", orgMW, ok)
	return e
}

func TestOrganizationMiddleware_MissingOrganizationID(t *testing.T) {
	e := makeOrganizationEngine(stubWsReader{})
	w := httptest.NewRecorder()
	// no :organizationID param, no header → 400
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/no-param", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("want 400, got %d", w.Code)
	}
}

func TestOrganizationMiddleware_OrganizationNotFound(t *testing.T) {
	e := makeOrganizationEngine(stubWsReader{wsErr: fmt.Errorf("organization.GetOrganizationByID: %w", pgx.ErrNoRows)})
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/organizations/ws-01/test", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("want 404, got %d", w.Code)
	}
}

// Uses "deleted", not "suspended" — a suspended organization's GET routes
// are deliberately exempt (its shell stays navigable so members can still
// see it, per isSuspensionExempt), so that status wouldn't isolate the
// active-check this test is named for. A valid role is given too, so a
// 403 can only come from the active check, not the member check below it.
func TestOrganizationMiddleware_OrganizationNotActive(t *testing.T) {
	ws := &contracts.OrganizationInfo{ID: "ws-01", Status: "deleted"}
	e := makeOrganizationEngine(stubWsReader{ws: ws, role: "member"})
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/organizations/ws-01/test", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("want 403, got %d", w.Code)
	}
}

// Confirms the active-only check does not block /unsuspend itself for a
// suspended organization — otherwise a suspended organization would be
// permanently unrecoverable via the API.
func TestOrganizationMiddleware_Suspended_UnsuspendStaysReachable(t *testing.T) {
	ws := &contracts.OrganizationInfo{ID: "ws-01", Status: "suspended"}
	e := makeOrganizationEngine(stubWsReader{ws: ws, role: "owner"})
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/organizations/ws-01/unsuspend", nil))
	if w.Code != http.StatusOK {
		t.Errorf("/unsuspend on a suspended organization: want 200, got %d", w.Code)
	}
}

// The membership check fails closed: a not-found error is a 403 even if a
// reader also hands back a role.
func TestOrganizationMiddleware_NotMember_RoleWithNotFoundIsForbidden(t *testing.T) {
	ws := &contracts.OrganizationInfo{ID: "ws-01", Status: "active"}
	e := makeOrganizationEngine(stubWsReader{ws: ws, role: "admin", roleErr: fmt.Errorf("x: %w", pgx.ErrNoRows)})
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/organizations/ws-01/test", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("want 403, got %d", w.Code)
	}
}

func TestOrganizationMiddleware_NotMember(t *testing.T) {
	ws := &contracts.OrganizationInfo{ID: "ws-01", Status: "active"}
	e := makeOrganizationEngine(stubWsReader{ws: ws, roleErr: fmt.Errorf("organization.getMemberAccess: %w", pgx.ErrNoRows)})
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/organizations/ws-01/test", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("want 403, got %d", w.Code)
	}
}

// A lookup that fails for any reason other than a missing row is a retryable
// 503, not a 404 or 403 that would tell the client the organization or its
// membership does not exist.
func TestOrganizationMiddleware_LookupFailureIsUnavailable(t *testing.T) {
	active := &contracts.OrganizationInfo{ID: "ws-01", Status: "active"}
	cases := map[string]struct {
		reader   stubWsReader
		wantCode string
	}{
		"organization lookup": {stubWsReader{wsErr: errors.New("connection refused")}, "ORGANIZATION_UNAVAILABLE"},
		"membership lookup":   {stubWsReader{ws: active, roleErr: errors.New("connection refused")}, "MEMBERSHIP_UNAVAILABLE"},
	}
	for name, tc := range cases {
		e := makeOrganizationEngine(tc.reader)
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/organizations/ws-01/test", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: want 503, got %d", name, w.Code)
		}
		if !strings.Contains(w.Body.String(), tc.wantCode) {
			t.Errorf("%s: body %q, want code %s", name, w.Body, tc.wantCode)
		}
	}
}

func TestOrganizationMiddleware_Happy_InjectsContext(t *testing.T) {
	ws := &contracts.OrganizationInfo{ID: "ws-01", Status: "active", Name: "Test WS"}
	e := makeOrganizationEngine(stubWsReader{ws: ws, role: "member"})
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/organizations/ws-01/test", nil))
	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d", w.Code)
	}
}

func TestOrganizationMiddleware_HeaderFallback(t *testing.T) {
	ws := &contracts.OrganizationInfo{ID: "ws-header", Status: "active"}
	e := makeOrganizationEngine(stubWsReader{ws: ws, role: "admin"})
	req := httptest.NewRequest(http.MethodGet, "/no-param", nil)
	req.Header.Set("X-Organization-ID", "ws-header")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d", w.Code)
	}
}

// --- NewOrganizationMiddlewareWithActivationGate ---

type stubActivationGate struct {
	unpaid bool
	err    error
	calls  int
}

func (s *stubActivationGate) HasUnpaidActivation(_ context.Context, _ string) (bool, error) {
	s.calls++
	return s.unpaid, s.err
}

func makeGatedOrganizationEngine(role string, gate contracts.ActivationGate) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: "sub_test"})
		c.Next()
	})
	scoped := e.Group("/api/organizations/:organizationID")
	scoped.Use(middleware.NewOrganizationMiddleware(stubWsReader{
		ws:   &contracts.OrganizationInfo{ID: "ws-01", Status: "active"},
		role: role,
	}), middleware.NewActivationGateMiddleware(gate))
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	scoped.GET("/members", ok)
	scoped.POST("/members", ok)
	scoped.PATCH("", ok)
	scoped.DELETE("", ok)
	scoped.DELETE("/members/:authSub", ok)
	scoped.POST("/unsuspend", ok)
	scoped.DELETE("/leave", ok)
	return e
}

// An unpaid activation means the period in use was never paid for. What it blocks is
// what a suspension blocks, so the owner can still read the organization, pay for it,
// or delete it.
func TestActivationGate_WhatAnUnpaidActivationBlocks(t *testing.T) {
	cases := []struct {
		name, method, path string
		want               int
	}{
		{"adding a member", http.MethodPost, "/api/organizations/ws-01/members", http.StatusForbidden},
		{"removing a member", http.MethodDelete, "/api/organizations/ws-01/members/sub_x", http.StatusForbidden},
		{"editing the organization", http.MethodPatch, "/api/organizations/ws-01", http.StatusForbidden},
		{"reading", http.MethodGet, "/api/organizations/ws-01/members", http.StatusOK},
		{"lifting a suspension", http.MethodPost, "/api/organizations/ws-01/unsuspend", http.StatusOK},
		{"leaving", http.MethodDelete, "/api/organizations/ws-01/leave", http.StatusOK},
		{"deleting the organization", http.MethodDelete, "/api/organizations/ws-01", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			e := makeGatedOrganizationEngine("owner", &stubActivationGate{unpaid: true})
			e.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if w.Code != tc.want {
				t.Fatalf("want %d, got %d: %s", tc.want, w.Code, w.Body)
			}
			if tc.want == http.StatusForbidden && !strings.Contains(w.Body.String(), "ACTIVATION_UNPAID") {
				t.Errorf("want code ACTIVATION_UNPAID, got %s", w.Body)
			}
		})
	}
}

func TestActivationGate_Paid_LetsWritesThrough(t *testing.T) {
	w := httptest.NewRecorder()
	gate := &stubActivationGate{}
	makeGatedOrganizationEngine("owner", gate).ServeHTTP(w,
		httptest.NewRequest(http.MethodPost, "/api/organizations/ws-01/members", nil))
	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d: %s", w.Code, w.Body)
	}
	if gate.calls != 1 {
		t.Errorf("want one read, got %d", gate.calls)
	}
}

// Money fails closed, and 503 rather than 403 because the caller has done nothing wrong.
func TestActivationGate_ReadFails_FailsClosed(t *testing.T) {
	w := httptest.NewRecorder()
	makeGatedOrganizationEngine("owner", &stubActivationGate{err: errors.New("db down")}).ServeHTTP(w,
		httptest.NewRequest(http.MethodPost, "/api/organizations/ws-01/members", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d: %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "BILLING_STATUS_UNAVAILABLE") {
		t.Errorf("want code BILLING_STATUS_UNAVAILABLE, got %s", w.Body)
	}
}

// A non-member must not learn an organization's billing state, and a request the gate
// could never refuse must not pay for a transaction.
func TestActivationGate_ReadsOnlyWhenItCouldRefuse(t *testing.T) {
	cases := []struct {
		name, role, method, path string
		want                     int
	}{
		{"non-member", "", http.MethodPost, "/api/organizations/ws-01/members", http.StatusForbidden},
		{"a read", "owner", http.MethodGet, "/api/organizations/ws-01/members", http.StatusOK},
		{"unsuspend", "owner", http.MethodPost, "/api/organizations/ws-01/unsuspend", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			gate := &stubActivationGate{unpaid: true}
			makeGatedOrganizationEngine(tc.role, gate).ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if w.Code != tc.want {
				t.Fatalf("want %d, got %d: %s", tc.want, w.Code, w.Body)
			}
			if gate.calls != 0 {
				t.Errorf("want no read, got %d", gate.calls)
			}
		})
	}
}

// --- require MFA ---

func makeRequireMFAEngine(aal string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: "sub_test", Raw: jwtgo.MapClaims{"aal": aal}})
		c.Next()
	})
	orgMW := middleware.NewOrganizationMiddleware(stubWsReader{
		ws:   &contracts.OrganizationInfo{ID: "ws-01", Status: "active", RequireMFA: true},
		role: "member",
	})
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	e.GET("/api/organizations/:organizationID/test", orgMW, ok)
	e.POST("/api/organizations/:organizationID/leave", orgMW, ok)
	return e
}

// An organization that requires MFA refuses an aal1 session on every route
// except leave, and admits an aal2 session.
func TestOrganizationMiddleware_RequireMFA(t *testing.T) {
	cases := []struct {
		aal, method, path string
		want              int
	}{
		{"aal1", http.MethodGet, "/api/organizations/ws-01/test", http.StatusForbidden},
		{"", http.MethodGet, "/api/organizations/ws-01/test", http.StatusForbidden},
		{"aal2", http.MethodGet, "/api/organizations/ws-01/test", http.StatusOK},
		{"aal1", http.MethodPost, "/api/organizations/ws-01/leave", http.StatusOK},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		makeRequireMFAEngine(tc.aal).ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("%s %s with aal %q: want %d, got %d", tc.method, tc.path, tc.aal, tc.want, w.Code)
		}
		if tc.want == http.StatusForbidden && !strings.Contains(w.Body.String(), "ORGANIZATION_MFA_REQUIRED") {
			t.Errorf("%s with aal %q: want code ORGANIZATION_MFA_REQUIRED, got %s", tc.path, tc.aal, w.Body)
		}
	}
}
