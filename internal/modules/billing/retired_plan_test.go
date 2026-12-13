package billing_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/modules/billing"
	"github.com/aasumitro/stratum/internal/platform/httpserver"
)

// moveToRetiredPlan seeds plan, retired from sale at 700 a month with a
// members limit of 4 and ranked above every plan on sale, and moves subID onto
// it. The cleanup moves the subscription to growth (a scheduled change, if
// any, stays: it never names this plan) and drops the limit first, so the plan
// can be deleted.
func moveToRetiredPlan(t *testing.T, pool *pgxpool.Pool, subID, plan string) {
	t.Helper()
	seedLowPlan(t, pool, plan, 700, false)
	if _, err := pool.Exec(t.Context(), `UPDATE billing.plans SET sort_order = 99 WHERE id = $1`, plan); err != nil {
		t.Fatalf("rank retired plan: %v", err)
	}
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO billing.plan_features (plan_id, feature_id, limit_value) VALUES ($1, 'members', 4)`, plan); err != nil {
		t.Fatalf("seed retired plan limits: %v", err)
	}
	if _, err := pool.Exec(t.Context(),
		`UPDATE billing.subscriptions SET plan = $2, cycle = 'monthly' WHERE id = $1`, subID, plan); err != nil {
		t.Fatalf("move to retired plan: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE billing.subscriptions SET plan = 'growth' WHERE id = $1`, subID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM billing.plan_features WHERE plan_id = $1`, plan)
	})
}

// latestSubtotal is the newest invoice of subID before tax.
func latestSubtotal(t *testing.T, pool *pgxpool.Pool, subID string) int {
	t.Helper()
	var subtotal int
	if err := pool.QueryRow(t.Context(), `
		SELECT amount_cents - tax_cents FROM billing.invoices
		WHERE subscription_id = $1 ORDER BY created_at DESC LIMIT 1`, subID).Scan(&subtotal); err != nil {
		t.Fatalf("read latest invoice: %v", err)
	}
	return subtotal
}

// A subscription on a plan retired from sale is grandfathered: its renewal is
// still issued, priced from that plan.
func TestIntegration_RetiredPlan_RenewalIsIssued(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_retired_plan_renewal"
		orgID = "00000000-0000-0000-0000-0000000059a1"
	)
	setupBillingTest(t, pool, orgID)
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleOrganizationCreated(t.Context(), encodeOrganizationCreatedEventFor(orgID, user)); err != nil {
		t.Fatalf("provision: %v", err)
	}
	subID := getSubscriptionID(pool, orgID)
	queued := queuedPayloads(t, pool, events.RoutingKeySubscriptionAutoInvoice, orgID)
	if len(queued) == 0 {
		t.Fatal("want an auto-invoice queued")
	}
	if _, err := pool.Exec(t.Context(),
		`UPDATE billing.subscriptions SET status = 'active', trial_end = NULL WHERE id = $1`, subID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	moveToRetiredPlan(t, pool, subID, "retired_r59a")
	useProviderTransport(t, http.StatusInternalServerError)
	_ = mod.Worker.HandleSubscriptionAutoInvoice(t.Context(), queued[len(queued)-1])

	ids := pendingInvoiceIDs(t, pool, subID, "subscription")
	if len(ids) != 1 {
		t.Fatalf("renewal on a retired plan: want 1 pending, got %d", len(ids))
	}
	var subtotal int
	if err := pool.QueryRow(t.Context(),
		`SELECT amount_cents - tax_cents FROM billing.invoices WHERE id = $1`, ids[0]).Scan(&subtotal); err != nil {
		t.Fatalf("read renewal: %v", err)
	}
	if subtotal != 700 {
		t.Errorf("renewal subtotal: want the retired plan's 700, got %d", subtotal)
	}
}

// Its limits and features still apply, its catalog still prices it (marked
// inactive, so no picker offers it), and it can still be extended.
func TestIntegration_RetiredPlan_KeepsLimitsCatalogAndExtend(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_retired_plan_keeps"
		orgID = "00000000-0000-0000-0000-0000000059a2"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "20 days")
	moveToRetiredPlan(t, pool, subID, "retired_r59b")
	useProviderTransport(t, http.StatusInternalServerError)

	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if _, limit, err := mod.CheckUsageLimit(t.Context(), orgID, "members"); err != nil || limit != 4 {
		t.Errorf("usage limit on a retired plan: want the plan's 4, got %d (%v)", limit, err)
	}

	engine := billing.NewModuleEngine(pool, user, orgID)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodGet, billingURL(orgID)+path, ""))
		return w
	}

	if w := get("/features"); w.Code != http.StatusOK {
		t.Errorf("features on a retired plan: want 200, got %d: %s", w.Code, w.Body)
	}

	w := get("/plans/catalog")
	if w.Code != http.StatusOK {
		t.Fatalf("catalog: want 200, got %d: %s", w.Code, w.Body)
	}
	var catalog struct {
		Data []struct {
			ID     string                    `json:"id"`
			Active bool                      `json:"active"`
			Prices map[string]map[string]int `json:"prices"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	found := false
	for _, p := range catalog.Data {
		if p.ID == "retired_r59b" {
			found = true
			if p.Active || p.Prices["USD"]["monthly"] != 700 {
				t.Errorf("own retired plan: want inactive at 700, got active=%v prices=%v", p.Active, p.Prices)
			}
		}
	}
	if !found {
		t.Error("catalog: want the organization's own retired plan listed")
	}

	// Activating a trial and the pending-changes bar preview the plan the
	// subscription has, with no target.
	w = get("/preview")
	var preview struct {
		Data struct {
			PlanLineCents int `json:"plan_line_cents"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &preview) != nil || preview.Data.PlanLineCents != 700 {
		t.Errorf("preview of the retired plan: want 200 at 700, got %d: %s", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/extend", `{"months":1}`))
	if w.Code != http.StatusOK {
		t.Fatalf("extend on a retired plan: want 200, got %d: %s", w.Code, w.Body)
	}
	if got := latestSubtotal(t, pool, subID); got != 700 {
		t.Errorf("extend on a retired plan: want 700 for one month, got %d", got)
	}
}

// It can move off the retired plan to one on sale, but not choose the retired
// plan again on another cycle.
func TestIntegration_RetiredPlan_MovesOffButNotOntoIt(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_retired_plan_moves"
		orgID = "00000000-0000-0000-0000-0000000059a4"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "20 days")
	moveToRetiredPlan(t, pool, subID, "retired_r59d")
	engine := billing.NewModuleEngine(pool, user, orgID)
	send := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httpserver.JSONTestRequest(method, billingURL(orgID)+path, body))
		return w
	}

	w := send(http.MethodPatch, "/plan", `{"plan":"retired_r59d","cycle":"yearly","terms_agreed":true}`)
	if w.Code != http.StatusUnprocessableEntity || responseErrorCode(t, w) != "UNKNOWN_PLAN" {
		t.Errorf("another cycle of the retired plan: want 422 UNKNOWN_PLAN, got %d: %s", w.Code, w.Body)
	}

	if w := send(http.MethodPost, "/downgrade", `{"plan":"solo","cycle":"monthly"}`); w.Code != http.StatusOK {
		t.Errorf("downgrade off the retired plan: want 200, got %d: %s", w.Code, w.Body)
	}
}

// Another organization's retired plan is not listed to this one.
func TestIntegration_RetiredPlan_NotListedToOthers(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_retired_plan_others"
		orgID = "00000000-0000-0000-0000-0000000059a3"
	)
	setupBillingTest(t, pool, orgID)
	provisionActive(t, pool, orgID, user, "20 days")
	seedLowPlan(t, pool, "retired_r59c", 700, false)

	w := httptest.NewRecorder()
	billing.NewModuleEngine(pool, user, orgID).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodGet, billingURL(orgID)+"/plans/catalog", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("catalog: want 200, got %d: %s", w.Code, w.Body)
	}
	var catalog struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	for _, p := range catalog.Data {
		if p.ID == "retired_r59c" {
			t.Error("catalog: a retired plan this organization is not on must not be listed")
		}
	}
}
