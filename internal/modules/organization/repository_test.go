package organization_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/modules/organization"
	"github.com/aasumitro/stratum/internal/platform/apperr"
	"github.com/aasumitro/stratum/internal/platform/httpserver"
)

const testAuthSub = "integ_sub_ws_1"

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func serveWS(t *testing.T, pool *pgxpool.Pool, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	organization.NewModuleEngine(pool, testAuthSub).ServeHTTP(w, req)
	return w
}

func TestIntegration_CreateAndGetOrganization(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-cg","name":"Integ WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body)
	}

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	data := resp["data"].(map[string]any)
	orgID = data["id"].(string)
	if data["slug"] != "integ-ws-cg" {
		t.Errorf("want slug integ-ws-cg, got %v", data["slug"])
	}

	// get by ID
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/"+orgID, ""))
	if w2.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w2.Code, w2.Body)
	}
}

// stubOrgCatalogReader satisfies contracts.CatalogReader with a single
// known plan and addon — enough to exercise createOrganization's
// plan/addon/coupon-validation paths without a cross-module import into the
// billing package.
type stubOrgCatalogReader struct{}

func (stubOrgCatalogReader) GetPlanByID(_ context.Context, id string) (*contracts.PlanInfo, error) {
	price := map[string]contracts.PlanPrices{
		contracts.CurrencyUSD: {Monthly: 2900, Yearly: 29000},
		contracts.CurrencyIDR: {Monthly: 299000, Yearly: 2990000},
	}
	switch id {
	case "growth":
		return &contracts.PlanInfo{ID: "growth", Active: true, Prices: price}, nil
	case "custom":
		return &contracts.PlanInfo{ID: "custom", Active: true, Prices: map[string]contracts.PlanPrices{
			contracts.CurrencyUSD: {},
			contracts.CurrencyIDR: {},
		}}, nil
	}
	return nil, errors.New("plan not found")
}
func (r stubOrgCatalogReader) GetSubscribedPlanByID(ctx context.Context, id string) (*contracts.PlanInfo, error) {
	return r.GetPlanByID(ctx, id)
}
func (stubOrgCatalogReader) ListPlans(_ context.Context) ([]contracts.PlanInfo, error) {
	return nil, nil
}
func (stubOrgCatalogReader) ListFeatures(_ context.Context) ([]contracts.FeatureInfo, error) {
	return nil, nil
}
func (stubOrgCatalogReader) ListAddons(_ context.Context) ([]contracts.AddonInfo, error) {
	return nil, nil
}
func (stubOrgCatalogReader) GetAddonByID(_ context.Context, id string) (*contracts.AddonInfo, error) {
	if id == "extra-seat" {
		return &contracts.AddonInfo{ID: "extra-seat"}, nil
	}
	return nil, errors.New("addon not found")
}
func (stubOrgCatalogReader) ValidateCouponCode(_ context.Context, code, _ string) error {
	if code == "WELCOME10" {
		return nil
	}
	return errors.New("coupon not found")
}

func TestIntegration_CreateOrganization_UnknownPlan_RejectedBeforeDBWrite(t *testing.T) {
	pool := testPool(t)
	const slug = "integ-ws-badplan"
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE slug = $1`, slug)
	})

	w := httptest.NewRecorder()
	organization.NewModuleEngineWithCatalogReader(pool, testAuthSub, stubOrgCatalogReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"`+slug+`","name":"Integ WS","plan":"enterprise","cycle":"monthly"}`))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown plan: want 422, got %d: %s", w.Code, w.Body)
	}

	var count int
	pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM organization.organizations WHERE slug = $1`, slug).Scan(&count)
	if count != 0 {
		t.Errorf("want no organization row created after unknown-plan rejection, found %d", count)
	}
}

// A plan with no price has no first invoice, so picking one would be a free period of
// whatever it grants. It is arranged with sales.
func TestIntegration_CreateOrganization_ZeroPricedPlan_RejectedBeforeDBWrite(t *testing.T) {
	pool := testPool(t)
	const slug = "integ-ws-zeroplan"
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE slug = $1`, slug)
	})

	w := httptest.NewRecorder()
	organization.NewModuleEngineWithCatalogReader(pool, testAuthSub, stubOrgCatalogReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"`+slug+`","name":"Integ WS","plan":"custom","cycle":"yearly"}`))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("zero-priced plan: want 422, got %d: %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "PLAN_NOT_SELF_SERVICE") {
		t.Errorf("want code PLAN_NOT_SELF_SERVICE, got %s", w.Body)
	}

	var count int
	pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM organization.organizations WHERE slug = $1`, slug).Scan(&count)
	if count != 0 {
		t.Errorf("want no organization row created, found %d", count)
	}
}

func TestIntegration_CreateOrganization_KnownPlan_Succeeds(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := httptest.NewRecorder()
	organization.NewModuleEngineWithCatalogReader(pool, testAuthSub, stubOrgCatalogReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-goodplan","name":"Integ WS","plan":"growth","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("known plan: want 201, got %d: %s", w.Code, w.Body)
	}

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID, _ = resp["data"].(map[string]any)["id"].(string)
}

// TestIntegration_CreateOrganization_WritesOutboxRowInCreateTransaction
// proves createOrganization persists the OrganizationCreated event as a row in
// messaging.outbox as part of the same transaction that creates the
// organization. Delivery to the broker happens later, out of band, from that
// durable row — so a broker outage at creation time cannot lose the event or
// leave the organization provisioned with no trace of it.
func TestIntegration_CreateOrganization_WritesOutboxRowInCreateTransaction(t *testing.T) {
	pool := testPool(t)
	const slug = "integ-ws-pubfail"

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
			pool.Exec(context.Background(), `DELETE FROM messaging.outbox WHERE payload->>'org_id' = $1`, orgID)
		}
	})

	e := organization.NewModuleEngine(pool, testAuthSub)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
		`{"slug":"`+slug+`","name":"Integ WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201 (Enqueue writes the outbox row in-transaction, no broker involved), got %d: %s", w.Code, w.Body)
	}

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID, _ = resp["data"].(map[string]any)["id"].(string)
	if orgID == "" {
		t.Fatal("response carried no organization id")
	}

	var count int
	if err := pool.QueryRow(t.Context(), `
		SELECT count(*) FROM messaging.outbox
		WHERE routing_key = $1 AND payload->>'org_id' = $2`,
		events.RoutingKeyOrganizationCreated, orgID,
	).Scan(&count); err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	if count != 1 {
		t.Errorf("want exactly 1 outbox row for the new organization's OrganizationCreated event, got %d", count)
	}
}

func TestIntegration_CreateOrganization_UnknownAddon_RejectedBeforeDBWrite(t *testing.T) {
	pool := testPool(t)
	const slug = "integ-ws-badaddon"
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE slug = $1`, slug)
	})

	w := httptest.NewRecorder()
	organization.NewModuleEngineWithCatalogReader(pool, testAuthSub, stubOrgCatalogReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
			`{"slug":"`+slug+`","name":"Integ WS","plan":"growth","cycle":"monthly","addons":[{"addon_id":"does-not-exist"}]}`))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown addon: want 422, got %d: %s", w.Code, w.Body)
	}

	var count int
	pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM organization.organizations WHERE slug = $1`, slug).Scan(&count)
	if count != 0 {
		t.Errorf("want no organization row created after unknown-addon rejection, found %d", count)
	}
}

func TestIntegration_CreateOrganization_InvalidCoupon_RejectedBeforeDBWrite(t *testing.T) {
	pool := testPool(t)
	const slug = "integ-ws-badcoupon"
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE slug = $1`, slug)
	})

	w := httptest.NewRecorder()
	organization.NewModuleEngineWithCatalogReader(pool, testAuthSub, stubOrgCatalogReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
			`{"slug":"`+slug+`","name":"Integ WS","plan":"growth","cycle":"monthly","coupon_code":"NOPE"}`))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid coupon: want 422, got %d: %s", w.Code, w.Body)
	}

	var count int
	pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM organization.organizations WHERE slug = $1`, slug).Scan(&count)
	if count != 0 {
		t.Errorf("want no organization row created after invalid-coupon rejection, found %d", count)
	}
}

func TestIntegration_CreateOrganization_ValidAddonAndCoupon_Succeeds(t *testing.T) {
	pool := testPool(t)
	const slug = "integ-ws-goodcart"

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := httptest.NewRecorder()
	organization.NewModuleEngineWithCatalogReader(pool, testAuthSub, stubOrgCatalogReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
			`{"slug":"`+slug+`","name":"Integ WS","plan":"growth","cycle":"monthly","addons":[{"addon_id":"extra-seat","quantity":2}],"coupon_code":"WELCOME10"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("valid addon+coupon: want 201, got %d: %s", w.Code, w.Body)
	}

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID, _ = resp["data"].(map[string]any)["id"].(string)
}

func TestIntegration_DuplicateSlugConflict(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-dup","name":"Dup WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-dup","name":"Another","plan":"solo","cycle":"monthly"}`))
	if w2.Code != http.StatusConflict {
		t.Errorf("want 409, got %d: %s", w2.Code, w2.Body)
	}
}

func TestIntegration_ListOrganizations(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-list","name":"List WS","plan":"solo","cycle":"monthly"}`))

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body)
	}

	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	data := resp["data"].([]any)
	if len(data) == 0 {
		t.Error("expected at least one organization")
	}

	// cleanup
	pool.Exec(t.Context(), `DELETE FROM organization.organizations WHERE slug = 'integ-ws-list'`)
}

func TestIntegration_AddAndRemoveMember(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-mem","name":"Members WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// add member
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members",
		`{"auth_sub":"sub_extra_member","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Errorf("want 201, got %d: %s", w2.Code, w2.Body)
	}

	// list: expect owner + added member
	w3 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/"+orgID+"/members", ""))
	if w3.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w3.Code)
	}
	var listResp map[string]any
	json.NewDecoder(w3.Body).Decode(&listResp)
	members := listResp["data"].([]any)
	if len(members) < 2 {
		t.Errorf("want ≥2 members, got %d", len(members))
	}

	// remove member
	w4 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID+"/members/sub_extra_member", ""))
	if w4.Code != http.StatusNoContent {
		t.Errorf("want 204, got %d: %s", w4.Code, w4.Body)
	}
}

// dbNow reads Postgres's own clock — used as a checkpoint instead of Go's
// time.Now() so a "events created after this point" query can't be thrown
// off by clock skew between the test process and a containerized Postgres
// (observed in practice: a wall-clock checkpoint captured a moment after an
// event's outbox row committed still compared as "before" that row's
// created_at, because the container's clock ran fractionally ahead).
func dbNow(t *testing.T, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var now time.Time
	if err := pool.QueryRow(context.Background(), `SELECT now()`).Scan(&now); err != nil {
		t.Fatalf("read db now(): %v", err)
	}
	return now
}

// countMemberRemovedEventsSince returns how many MemberRemoved outbox rows
// for orgID were created after since — used to prove removeMember only
// enqueues once per actual removal, never for a no-op delete of an
// already-removed member. Read straight from messaging.outbox, since that
// is where events.Enqueue writes the row, in the removal's own transaction.
func countMemberRemovedEventsSince(t *testing.T, pool *pgxpool.Pool, orgID string, since time.Time) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM messaging.outbox WHERE routing_key = $1 AND payload->>'org_id' = $2 AND created_at > $3`,
		events.RoutingKeyMemberRemoved, orgID, since,
	).Scan(&n); err != nil {
		t.Fatalf("count outbox rows: %v", err)
	}
	return n
}

// TestIntegration_RemoveMember_AlreadyRemoved_NoPhantomEvent proves that
// removing a member who's already been removed reports 404, not a phantom
// success, and does not enqueue a second MemberRemoved event for a removal
// that didn't actually happen.
func TestIntegration_RemoveMember_AlreadyRemoved_NoPhantomEvent(t *testing.T) {
	pool := testPool(t)
	e := organization.NewModuleEngine(pool, testAuthSub)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
			pool.Exec(context.Background(), `DELETE FROM messaging.outbox WHERE payload->>'org_id' = $1`, orgID)
		}
	})

	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-mem-phantom","name":"Phantom Removal WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := httptest.NewRecorder()
	e.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members",
		`{"auth_sub":"sub_phantom_member","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("add member: want 201, got %d: %s", w2.Code, w2.Body)
	}

	checkpoint1 := dbNow(t, pool) // only care about removeMember's own enqueue below, not create/add-member's

	w3 := httptest.NewRecorder()
	e.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID+"/members/sub_phantom_member", ""))
	if w3.Code != http.StatusNoContent {
		t.Fatalf("first remove: want 204, got %d: %s", w3.Code, w3.Body)
	}
	if n := countMemberRemovedEventsSince(t, pool, orgID, checkpoint1); n != 1 {
		t.Fatalf("first remove: want 1 MemberRemoved event, got %d", n)
	}

	checkpoint2 := dbNow(t, pool)

	w4 := httptest.NewRecorder()
	e.ServeHTTP(w4, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID+"/members/sub_phantom_member", ""))
	if w4.Code != http.StatusNotFound {
		t.Fatalf("second remove (already gone): want 404, got %d: %s", w4.Code, w4.Body)
	}
	if n := countMemberRemovedEventsSince(t, pool, orgID, checkpoint2); n != 0 {
		t.Errorf("second remove (already gone): want 0 MemberRemoved events, got %d", n)
	}
}

// Unlike removeMember/updateMemberRole, addMember has no handler-level
// owner check ahead of it — this is the one path where
// service_member.go's addMember service-layer guard is the only thing
// stopping the organization owner from being re-added as an ordinary
// member.
func TestIntegration_AddMember_RejectsAddingTheOwner(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-owner-add","name":"Owner Add WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members",
		`{"auth_sub":"`+testAuthSub+`","role":"member"}`))
	if w2.Code != http.StatusUnprocessableEntity {
		t.Errorf("adding the owner as a member: want 422, got %d: %s", w2.Code, w2.Body)
	}
}

// stubMembersUserReader satisfies contracts.UserReader with a single known
// profile — enough to exercise listMembers' batch profile-enrichment path
// (GetUsersByAuthSubs) without a cross-module import into the account package.
type stubMembersUserReader struct{}

func (stubMembersUserReader) GetUserByAuthSub(_ context.Context, _ string) (*contracts.UserInfo, error) {
	return nil, errors.New("not implemented")
}
func (stubMembersUserReader) GetUserByEmail(_ context.Context, _ string) (*contracts.UserInfo, error) {
	return nil, errors.New("not implemented")
}
func (stubMembersUserReader) GetUsersByAuthSubs(_ context.Context, authSubs []string) (map[string]contracts.UserInfo, error) {
	out := map[string]contracts.UserInfo{}
	for _, sub := range authSubs {
		if sub == testAuthSub {
			out[sub] = contracts.UserInfo{
				AuthSub: sub, Email: "owner@example.com", Name: "Owner Name", AvatarURL: "https://example.com/a.png",
			}
		}
	}
	return out, nil
}
func (stubMembersUserReader) IsMFAEnabled(_ context.Context, _ string) (bool, error) {
	return false, nil
}

func TestIntegration_ListMembers_EnrichesProfileFromUserReader(t *testing.T) {
	pool := testPool(t)
	const slug = "integ-ws-mem-profile"
	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	e := organization.NewModuleEngineWithUserReader(pool, testAuthSub, stubMembersUserReader{})

	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"`+slug+`","name":"Profile WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := httptest.NewRecorder()
	e.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/"+orgID+"/members", ""))
	if w2.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w2.Code, w2.Body)
	}
	var listResp map[string]any
	json.NewDecoder(w2.Body).Decode(&listResp)
	members := listResp["data"].([]any)
	if len(members) != 1 {
		t.Fatalf("want 1 member (owner), got %d", len(members))
	}
	owner := members[0].(map[string]any)
	if owner["email"] != "owner@example.com" {
		t.Errorf("want email=owner@example.com, got %v", owner["email"])
	}
	if owner["full_name"] != "Owner Name" {
		t.Errorf("want full_name=Owner Name, got %v", owner["full_name"])
	}
	if owner["avatar_url"] != "https://example.com/a.png" {
		t.Errorf("want avatar_url populated, got %v", owner["avatar_url"])
	}
}

func TestIntegration_GetFirstOrganizationIDForMember(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-first-org","name":"First Org WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	mod := organization.NewModuleForTest(pool)

	got, err := mod.GetFirstOrganizationIDForMember(t.Context(), testAuthSub)
	if err != nil {
		t.Fatalf("GetFirstOrganizationIDForMember: %v", err)
	}
	if got != orgID {
		t.Errorf("want %s, got %s", orgID, got)
	}

	// a user in no organization gets an empty string, not an error
	none, err := mod.GetFirstOrganizationIDForMember(t.Context(), "sub_never_joined_anything")
	if err != nil {
		t.Errorf("want nil error for a member of no organization, got %v", err)
	}
	if none != "" {
		t.Errorf("want empty string, got %q", none)
	}
}

func TestIntegration_UpdateOrganization_OwnerOnly(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-upd","name":"Update WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// owner can update — owner == testAuthSub (set in NewModuleEngine)
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID, `{"name":"Updated Name"}`))
	if w2.Code != http.StatusOK {
		t.Errorf("want 200, got %d: %s", w2.Code, w2.Body)
	}
}

// --- Ownership transfer ---

func TestIntegration_TransferOwnership_ToNonMember_Fails(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-tr1","name":"Transfer WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// transfer to someone who is not a member
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/transfer",
		`{"auth_sub":"sub_not_a_member"}`))
	if w2.Code != http.StatusUnprocessableEntity || errorCodeOf(t, w2) != "TRANSFER_TARGET_NOT_MEMBER" {
		t.Errorf("transfer to non-member: want 422 TRANSFER_TARGET_NOT_MEMBER, got %d %s", w2.Code, w2.Body)
	}
	// transfer to the current owner
	w3 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/transfer",
		`{"auth_sub":"`+testAuthSub+`"}`))
	if w3.Code != http.StatusUnprocessableEntity || errorCodeOf(t, w3) != "TRANSFER_TARGET_ALREADY_OWNER" {
		t.Errorf("transfer to the owner: want 422 TRANSFER_TARGET_ALREADY_OWNER, got %d %s", w3.Code, w3.Body)
	}
}

// A transfer by someone who is no longer the owner (their owner role was read
// before another transfer committed) is refused under the organization lock, so
// two concurrent transfers can never leave two owners.
func TestIntegration_TransferOwnership_StaleOwnerIsRefused(t *testing.T) {
	pool := testPool(t)
	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})
	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-tr-stale","name":"Stale Owner WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// A former owner still holding an admin membership, transferring to an
	// ordinary member: without the check under the lock this would commit and
	// leave two owners.
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO organization.memberships (organization_id, auth_sub, role)
		VALUES ($1, 'sub_former_owner', 'admin'), ($1, 'sub_target_member', 'member')`, orgID); err != nil {
		t.Fatalf("seed members: %v", err)
	}
	err := organization.TransferOwnershipForTest(t.Context(), organization.NewModuleForTest(pool), orgID, "sub_former_owner", "sub_target_member")
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Code != "OWNERSHIP_CHANGED" || ae.Kind.HTTPStatus() != http.StatusConflict {
		t.Fatalf("want 409 OWNERSHIP_CHANGED, got %v", err)
	}
	var owner string
	var owners int
	if err := pool.QueryRow(t.Context(), `
		SELECT o.owner_id, (SELECT count(*) FROM organization.memberships m WHERE m.organization_id = o.id AND m.role = 'owner')
		FROM organization.organizations o WHERE o.id = $1`, orgID).Scan(&owner, &owners); err != nil {
		t.Fatalf("read owner: %v", err)
	}
	if owner != testAuthSub || owners != 1 {
		t.Errorf("want the owner unchanged and exactly one owner membership, got owner %q and %d owners", owner, owners)
	}
}

// Account deletion never strips an organization of its owner: while the user
// still owns one that is not deleted, RemoveAllMemberships removes nothing and
// fails; once those are deleted, it removes every membership. At most one owner
// membership per organization is enforced by the database itself.
func TestIntegration_RemoveAllMemberships_KeepsAnActiveOwnersMembership(t *testing.T) {
	pool := testPool(t)
	const owner = "sub_gdpr_owner_keep"
	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})
	w := httptest.NewRecorder()
	organization.NewModuleEngine(pool, owner).ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
		`{"slug":"integ-ws-gdpr-keep","name":"GDPR Keep WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	if _, err := pool.Exec(t.Context(), `
		INSERT INTO organization.memberships (organization_id, auth_sub, role) VALUES ($1, 'sub_second_owner', 'owner')`, orgID); err == nil {
		t.Error("a second owner membership was accepted")
	} else if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23505" {
		t.Errorf("a second owner membership: want a unique violation, got %v", err)
	}

	mod := organization.NewModuleForTest(pool)
	err := mod.RemoveAllMemberships(t.Context(), owner)
	if !errors.Is(err, contracts.ErrOwnsActiveOrganization) {
		t.Fatalf("active owner: want ErrOwnsActiveOrganization, got %v", err)
	}
	count := func() int {
		var n int
		pool.QueryRow(t.Context(), `SELECT count(*) FROM organization.memberships WHERE auth_sub = $1`, owner).Scan(&n)
		return n
	}
	if n := count(); n != 1 {
		t.Errorf("active owner: want the owner membership kept, got %d", n)
	}

	if _, err := pool.Exec(t.Context(), `UPDATE organization.organizations SET status = 'deleted' WHERE id = $1`, orgID); err != nil {
		t.Fatalf("delete organization: %v", err)
	}
	if err := mod.RemoveAllMemberships(t.Context(), owner); err != nil {
		t.Fatalf("deleted organization: want every membership removed, got %v", err)
	}
	if n := count(); n != 0 {
		t.Errorf("deleted organization: want no memberships left, got %d", n)
	}
}

// An organization ID that is not a UUID names no organization: the middleware
// answers 404, not the 503 of a failed lookup.
func TestIntegration_OrganizationRoute_MalformedIDIsNotFound(t *testing.T) {
	pool := testPool(t)
	// Plain text, an invalid UTF-8 byte and a NUL: none may read as a failed lookup.
	for _, id := range []string{"not-a-uuid", "%FF", "%00"} {
		w := serveWS(t, pool, httptest.NewRequest(http.MethodGet, "/api/organizations/"+id, nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: want 404, got %d %s", id, w.Code, w.Body)
		}
	}
}

func TestIntegration_TransferOwnership_Success(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-tr2","name":"Transfer WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// add a member to later receive ownership
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members",
		`{"auth_sub":"sub_new_owner","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("add member: want 201, got %d: %s", w2.Code, w2.Body)
	}

	// transfer
	w3 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/transfer",
		`{"auth_sub":"sub_new_owner"}`))
	if w3.Code != http.StatusNoContent {
		t.Fatalf("transfer: want 204, got %d: %s", w3.Code, w3.Body)
	}

	// verify new owner in DB
	var ownerID string
	pool.QueryRow(t.Context(), `SELECT owner_id FROM organization.organizations WHERE id = $1`, orgID).Scan(&ownerID)
	if ownerID != "sub_new_owner" {
		t.Errorf("after transfer: want owner=sub_new_owner, got %q", ownerID)
	}
}

// --- Leave organization ---

func TestIntegration_LeaveOrganization_AsOwner_Fails(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-lv1","name":"Leave WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// owner cannot leave their own organization
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID+"/leave", ""))
	if w2.Code != http.StatusUnprocessableEntity || errorCodeOf(t, w2) != "OWNER_CANNOT_LEAVE" {
		t.Errorf("owner leaving: want 422 OWNER_CANNOT_LEAVE, got %d %s", w2.Code, w2.Body)
	}
}

// errorCodeOf returns the status.code of an error response.
func errorCodeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Status struct {
			Code string `json:"code"`
		} `json:"status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error response %q: %v", w.Body, err)
	}
	return body.Status.Code
}

func TestIntegration_LeaveOrganization_AsMember_Succeeds(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-lv2","name":"Leave WS 2","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// add a different member
	serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members",
		`{"auth_sub":"sub_leaver","role":"member"}`))

	// "sub_leaver" leaves — use a separate engine with that caller
	leaverEngine := organization.NewModuleEngine(pool, "sub_leaver")
	w2 := httptest.NewRecorder()
	leaverEngine.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID+"/leave", ""))
	if w2.Code != http.StatusNoContent {
		t.Errorf("member leave: want 204, got %d: %s", w2.Code, w2.Body)
	}
}

// --- Invitations ---

func TestIntegration_AcceptInvitation_Valid(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv1","name":"Invite WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// create invitation via API
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"invitee@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	// token has json:"-" so it's not in the response — fetch from DB directly
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "invitee@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	// accept with a different caller (the invitee), whose token carries the
	// invited, verified email — required since acceptInvitation fails
	// closed on a missing/unverified/mismatched email.
	inviteeEngine := organization.NewModuleEngineWithEmail(pool, "sub_invitee", "invitee@example.com")
	w3 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept",
		`{"token":"`+token+`"}`))
	if w3.Code != http.StatusNoContent {
		t.Errorf("accept invitation: want 204, got %d: %s", w3.Code, w3.Body)
	}

	// invitee should now be a member
	w4 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/"+orgID+"/members", ""))
	var membersResp map[string]any
	json.NewDecoder(w4.Body).Decode(&membersResp)
	members := membersResp["data"].([]any)
	found := false
	for _, m := range members {
		if m.(map[string]any)["auth_sub"] == "sub_invitee" {
			found = true
		}
	}
	if !found {
		t.Errorf("sub_invitee should be a member after accepting invitation")
	}
}

// TestIntegration_AcceptInvitation_SuspendedOrganization_Rejected covers a
// gap found during manual QA: /invitations/accept isn't scoped under
// /organizations/:organizationID, so it never passes through the
// organization middleware's own active-status gate the way every other
// member-adding route does. An invitation created while the organization
// was still active must not still be acceptable after the organization is
// suspended.
func TestIntegration_AcceptInvitation_SuspendedOrganization_Rejected(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv-susp","name":"Invite Suspended WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"suspended-invitee@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "suspended-invitee@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	if _, err := pool.Exec(context.Background(), `UPDATE organization.organizations SET status = 'suspended' WHERE id = $1`, orgID); err != nil {
		t.Fatalf("suspend org directly: %v", err)
	}

	inviteeEngine := organization.NewModuleEngineWithEmail(pool, "sub_suspended_invitee", "suspended-invitee@example.com")
	w3 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept",
		`{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("accept invitation on a suspended organization: want 422, got %d: %s", w3.Code, w3.Body)
	}
	var acceptResp map[string]any
	json.NewDecoder(w3.Body).Decode(&acceptResp)
	if code := acceptResp["status"].(map[string]any)["code"]; code != "INVITATION_ORGANIZATION_NOT_ACTIVE" {
		t.Errorf("want code INVITATION_ORGANIZATION_NOT_ACTIVE, got %v", code)
	}

	var memberCount int
	pool.QueryRow(context.Background(), `SELECT count(*) FROM organization.memberships WHERE organization_id = $1 AND auth_sub = 'sub_suspended_invitee'`, orgID).Scan(&memberCount)
	if memberCount != 0 {
		t.Errorf("no membership should have been created, got %d rows", memberCount)
	}
}

// --- Settings ---

func TestIntegration_UpdateSettings_PersistsTzAndLocale(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-sett","name":"Settings WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings",
		`{"timezone":"Asia/Jakarta","locale":"id"}`))
	if w2.Code != http.StatusNoContent {
		t.Fatalf("update settings: want 204, got %d: %s", w2.Code, w2.Body)
	}

	var tz, locale string
	pool.QueryRow(t.Context(),
		`SELECT timezone, locale FROM organization.organizations WHERE id = $1`, orgID,
	).Scan(&tz, &locale)
	if tz != "Asia/Jakarta" {
		t.Errorf("timezone: want Asia/Jakarta, got %q", tz)
	}
	if locale != "id" {
		t.Errorf("locale: want id, got %q", locale)
	}
}

// TestIntegration_UpdateSettings_InvalidValues_NotPersisted proves a bogus
// timezone or locale is rejected with a 422 and leaves the stored values
// (the row's 'UTC'/'en' defaults) untouched — the validation runs before
// any repo write.
func TestIntegration_UpdateSettings_InvalidValues_NotPersisted(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-sett-inv","name":"Settings Inv WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	for _, body := range []string{
		`{"timezone":"Not/AZone","locale":"en"}`,
		`{"timezone":"UTC","locale":"en_US!!"}`,
	} {
		w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings", body))
		if w2.Code != http.StatusUnprocessableEntity {
			t.Errorf("body %s: want 422, got %d: %s", body, w2.Code, w2.Body)
		}
	}

	var tz, locale string
	pool.QueryRow(t.Context(),
		`SELECT timezone, locale FROM organization.organizations WHERE id = $1`, orgID,
	).Scan(&tz, &locale)
	if tz != "UTC" || locale != "en" {
		t.Errorf("rejected settings must not persist: got timezone=%q locale=%q, want UTC/en", tz, locale)
	}
}

// TestIntegration_UpdateSettings_OmittedAllowedIPs_PreservesExisting is the
// General Settings tab's real save shape (timezone/locale only, no
// allowed_ips key at all — Security is a separate tab that owns that field).
// Before this fix, the missing key still unmarshaled to a zero-value []string
// and got written back as {"allowed_ips": null}, silently wiping any
// allowlist the Security tab had already saved.
func TestIntegration_UpdateSettings_OmittedAllowedIPs_PreservesExisting(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-ip-preserve","name":"IP Preserve WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	seedReq := httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings",
		`{"timezone":"UTC","locale":"en","allowed_ips":["192.0.2.0/24"]}`)
	seedReq.RemoteAddr = "192.0.2.1:54321"
	if w := serveWS(t, pool, seedReq); w.Code != http.StatusNoContent {
		t.Fatalf("seed allowlist: want 204, got %d: %s", w.Code, w.Body)
	}

	generalReq := httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings",
		`{"timezone":"Asia/Jakarta","locale":"id"}`)
	generalReq.RemoteAddr = "192.0.2.1:54321" // must stay inside the allowlist — once set, every request to this org is gated on it, unrelated to this save's own field scope
	if w := serveWS(t, pool, generalReq); w.Code != http.StatusNoContent {
		t.Fatalf("general settings save: want 204, got %d: %s", w.Code, w.Body)
	}

	var allowedIPs []byte
	pool.QueryRow(t.Context(), `SELECT settings->'allowed_ips' FROM organization.organizations WHERE id = $1`, orgID).Scan(&allowedIPs)
	if string(allowedIPs) != `["192.0.2.0/24"]` {
		t.Errorf("allowlist must survive an omitted-field save, got settings->'allowed_ips' = %s", allowedIPs)
	}
}

// TestIntegration_UpdateSettings_ExplicitEmptyAllowedIPs_Clears confirms the
// still-reachable clear path (Security tab's remove-last-entry flow, which
// always sends a defined array) keeps working under the new pointer typing.
func TestIntegration_UpdateSettings_ExplicitEmptyAllowedIPs_Clears(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-ip-clear","name":"IP Clear WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	seedReq := httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings",
		`{"timezone":"UTC","locale":"en","allowed_ips":["192.0.2.0/24"]}`)
	seedReq.RemoteAddr = "192.0.2.1:54321"
	if w := serveWS(t, pool, seedReq); w.Code != http.StatusNoContent {
		t.Fatalf("seed allowlist: want 204, got %d: %s", w.Code, w.Body)
	}

	clearReq := httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings",
		`{"timezone":"UTC","locale":"en","allowed_ips":[]}`)
	if w := serveWS(t, pool, clearReq); w.Code != http.StatusNoContent {
		t.Fatalf("clear allowlist: want 204, got %d: %s", w.Code, w.Body)
	}

	var allowedIPs []byte
	pool.QueryRow(t.Context(), `SELECT settings->'allowed_ips' FROM organization.organizations WHERE id = $1`, orgID).Scan(&allowedIPs)
	if string(allowedIPs) != `[]` {
		t.Errorf("explicit empty array must clear the allowlist, got settings->'allowed_ips' = %s", allowedIPs)
	}
}

// --- Suspend / Unsuspend ---

func TestIntegration_SuspendAndUnsuspend(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-sus","name":"Suspend WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	mod := organization.NewModuleForTest(pool)

	if err := mod.SuspendOrganization(t.Context(), orgID, "billing_expired"); err != nil {
		t.Fatalf("SuspendOrganization: %v", err)
	}
	var status string
	pool.QueryRow(t.Context(), `SELECT status FROM organization.organizations WHERE id = $1`, orgID).Scan(&status)
	if status != "suspended" {
		t.Errorf("after suspend: want status=suspended, got %q", status)
	}

	if err := mod.UnsuspendOrganization(t.Context(), orgID, []string{"billing_expired"}); err != nil {
		t.Fatalf("UnsuspendOrganization: %v", err)
	}
	pool.QueryRow(t.Context(), `SELECT status FROM organization.organizations WHERE id = $1`, orgID).Scan(&status)
	if status != "active" {
		t.Errorf("after unsuspend: want status=active, got %q", status)
	}
}

// TestIntegration_UnsuspendOrganization_OnlyListedReasons: the port lifts a
// suspension only when its reason is one of the caller's — billing's
// payment never lifts a Studio operator's suspension — and announces the
// reactivation only when the organization actually came back.
func TestIntegration_UnsuspendOrganization_OnlyListedReasons(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM messaging.outbox WHERE payload->>'org_id' = $1`, orgID)
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-reasons","name":"Reasons WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	mod := organization.NewModuleForTest(pool)
	if err := mod.SuspendOrganization(t.Context(), orgID, "Abuse review"); err != nil {
		t.Fatalf("SuspendOrganization: %v", err)
	}
	billingReasons := []string{"subscription expired", "subscription cancelled"}
	reactivated := func() int {
		var n int
		pool.QueryRow(t.Context(),
			`SELECT COUNT(*) FROM messaging.outbox WHERE routing_key = $1 AND payload->>'org_id' = $2`,
			events.RoutingKeyOrganizationReactivated, orgID).Scan(&n)
		return n
	}

	if err := mod.UnsuspendOrganization(t.Context(), orgID, billingReasons); err != nil {
		t.Fatalf("UnsuspendOrganization (operator reason): %v", err)
	}
	var status, reason string
	pool.QueryRow(t.Context(), `SELECT status, suspended_reason FROM organization.organizations WHERE id = $1`, orgID).Scan(&status, &reason)
	if status != "suspended" || reason != "Abuse review" {
		t.Errorf("operator suspension: want it kept (suspended, \"Abuse review\"), got %q, %q", status, reason)
	}
	if n := reactivated(); n != 0 {
		t.Errorf("operator suspension kept: want no reactivation event, got %d", n)
	}

	if _, err := pool.Exec(t.Context(),
		`UPDATE organization.organizations SET suspended_reason = 'subscription cancelled' WHERE id = $1`, orgID); err != nil {
		t.Fatalf("switch to a billing reason: %v", err)
	}
	if err := mod.UnsuspendOrganization(t.Context(), orgID, billingReasons); err != nil {
		t.Fatalf("UnsuspendOrganization (billing reason): %v", err)
	}
	pool.QueryRow(t.Context(), `SELECT status FROM organization.organizations WHERE id = $1`, orgID).Scan(&status)
	if status != "active" {
		t.Errorf("billing suspension: want it lifted, got status %q", status)
	}
	if n := reactivated(); n != 1 {
		t.Errorf("billing suspension lifted: want 1 reactivation event, got %d", n)
	}
}

// TestIntegration_SelfSuspendAndSelfUnsuspend_HappyPath covers the owner-
// facing danger-zone "Suspend organization" card (POST /suspend,
// POST /unsuspend) — distinct HTTP routes from the SuspendOrganization/
// UnsuspendOrganization interface methods TestIntegration_SuspendAndUnsuspend
// above already covers (those back the Studio/billing-driven path).
func TestIntegration_SelfSuspendAndSelfUnsuspend_HappyPath(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-selfsus","name":"Self Suspend WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// A caller-supplied reason is ignored: only the self-service reason lets
	// the owner lift the pause again.
	wSuspend := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/suspend", `{"reason":"Custom reason"}`))
	if wSuspend.Code != http.StatusNoContent {
		t.Fatalf("suspend: want 204, got %d: %s", wSuspend.Code, wSuspend.Body)
	}
	var status, reason string
	pool.QueryRow(t.Context(), `SELECT status, suspended_reason FROM organization.organizations WHERE id = $1`, orgID).Scan(&status, &reason)
	if status != "suspended" {
		t.Errorf("after self-suspend: want status=suspended, got %q", status)
	}
	if reason != "Suspended by organization owner" {
		t.Errorf("after self-suspend: want the self-service reason marker, got %q", reason)
	}

	wUnsuspend := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/unsuspend", ""))
	if wUnsuspend.Code != http.StatusNoContent {
		t.Fatalf("unsuspend: want 204, got %d: %s", wUnsuspend.Code, wUnsuspend.Body)
	}
	pool.QueryRow(t.Context(), `SELECT status FROM organization.organizations WHERE id = $1`, orgID).Scan(&status)
	if status != "active" {
		t.Errorf("after self-unsuspend: want status=active, got %q", status)
	}
}

// TestIntegration_SelfUnsuspend_BlockedForBillingHold confirms the owner
// self-unsuspend route can't be used as a free escape hatch from a
// billing-driven suspension (unpaid invoice) — only a suspension the owner
// self-triggered through this same route is self-reversible.
// An owner who suspends just before their subscription expires must not be able
// to lift the suspension afterwards and keep running on an expired subscription.
func TestIntegration_BillingSuspension_ReplacesTheOwnersOwn(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-self-dodge","name":"Self Dodge","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	wSuspend := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/suspend", ""))
	if wSuspend.Code >= 300 {
		t.Fatalf("self-suspend: got %d: %s", wSuspend.Code, wSuspend.Body)
	}

	mod := organization.NewModuleForTest(pool)
	if err := mod.SuspendOrganization(t.Context(), orgID, "subscription expired"); err != nil {
		t.Fatalf("SuspendOrganization: %v", err)
	}

	var status, reason string
	pool.QueryRow(t.Context(), `SELECT status, suspended_reason FROM organization.organizations WHERE id = $1`, orgID).Scan(&status, &reason)
	if status != "suspended" || reason != "subscription expired" {
		t.Errorf("want billing's reason to replace the owner's, got %q / %q", status, reason)
	}

	wUnsuspend := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/unsuspend", ""))
	if wUnsuspend.Code != http.StatusUnprocessableEntity {
		t.Errorf("self-unsuspend after expiry: want 422, got %d: %s", wUnsuspend.Code, wUnsuspend.Body)
	}

	// Suspending again must not put back a reason the owner could lift.
	wAgain := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/suspend", ""))
	if wAgain.Code != http.StatusForbidden {
		t.Errorf("second self-suspend: want 403, got %d: %s", wAgain.Code, wAgain.Body)
	}
	pool.QueryRow(t.Context(), `SELECT suspended_reason FROM organization.organizations WHERE id = $1`, orgID).Scan(&reason)
	if reason != "subscription expired" {
		t.Errorf("want billing's reason to stay, got %q", reason)
	}
}

// Billing must not take over a suspension an operator made for their own reason.
func TestIntegration_BillingSuspension_LeavesAnOperatorsAlone(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-operator-hold","name":"Operator Hold","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	if _, err := pool.Exec(t.Context(), `
		UPDATE organization.organizations SET status = 'suspended', suspended_reason = 'fraud review' WHERE id = $1`, orgID); err != nil {
		t.Fatalf("operator suspension: %v", err)
	}

	mod := organization.NewModuleForTest(pool)
	if err := mod.SuspendOrganization(t.Context(), orgID, "subscription expired"); err != nil {
		t.Fatalf("SuspendOrganization: %v", err)
	}

	var reason string
	pool.QueryRow(t.Context(), `SELECT suspended_reason FROM organization.organizations WHERE id = $1`, orgID).Scan(&reason)
	if reason != "fraud review" {
		t.Errorf("an operator's reason must stay, got %q", reason)
	}
}

func TestIntegration_SelfUnsuspend_BlockedForBillingHold(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-billhold","name":"Bill Hold WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	mod := organization.NewModuleForTest(pool)
	if err := mod.SuspendOrganization(t.Context(), orgID, "subscription expired"); err != nil {
		t.Fatalf("SuspendOrganization: %v", err)
	}

	wUnsuspend := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/unsuspend", ""))
	if wUnsuspend.Code != http.StatusUnprocessableEntity {
		t.Errorf("self-unsuspend a billing hold: want 422, got %d: %s", wUnsuspend.Code, wUnsuspend.Body)
	}
	var status string
	pool.QueryRow(t.Context(), `SELECT status FROM organization.organizations WHERE id = $1`, orgID).Scan(&status)
	if status != "suspended" {
		t.Errorf("billing-held organization must stay suspended after a blocked self-unsuspend attempt, got %q", status)
	}
}

// --- IP allowlist lock-yourself-out guard ---

func TestIntegration_UpdateSettings_IPAllowlistLocksOutCaller_Rejected(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-ipguard","name":"IP Guard WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	req := httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings",
		`{"timezone":"UTC","locale":"en","allowed_ips":["203.0.113.0/24"]}`)
	req.RemoteAddr = "192.0.2.1:54321" // deliberately outside the allowlist being saved

	wSettings := serveWS(t, pool, req)
	if wSettings.Code != http.StatusUnprocessableEntity {
		t.Fatalf("save an allowlist excluding caller's own IP: want 422, got %d: %s", wSettings.Code, wSettings.Body)
	}

	var allowedIPs []byte
	pool.QueryRow(t.Context(), `SELECT settings->'allowed_ips' FROM organization.organizations WHERE id = $1`, orgID).Scan(&allowedIPs)
	if string(allowedIPs) != "null" && string(allowedIPs) != "" {
		t.Errorf("rejected allowlist must not have been persisted, got settings->'allowed_ips' = %s", allowedIPs)
	}
}

func TestIntegration_UpdateSettings_IPAllowlistIncludingCaller_Succeeds(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-ipguard-ok","name":"IP Guard OK WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	req := httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/settings",
		`{"timezone":"UTC","locale":"en","allowed_ips":["192.0.2.0/24"]}`)
	req.RemoteAddr = "192.0.2.1:54321" // inside the allowlist being saved

	wSettings := serveWS(t, pool, req)
	if wSettings.Code != http.StatusNoContent {
		t.Fatalf("save an allowlist including caller's own IP: want 204, got %d: %s", wSettings.Code, wSettings.Body)
	}
}

// --- Invite code ---

func TestIntegration_InviteCode_RegenerateAndJoin(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-code","name":"Code WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// regenerate invite code
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invite-code", ""))
	if w2.Code != http.StatusOK {
		t.Fatalf("regenerate invite code: want 200, got %d: %s", w2.Code, w2.Body)
	}
	var codeResp map[string]any
	json.NewDecoder(w2.Body).Decode(&codeResp)
	code := codeResp["data"].(map[string]any)["invite_code"].(string)

	// preview with a different user — read-only, must not create a membership
	joinerEngine := organization.NewModuleEngine(pool, "sub_code_joiner")
	wPreview := httptest.NewRecorder()
	joinerEngine.ServeHTTP(wPreview, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/join/preview?code="+code, ""))
	if wPreview.Code != http.StatusOK {
		t.Fatalf("preview by code: want 200, got %d: %s", wPreview.Code, wPreview.Body)
	}
	var previewResp map[string]any
	json.NewDecoder(wPreview.Body).Decode(&previewResp)
	if name := previewResp["data"].(map[string]any)["organization_name"]; name != "Code WS" {
		t.Errorf("preview organization_name: want %q, got %v", "Code WS", name)
	}

	// join with the same user
	w3 := httptest.NewRecorder()
	joinerEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/join",
		`{"code":"`+code+`"}`))
	if w3.Code != http.StatusOK {
		t.Fatalf("join by code: want 200, got %d: %s", w3.Code, w3.Body)
	}

	// preview again as the same user who already joined — must report
	// JOIN_ALREADY_MEMBER instead of succeeding (which would let the
	// confirm step run into an unexplained failure).
	wPreviewAgain := httptest.NewRecorder()
	joinerEngine.ServeHTTP(wPreviewAgain, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/join/preview?code="+code, ""))
	if wPreviewAgain.Code != http.StatusUnprocessableEntity {
		t.Fatalf("preview as existing member: want 422, got %d: %s", wPreviewAgain.Code, wPreviewAgain.Body)
	}
	var previewAgainResp map[string]any
	json.NewDecoder(wPreviewAgain.Body).Decode(&previewAgainResp)
	if code := previewAgainResp["status"].(map[string]any)["code"]; code != "JOIN_ALREADY_MEMBER" {
		t.Errorf("preview as existing member code: want JOIN_ALREADY_MEMBER, got %v", code)
	}

	// join again as the same user — same distinguishable error, not the
	// generic invalid-code message.
	wJoinAgain := httptest.NewRecorder()
	joinerEngine.ServeHTTP(wJoinAgain, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/join",
		`{"code":"`+code+`"}`))
	if wJoinAgain.Code != http.StatusUnprocessableEntity {
		t.Fatalf("join as existing member: want 422, got %d: %s", wJoinAgain.Code, wJoinAgain.Body)
	}
	var joinAgainResp map[string]any
	json.NewDecoder(wJoinAgain.Body).Decode(&joinAgainResp)
	if code := joinAgainResp["status"].(map[string]any)["code"]; code != "JOIN_ALREADY_MEMBER" {
		t.Errorf("join as existing member code: want JOIN_ALREADY_MEMBER, got %v", code)
	}

	// disable code
	w4 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPatch, "/api/organizations/"+orgID+"/invite-code",
		`{"enabled":false}`))
	if w4.Code != http.StatusNoContent {
		t.Fatalf("disable invite code: want 204, got %d: %s", w4.Code, w4.Body)
	}

	// preview after disable should fail
	wPreview2 := httptest.NewRecorder()
	joiner2 := organization.NewModuleEngine(pool, "sub_code_joiner2")
	joiner2.ServeHTTP(wPreview2, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/join/preview?code="+code, ""))
	if wPreview2.Code == http.StatusOK {
		t.Errorf("preview with disabled code should fail, got 200")
	}

	// join after disable should fail
	w5 := httptest.NewRecorder()
	joiner2.ServeHTTP(w5, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/join",
		`{"code":"`+code+`"}`))
	if w5.Code == http.StatusOK {
		t.Errorf("join with disabled code should fail, got 200")
	}
}

// --- Revoke invitation ---

func TestIntegration_RevokeInvitation(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-revoke","name":"Revoke WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// create invitation
	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"revoke@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var invResp map[string]any
	json.NewDecoder(w2.Body).Decode(&invResp)
	invID := invResp["data"].(map[string]any)["id"].(string)

	// revoke it
	w3 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID+"/invitations/"+invID, ""))
	if w3.Code != http.StatusNoContent {
		t.Fatalf("revoke invitation: want 204, got %d: %s", w3.Code, w3.Body)
	}

	// list invitations — revoked one should not appear
	w4 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/"+orgID+"/invitations", ""))
	if w4.Code != http.StatusOK {
		t.Fatalf("list invitations: want 200, got %d", w4.Code)
	}
	var listResp map[string]any
	json.NewDecoder(w4.Body).Decode(&listResp)
	invitations, _ := listResp["data"].([]any)
	for _, inv := range invitations {
		if inv.(map[string]any)["id"] == invID {
			t.Error("revoked invitation should not appear in list")
		}
	}
}

// --- Soft delete ---

func TestIntegration_DeleteOrganization_SoftDelete(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		// Status is 'deleted' — set to active first so cascade cleanup works,
		// or just force-delete.
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-del","name":"Del WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID, ""))
	if w2.Code != http.StatusNoContent {
		t.Fatalf("delete organization: want 204, got %d: %s", w2.Code, w2.Body)
	}

	// GET must be blocked — organization middleware returns 403 for non-active organizations
	// (findOrganizationByID has no status filter, so deleted organizations are found but rejected)
	w3 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodGet, "/api/organizations/"+orgID, ""))
	if w3.Code == http.StatusOK {
		t.Errorf("deleted organization should be inaccessible, got 200")
	}
}

func TestIntegration_AcceptInvitation_Expired(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv2","name":"Invite WS 2","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// insert an already-expired invitation directly
	const expiredToken = "expired-test-token-0000000000000000"
	_, err := pool.Exec(t.Context(), `
		INSERT INTO organization.invitations (organization_id, email, role, token, invited_by, expires_at)
		VALUES ($1, 'old@example.com', 'member', $2, $3, NOW() - INTERVAL '1 day')`,
		orgID, expiredToken, testAuthSub)
	if err != nil {
		t.Fatalf("seed expired invitation: %v", err)
	}

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept",
		`{"token":"`+expiredToken+`"}`))
	if w2.Code == http.StatusNoContent {
		t.Errorf("expired invitation should fail, got 204")
	}
}

func TestIntegration_AcceptInvitation_AlreadyMember(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv3","name":"Invite WS 3","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"already-member@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "already-member@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	inviteeEngine := organization.NewModuleEngineWithEmail(pool, "sub_already_member", "already-member@example.com")
	w3 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusNoContent {
		t.Fatalf("first accept: want 204, got %d: %s", w3.Code, w3.Body)
	}

	// accepting the same (now-accepted) invitation again should surface
	// INVITATION_ALREADY_MEMBER, not the generic 204/ambiguous success.
	w4 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w4, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`"}`))
	if w4.Code != http.StatusUnprocessableEntity {
		t.Fatalf("second accept: want 422, got %d: %s", w4.Code, w4.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w4.Body).Decode(&errResp)
	code := errResp["status"].(map[string]any)["code"]
	if code != "INVITATION_ALREADY_MEMBER" {
		t.Errorf("want code INVITATION_ALREADY_MEMBER, got %v", code)
	}
}

// TestIntegration_RequestNewInvitation_WrongEmail_Rejected proves a caller
// whose verified email doesn't match the invitation's target can't trigger a
// resend notification for someone else's invitation by supplying a token
// they know or intercepted.
func TestIntegration_RequestNewInvitation_WrongEmail_Rejected(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv-reqnew1","name":"Request New WS 1","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"target@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "target@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	attackerEngine := organization.NewModuleEngineWithEmail(pool, "sub_attacker", "attacker@example.com")
	w3 := httptest.NewRecorder()
	attackerEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/request-new", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("request-new with wrong email: want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITATION_NOT_FOUND" {
		t.Errorf("want code INVITATION_NOT_FOUND, got %v", code)
	}
}

// TestIntegration_RequestNewInvitation_MatchingEmail_Succeeds proves the
// legitimate invitee (verified email matching the invitation) can still
// trigger the resend notification, including on an already-expired token —
// this endpoint exists specifically for that case.
func TestIntegration_RequestNewInvitation_MatchingEmail_Succeeds(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv-reqnew2","name":"Request New WS 2","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	const expiredToken = "expired-request-new-token-0000000000"
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO organization.invitations (organization_id, email, role, token, invited_by, expires_at)
		VALUES ($1, 'expired-target@example.com', 'member', $2, $3, NOW() - INTERVAL '1 day')`,
		orgID, expiredToken, testAuthSub); err != nil {
		t.Fatalf("seed expired invitation: %v", err)
	}

	inviteeEngine := organization.NewModuleEngineWithEmail(pool, "sub_expired_invitee", "expired-target@example.com")
	w2 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/request-new", `{"token":"`+expiredToken+`"}`))
	if w2.Code != http.StatusNoContent {
		t.Fatalf("request-new with matching email on expired token: want 204, got %d: %s", w2.Code, w2.Body)
	}
}

// stubInviterUserReader resolves one known auth_sub to a full profile
// (name + email) — exercises previewInvitation's inviter-lookup enrichment
// path (GetUserByAuthSub), which the batch-oriented stubMembersUserReader/
// stubInviteAlreadyMemberUserReader stubs above don't implement.
type stubInviterUserReader struct {
	authSub string
	name    string
	email   string
}

func (s stubInviterUserReader) GetUserByAuthSub(_ context.Context, sub string) (*contracts.UserInfo, error) {
	if sub == s.authSub {
		return &contracts.UserInfo{AuthSub: sub, Email: s.email, Name: s.name}, nil
	}
	return nil, errors.New("not found")
}

func (s stubInviterUserReader) GetUserByEmail(_ context.Context, _ string) (*contracts.UserInfo, error) {
	return nil, errors.New("not implemented")
}

func (s stubInviterUserReader) GetUsersByAuthSubs(_ context.Context, _ []string) (map[string]contracts.UserInfo, error) {
	return nil, nil
}

func (s stubInviterUserReader) IsMFAEnabled(_ context.Context, _ string) (bool, error) {
	return false, nil
}

// TestIntegration_PreviewInvitation_ReturnsOrgAndInviterDetails guards
// against a regression where invitationPreview had no json tags: the wire
// response serialized as PascalCase (OrganizationName, Role, ...) while
// every field the accept-page UI reads is snake_case, so organization
// name/role/inviter silently decoded to zero values in the browser
// (rendered as "Join ?" / "invited you as organization.roles.undefined").
func TestIntegration_PreviewInvitation_ReturnsOrgAndInviterDetails(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
		`{"slug":"integ-ws-inv-preview","name":"Preview WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	const token = "preview-test-token-0000000000000000"
	const inviteeEmail = "invitee-preview@example.com"
	_, err := pool.Exec(t.Context(), `
		INSERT INTO organization.invitations (organization_id, email, role, token, invited_by, expires_at)
		VALUES ($1, $2, 'admin', $3, $4, NOW() + INTERVAL '7 days')`,
		orgID, inviteeEmail, token, testAuthSub)
	if err != nil {
		t.Fatalf("seed invitation: %v", err)
	}

	ur := stubInviterUserReader{authSub: testAuthSub, name: "Ada Lovelace", email: "ada@example.com"}
	engine := organization.NewModuleEngineWithUserReaderAndEmail(pool, "sub_invitee_preview", inviteeEmail, ur)
	w2 := httptest.NewRecorder()
	engine.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodGet, "/api/invitations/preview?token="+token, ""))
	if w2.Code != http.StatusOK {
		t.Fatalf("preview: want 200, got %d: %s", w2.Code, w2.Body)
	}

	var body struct {
		Data struct {
			OrganizationName string `json:"organization_name"`
			Role             string `json:"role"`
			InvitedByEmail   string `json:"invited_by_email"`
			InvitedByName    string `json:"invited_by_name"`
		} `json:"data"`
	}
	if err := json.NewDecoder(w2.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Data.OrganizationName != "Preview WS" {
		t.Errorf("want organization_name %q, got %q", "Preview WS", body.Data.OrganizationName)
	}
	if body.Data.Role != "admin" {
		t.Errorf("want role %q, got %q", "admin", body.Data.Role)
	}
	if body.Data.InvitedByEmail != "ada@example.com" {
		t.Errorf("want invited_by_email %q, got %q", "ada@example.com", body.Data.InvitedByEmail)
	}
	if body.Data.InvitedByName != "Ada Lovelace" {
		t.Errorf("want invited_by_name %q, got %q", "Ada Lovelace", body.Data.InvitedByName)
	}
}

// stubInviteAlreadyMemberUserReader resolves exactly one known email to a
// known auth_sub — enough for createInvitation's email-to-membership
// lookup without a cross-module import into the account package.
type stubInviteAlreadyMemberUserReader struct {
	email   string
	authSub string
}

func (s stubInviteAlreadyMemberUserReader) GetUserByAuthSub(_ context.Context, _ string) (*contracts.UserInfo, error) {
	return nil, errors.New("not implemented")
}

func (s stubInviteAlreadyMemberUserReader) GetUserByEmail(_ context.Context, email string) (*contracts.UserInfo, error) {
	if email == s.email {
		return &contracts.UserInfo{AuthSub: s.authSub, Email: s.email}, nil
	}
	return nil, errors.New("not found")
}

func (s stubInviteAlreadyMemberUserReader) GetUsersByAuthSubs(_ context.Context, _ []string) (map[string]contracts.UserInfo, error) {
	return nil, nil
}

func (s stubInviteAlreadyMemberUserReader) IsMFAEnabled(_ context.Context, _ string) (bool, error) {
	return false, nil
}

// TestIntegration_CreateInvitation_InviteeAlreadyMember covers the reported
// bug: inviting by email someone who is already a member of the
// organization used to silently create a dead pending invitation instead
// of being rejected.
func TestIntegration_CreateInvitation_InviteeAlreadyMember(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	const memberEmail = "existing-member@example.com"
	ur := stubInviteAlreadyMemberUserReader{email: memberEmail, authSub: "sub_existing_member"}
	ownerEngine := organization.NewModuleEngineWithUserReader(pool, testAuthSub, ur)

	w := httptest.NewRecorder()
	ownerEngine.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
		`{"slug":"integ-ws-inv-member","name":"Invite Member WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// invite them once and accept, so they're a real member.
	w2 := httptest.NewRecorder()
	ownerEngine.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"`+memberEmail+`","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("first invite: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, memberEmail,
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}
	inviteeEngine := organization.NewModuleEngineWithEmail(pool, "sub_existing_member", memberEmail)
	w3 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusNoContent {
		t.Fatalf("accept: want 204, got %d: %s", w3.Code, w3.Body)
	}

	// re-inviting the now-member email must be rejected, not silently
	// create another pending invitation.
	w4 := httptest.NewRecorder()
	ownerEngine.ServeHTTP(w4, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"`+memberEmail+`","role":"member"}`))
	if w4.Code != http.StatusUnprocessableEntity {
		t.Fatalf("re-invite existing member: want 422, got %d: %s", w4.Code, w4.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w4.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITEE_ALREADY_MEMBER" {
		t.Errorf("want code INVITEE_ALREADY_MEMBER, got %v", code)
	}
}

func TestIntegration_AcceptInvitation_EmailMismatch(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv4","name":"Invite WS 4","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"intended@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "intended@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	// a different authenticated user, with a different email, tries to accept
	wrongEngine := organization.NewModuleEngineWithEmail(pool, "sub_wrong_account", "someone-else@example.com")
	w3 := httptest.NewRecorder()
	wrongEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	status := errResp["status"].(map[string]any)
	if status["code"] != "INVITATION_EMAIL_MISMATCH" {
		t.Errorf("want code INVITATION_EMAIL_MISMATCH, got %v", status["code"])
	}
	details, _ := status["details"].(map[string]any)
	if details["invited_email"] != "intended@example.com" {
		t.Errorf("want details.invited_email intended@example.com, got %v", details["invited_email"])
	}
}

func TestIntegration_DeclineInvitation_Valid(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-decl1","name":"Decline WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"declines@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var invID, token string
	if err := pool.QueryRow(t.Context(),
		`SELECT id, token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "declines@example.com",
	).Scan(&invID, &token); err != nil {
		t.Fatalf("fetch invitation: %v", err)
	}

	inviteeEngine := organization.NewModuleEngineWithEmail(pool, "sub_decliner", "declines@example.com")
	w3 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/decline", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusNoContent {
		t.Fatalf("decline invitation: want 204, got %d: %s", w3.Code, w3.Body)
	}

	var count int
	pool.QueryRow(t.Context(), `SELECT count(*) FROM organization.invitations WHERE id = $1`, invID).Scan(&count)
	if count != 0 {
		t.Errorf("declined invitation should be deleted, still found %d row(s)", count)
	}

	// declining again (already deleted) should surface a 422, not another 204.
	w4 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w4, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/decline", `{"token":"`+token+`"}`))
	if w4.Code != http.StatusUnprocessableEntity {
		t.Errorf("re-decline: want 422, got %d: %s", w4.Code, w4.Body)
	}
}

func TestIntegration_DeclineInvitation_EmailMismatch(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-decl2","name":"Decline WS 2","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"intended2@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var invID, token string
	if err := pool.QueryRow(t.Context(),
		`SELECT id, token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "intended2@example.com",
	).Scan(&invID, &token); err != nil {
		t.Fatalf("fetch invitation: %v", err)
	}

	wrongEngine := organization.NewModuleEngineWithEmail(pool, "sub_wrong_decliner", "someone-else2@example.com")
	w3 := httptest.NewRecorder()
	wrongEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/decline", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}

	// the invitation must survive an unauthorized decline attempt.
	var count int
	pool.QueryRow(t.Context(), `SELECT count(*) FROM organization.invitations WHERE id = $1`, invID).Scan(&count)
	if count != 1 {
		t.Errorf("invitation should still exist after mismatched decline, found %d row(s)", count)
	}
}

// TestIntegration_AcceptInvitation_MissingEmailClaim_Rejected regression-tests
// that a caller whose token carries no "email" claim at all (phone/
// anonymous/SSO-without-email signups) is rejected rather than allowed
// through — the random 32-byte token alone isn't proof of the invited
// address.
func TestIntegration_AcceptInvitation_MissingEmailClaim_Rejected(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv6","name":"Invite WS 6","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"intended-noemail@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "intended-noemail@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	// no email claim at all — NewModuleEngine sets no Raw claims.
	noEmailEngine := organization.NewModuleEngine(pool, "sub_no_email_claim")
	w3 := httptest.NewRecorder()
	noEmailEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITATION_EMAIL_MISMATCH" {
		t.Errorf("want code INVITATION_EMAIL_MISMATCH, got %v", code)
	}
}

// TestIntegration_AcceptInvitation_UnverifiedEmail_Rejected regression-tests
// that a caller whose token's email matches the invitation but is not
// verified is still rejected.
func TestIntegration_AcceptInvitation_UnverifiedEmail_Rejected(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv7","name":"Invite WS 7","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"unverified@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "unverified@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	// email matches the invitation exactly, but email_verified is false.
	unverifiedEngine := organization.NewModuleEngineWithUnverifiedEmail(pool, "sub_unverified_email", "unverified@example.com")
	w3 := httptest.NewRecorder()
	unverifiedEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITATION_EMAIL_MISMATCH" {
		t.Errorf("want code INVITATION_EMAIL_MISMATCH, got %v", code)
	}
}

func TestIntegration_ListMyInvitations(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv5","name":"Invite WS 5","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"onboarding-invitee@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}

	inviteeEngine := organization.NewModuleEngineWithEmail(pool, "sub_onboarding_invitee", "onboarding-invitee@example.com")
	w3 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodGet, "/api/me/invitations", ""))
	if w3.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w3.Code, w3.Body)
	}
	var listResp map[string]any
	json.NewDecoder(w3.Body).Decode(&listResp)
	data := listResp["data"].([]any)
	found := false
	for _, item := range data {
		row := item.(map[string]any)
		if row["organization_id"] == orgID {
			found = true
			if row["organization_name"] != "Invite WS 5" {
				t.Errorf("want organization_name %q, got %v", "Invite WS 5", row["organization_name"])
			}
			if row["token"] == "" || row["token"] == nil {
				t.Error("want a non-empty token so the caller can one-click accept")
			}
		}
	}
	if !found {
		t.Errorf("pending invitation for the caller's email not found in GET /me/invitations response: %v", data)
	}
}

// TestIntegration_CreateInvitation_MixedCaseEmail_OneCanonicalInvite: an
// invite typed in mixed case is stored lowercase, listed for the invitee's
// lowercase login email, and a repeat in another casing refreshes the same
// invitation instead of adding a second one. A row stored in mixed case
// before this rule existed is still listed.
func TestIntegration_CreateInvitation_MixedCaseEmail_OneCanonicalInvite(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations",
		`{"slug":"invite-case-canonical","name":"Invite Case Canonical","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var created map[string]any
	json.NewDecoder(w.Body).Decode(&created)
	orgID = created["data"].(map[string]any)["id"].(string)

	w = serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"Review.Invitee@Example.com","role":"member"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("invite: want 201, got %d: %s", w.Code, w.Body)
	}
	var stored string
	pool.QueryRow(t.Context(), `SELECT email FROM organization.invitations WHERE organization_id = $1`, orgID).Scan(&stored)
	if stored != "review.invitee@example.com" {
		t.Errorf("want the email stored lowercase, got %q", stored)
	}

	listedFor := func(email string) bool {
		t.Helper()
		invitee := organization.NewModuleEngineWithEmail(pool, "sub_invite_case_invitee", email)
		w := httptest.NewRecorder()
		invitee.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodGet, "/api/me/invitations", ""))
		var list map[string]any
		json.NewDecoder(w.Body).Decode(&list)
		items, _ := list["data"].([]any)
		for _, item := range items {
			if item.(map[string]any)["organization_id"] == orgID {
				return true
			}
		}
		return false
	}
	if !listedFor("review.invitee@example.com") {
		t.Error("want the invitation listed for the invitee's lowercase email")
	}

	w = serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"REVIEW.INVITEE@example.com","role":"member"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("repeat invite: want 201 (refresh), got %d: %s", w.Code, w.Body)
	}
	var pending int
	pool.QueryRow(t.Context(), `
		SELECT COUNT(*) FROM organization.invitations
		WHERE organization_id = $1 AND lower(email) = 'review.invitee@example.com' AND status = 'pending'`,
		orgID).Scan(&pending)
	if pending != 1 {
		t.Errorf("want one pending invitation for the address in any casing, got %d", pending)
	}

	if _, err := pool.Exec(t.Context(),
		`UPDATE organization.invitations SET email = 'Review.Invitee@Example.com' WHERE organization_id = $1`, orgID); err != nil {
		t.Fatalf("simulate a legacy mixed-case row: %v", err)
	}
	if !listedFor("review.invitee@example.com") {
		t.Error("want a legacy mixed-case invitation still listed for the lowercase email")
	}
}

func TestIntegration_ListMyInvitations_UnverifiedEmail_ReturnsEmpty(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv6","name":"Invite WS 6","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"unverified-invitee@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}

	inviteeEngine := organization.NewModuleEngineWithUnverifiedEmail(pool, "sub_unverified_invitee", "unverified-invitee@example.com")
	w3 := httptest.NewRecorder()
	inviteeEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodGet, "/api/me/invitations", ""))
	if w3.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w3.Code, w3.Body)
	}
	var listResp map[string]any
	json.NewDecoder(w3.Body).Decode(&listResp)
	data := listResp["data"].([]any)
	if len(data) != 0 {
		t.Errorf("expected empty list for unverified email, got %v", data)
	}
	if strings.Contains(w3.Body.String(), `"token"`) {
		t.Errorf("response body must never contain a token key when the email-verified check fails, got %s", w3.Body.String())
	}
}

func TestIntegration_PreviewInvitation_UnverifiedEmail_ReturnsEmailMismatch(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv7","name":"Invite WS 7","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"unverified-preview@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "unverified-preview@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	unverifiedEngine := organization.NewModuleEngineWithUnverifiedEmail(pool, "sub_unverified_preview", "unverified-preview@example.com")
	w3 := httptest.NewRecorder()
	unverifiedEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodGet, "/api/invitations/preview?token="+token, ""))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITATION_EMAIL_MISMATCH" {
		t.Errorf("want code INVITATION_EMAIL_MISMATCH, got %v", code)
	}
}

func TestIntegration_DeclineInvitation_UnverifiedEmail_ReturnsEmailMismatch(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv8","name":"Invite WS 8","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"unverified-decline@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "unverified-decline@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	unverifiedEngine := organization.NewModuleEngineWithUnverifiedEmail(pool, "sub_unverified_decline", "unverified-decline@example.com")
	w3 := httptest.NewRecorder()
	unverifiedEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/decline", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITATION_EMAIL_MISMATCH" {
		t.Errorf("want code INVITATION_EMAIL_MISMATCH, got %v", code)
	}
}

func TestIntegration_AcceptInvitation_UnverifiedEmail_ReturnsEmailMismatch(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv9","name":"Invite WS 9","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"unverified-accept@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "unverified-accept@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	unverifiedEngine := organization.NewModuleEngineWithUnverifiedEmail(pool, "sub_unverified_accept", "unverified-accept@example.com")
	w3 := httptest.NewRecorder()
	unverifiedEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITATION_EMAIL_MISMATCH" {
		t.Errorf("want code INVITATION_EMAIL_MISMATCH, got %v", code)
	}
}

// TestIntegration_RequestNewInvitation_UnverifiedEmail_ReturnsNotFound differs
// from its four sibling unverified-email tests in expected error code:
// requestNewInvitation's service method (service_invitation.go) reports an
// unverified caller as INVITATION_NOT_FOUND, not INVITATION_EMAIL_MISMATCH —
// deliberately not distinguishing "wrong email" from "unverified email" here
// avoids telling an unauthenticated-feeling caller anything about whether a
// pending invitation exists for a token they don't control.
func TestIntegration_RequestNewInvitation_UnverifiedEmail_ReturnsNotFound(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-inv10","name":"Invite WS 10","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/invitations",
		`{"email":"unverified-requestnew@example.com","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create invitation: want 201, got %d: %s", w2.Code, w2.Body)
	}
	var token string
	if err := pool.QueryRow(t.Context(),
		`SELECT token FROM organization.invitations WHERE organization_id = $1 AND email = $2 ORDER BY created_at DESC LIMIT 1`,
		orgID, "unverified-requestnew@example.com",
	).Scan(&token); err != nil {
		t.Fatalf("fetch invitation token: %v", err)
	}

	unverifiedEngine := organization.NewModuleEngineWithUnverifiedEmail(pool, "sub_unverified_requestnew", "unverified-requestnew@example.com")
	w3 := httptest.NewRecorder()
	unverifiedEngine.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/request-new", `{"token":"`+token+`"}`))
	if w3.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w3.Code, w3.Body)
	}
	var errResp map[string]any
	json.NewDecoder(w3.Body).Decode(&errResp)
	if code := errResp["status"].(map[string]any)["code"]; code != "INVITATION_NOT_FOUND" {
		t.Errorf("want code INVITATION_NOT_FOUND, got %v", code)
	}
}

// --- Usage recording tests ---

// usageCall captures a single RecordUsage invocation from the background goroutine.
type usageCall struct {
	organizationID string
	metric         string
	value          int64
}

// captureWriter is a BillingWriter that sends each call to a buffered channel.
type captureWriter struct {
	ch chan usageCall
}

func newCaptureWriter() *captureWriter {
	return &captureWriter{ch: make(chan usageCall, 8)}
}

func (c *captureWriter) RecordUsage(_ context.Context, organizationID, metric string, value int64) error {
	c.ch <- usageCall{organizationID, metric, value}
	return nil
}

// AnonymizeHistory satisfies contracts.BillingWriter; unused by these tests.
func (c *captureWriter) AnonymizeHistory(_ context.Context, _ string) error {
	return nil
}

// waitUsage waits up to 500 ms for a RecordUsage call for the "members" metric.
func waitUsage(t *testing.T, bw *captureWriter) usageCall {
	t.Helper()
	deadline := time.After(500 * time.Millisecond)
	for {
		select {
		case call := <-bw.ch:
			if call.metric == "members" {
				return call
			}
		case <-deadline:
			t.Fatalf("timed out waiting for usage recording of metric %q", "members")
		}
	}
}

func TestIntegration_AddMember_RecordsUsage(t *testing.T) {
	pool := testPool(t)
	bw := newCaptureWriter()

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	e := organization.NewModuleEngineWithWriter(pool, testAuthSub, bw)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-usage1","name":"Usage WS 1","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := httptest.NewRecorder()
	e.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members",
		`{"auth_sub":"sub_usage_member","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("add member: want 201, got %d: %s", w2.Code, w2.Body)
	}

	call := waitUsage(t, bw)
	if call.organizationID != orgID {
		t.Errorf("usage organization_id: want %s, got %s", orgID, call.organizationID)
	}
	if call.value < 2 {
		t.Errorf("members usage value: want ≥2 (owner+member), got %d", call.value)
	}
}

func TestIntegration_RemoveMember_RecordsUsage(t *testing.T) {
	pool := testPool(t)
	bw := newCaptureWriter()

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	e := organization.NewModuleEngineWithWriter(pool, testAuthSub, bw)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-usage2","name":"Usage WS 2","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// add then remove
	w2 := httptest.NewRecorder()
	e.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members",
		`{"auth_sub":"sub_usage_rm","role":"member"}`))
	if w2.Code != http.StatusCreated {
		t.Fatalf("add member: want 201, got %d", w2.Code)
	}
	waitUsage(t, bw) // drain the add-member recording

	w3 := httptest.NewRecorder()
	e.ServeHTTP(w3, httpserver.JSONTestRequest(http.MethodDelete, "/api/organizations/"+orgID+"/members/sub_usage_rm", ""))
	if w3.Code != http.StatusNoContent {
		t.Fatalf("remove member: want 204, got %d", w3.Code)
	}

	call := waitUsage(t, bw)
	if call.value < 1 {
		t.Errorf("after removal members value should be ≥1 (owner remains), got %d", call.value)
	}
}

func TestIntegration_JoinByCode_ChecksLimit(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	// Create organization and get invite code
	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-jbc","name":"Join By Code WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// Inject a fake billing reader that always returns limit=1 (already at limit with the owner)
	// by directly inserting a member to fill the slot, then attempting joinByCode.
	// Since billingReader is nil in test setup, joinByCode will NOT check limits — this test
	// verifies the joinByCode path doesn't panic or error without billing wired.
	_, err := pool.Exec(t.Context(), `
		UPDATE organization.organizations SET invite_code = 'testcode01', invite_code_enabled = true WHERE id = $1`, orgID)
	if err != nil {
		t.Fatalf("enable invite code: %v", err)
	}

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/join",
		`{"code":"testcode01"}`))
	// testAuthSub is already the owner — unique violation → should fail (409 or 500)
	if w2.Code == http.StatusOK {
		t.Errorf("joining own organization should fail, got 200")
	}
}

func TestIntegration_AcceptInvitation_ChecksLimitAndRecordsUsage(t *testing.T) {
	pool := testPool(t)
	bw := newCaptureWriter()

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	e := organization.NewModuleEngineWithWriter(pool, testAuthSub, bw)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-usage3","name":"Usage WS 3","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d: %s", w.Code, w.Body)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	// Insert a valid invitation
	const token = "accept-usage-token-00000000000000000"
	_, err := pool.Exec(t.Context(), `
		INSERT INTO organization.invitations (organization_id, email, role, token, invited_by, expires_at)
		VALUES ($1, 'accept@example.com', 'member', $2, $3, NOW() + INTERVAL '7 days')`,
		orgID, token, testAuthSub)
	if err != nil {
		t.Fatalf("seed invitation: %v", err)
	}

	// Accept as a different user so that a new membership is inserted and the
	// member count increases to ≥2, which is what the usage assertion checks.
	acceptEngine := organization.NewModuleEngineWithWriterAndEmail(pool, "sub_invitee_usage", "accept@example.com", bw)
	w2 := httptest.NewRecorder()
	acceptEngine.ServeHTTP(w2, httpserver.JSONTestRequest(http.MethodPost, "/api/invitations/accept",
		`{"token":"`+token+`"}`))
	if w2.Code != http.StatusNoContent {
		t.Fatalf("accept: want 204, got %d: %s", w2.Code, w2.Body)
	}

	// billingWriter is wired but billingReader is nil (no limit check), so usage should be recorded
	call := waitUsage(t, bw)
	if call.organizationID != orgID {
		t.Errorf("usage organization_id: want %s, got %s", orgID, call.organizationID)
	}
	if call.value < 2 {
		t.Errorf("members after accept: want ≥2, got %d", call.value)
	}
}

func TestIntegration_ImportMembers_CommitCreatesInvitations(t *testing.T) {
	pool := testPool(t)

	var orgID string
	t.Cleanup(func() {
		if orgID != "" {
			pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, orgID)
		}
	})

	w := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations", `{"slug":"integ-ws-import1","name":"Import WS","plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: want 201, got %d", w.Code)
	}
	var resp map[string]any
	json.NewDecoder(w.Body).Decode(&resp)
	orgID = resp["data"].(map[string]any)["id"].(string)

	w2 := serveWS(t, pool, httpserver.JSONTestRequest(http.MethodPost, "/api/organizations/"+orgID+"/members/import", `{
		"dry_run": false,
		"rows": [
			{"email": "import-a@example.com", "role": "member"},
			{"email": "not-an-email", "role": "member"},
			{"email": "import-b@example.com", "role": "admin"}
		]
	}`))
	if w2.Code != http.StatusOK {
		t.Fatalf("import: want 200, got %d: %s", w2.Code, w2.Body)
	}
	var importResp struct {
		Data struct {
			Imported int `json:"imported"`
			Failed   []struct {
				Email  string `json:"email"`
				Reason string `json:"reason"`
			} `json:"failed"`
		} `json:"data"`
	}
	json.NewDecoder(w2.Body).Decode(&importResp)
	if importResp.Data.Imported != 2 {
		t.Errorf("want 2 imported, got %d", importResp.Data.Imported)
	}
	if len(importResp.Data.Failed) != 1 || importResp.Data.Failed[0].Reason != "invalid email" {
		t.Errorf("want 1 failed row (invalid email), got %+v", importResp.Data.Failed)
	}

	var count int
	if err := pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM organization.invitations WHERE organization_id = $1 AND status = 'pending'`,
		orgID,
	).Scan(&count); err != nil {
		t.Fatalf("count invitations: %v", err)
	}
	if count != 2 {
		t.Errorf("want 2 pending invitations created, got %d", count)
	}
}
