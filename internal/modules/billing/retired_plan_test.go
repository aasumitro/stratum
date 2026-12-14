package billing_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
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

// endSubscription expires subID with its period over.
func endSubscription(t *testing.T, pool *pgxpool.Pool, subID string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
		UPDATE billing.subscriptions SET status = 'expired', period_end = now() - interval '1 hour' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end the subscription: %v", err)
	}
}

// planPrice is plan's price on sale for subID's currency and cycle.
func planPrice(t *testing.T, pool *pgxpool.Pool, subID, plan, cycle string) int {
	t.Helper()
	var price int
	if err := pool.QueryRow(t.Context(), `
		SELECT (p.prices -> s.currency ->> $3)::int FROM billing.plans p, billing.subscriptions s
		WHERE p.id = $2 AND s.id = $1`, subID, plan, cycle).Scan(&price); err != nil {
		t.Fatalf("read %s %s price: %v", plan, cycle, err)
	}
	return price
}

// rankPlan sets plan's sort_order, which decides what counts as a lower plan.
func rankPlan(t *testing.T, pool *pgxpool.Pool, plan string, order int) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `UPDATE billing.plans SET sort_order = $2 WHERE id = $1`, plan, order); err != nil {
		t.Fatalf("rank %s: %v", plan, err)
	}
}

// An ended subscription does not come back on a retired plan: Resume without a
// plan is refused, a lower plan is sent to /downgrade, and a plan on sale at
// least as high moves it there and prices it so. Once moved, a repeat reuses the
// invoice, and its plan being on sale, no other plan is taken at Resume.
func TestIntegration_RetiredPlan_ResumeMovesOffIt(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_retired_plan_resume"
		orgID = "00000000-0000-0000-0000-0000000059a5"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "20 days")
	moveToRetiredPlan(t, pool, subID, "retired_r59e")
	var growthRank int
	if err := pool.QueryRow(t.Context(), `SELECT sort_order FROM billing.plans WHERE id = 'growth'`).Scan(&growthRank); err != nil {
		t.Fatalf("read growth rank: %v", err)
	}
	rankPlan(t, pool, "retired_r59e", growthRank)
	endSubscription(t, pool, subID)
	useProviderTransport(t, http.StatusInternalServerError)
	engine := billing.NewModuleEngine(pool, user, orgID)
	resume := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/resume", body))
		return w
	}
	refused := func(body, code string) {
		t.Helper()
		if w := resume(body); w.Code != http.StatusUnprocessableEntity || (code != "" && responseErrorCode(t, w) != code) {
			t.Errorf("resume %s: want 422 %s, got %d: %s", body, code, w.Code, w.Body)
		}
	}

	refused("", "UNKNOWN_PLAN")
	refused(`{"plan":"retired_r59e","cycle":"monthly"}`, "UNKNOWN_PLAN")
	refused(`{"plan":"growth"}`, "")
	refused(`{"plan":"solo","cycle":"monthly"}`, "PLAN_CHANGE_IS_DOWNGRADE")
	refused(`{"plan":"custom","cycle":"monthly"}`, "PLAN_NOT_SELF_SERVICE")
	if n := len(pendingInvoiceIDs(t, pool, subID, "subscription")); n != 0 {
		t.Fatalf("refused resumes: want no invoice, got %d", n)
	}

	if w := resume(`{"plan":"growth","cycle":"monthly"}`); w.Code != http.StatusOK {
		t.Fatalf("resume onto growth: want 200, got %d: %s", w.Code, w.Body)
	}
	first := pendingInvoiceIDs(t, pool, subID, "subscription")
	if len(first) != 1 {
		t.Fatalf("resume onto growth: want 1 pending, got %d", len(first))
	}
	if got, want := latestSubtotal(t, pool, subID), planPrice(t, pool, subID, "growth", "monthly"); got != want {
		t.Errorf("resume onto growth: want subtotal %d, got %d", want, got)
	}
	var from, to, fromCycle, toCycle string
	if err := pool.QueryRow(t.Context(), `
		SELECT from_plan, to_plan, from_cycle, to_cycle FROM billing.subscription_history
		WHERE subscription_id = $1 AND action = 'upgrade' ORDER BY changed_at DESC LIMIT 1`, subID).Scan(&from, &to, &fromCycle, &toCycle); err != nil {
		t.Fatalf("read the move's history: %v", err)
	}
	if from != "retired_r59e" || to != "growth" || fromCycle != "monthly" || toCycle != "monthly" {
		t.Errorf("move history: want retired_r59e monthly to growth monthly, got %s %s to %s %s", from, fromCycle, to, toCycle)
	}

	if w := resume(`{"plan":"growth","cycle":"monthly"}`); w.Code != http.StatusOK {
		t.Fatalf("repeat: want 200, got %d: %s", w.Code, w.Body)
	}
	if got := pendingInvoiceIDs(t, pool, subID, "subscription"); len(got) != 1 || got[0] != first[0] {
		t.Errorf("repeat: want the same invoice %s kept, got %v", first[0], got)
	}
	refused(`{"plan":"growth","cycle":"yearly"}`, "PLAN_CHANGE_NOT_ALLOWED")

	var plan, cycle, status string
	if err := pool.QueryRow(t.Context(),
		`SELECT plan, cycle, status FROM billing.subscriptions WHERE id = $1`, subID).Scan(&plan, &cycle, &status); err != nil {
		t.Fatalf("read subscription: %v", err)
	}
	if plan != "growth" || cycle != "monthly" || status != "expired" {
		t.Errorf("before payment: want growth monthly, still expired, got %s %s %s", plan, cycle, status)
	}

	var amount int64
	if err := pool.QueryRow(t.Context(), `SELECT amount_cents FROM billing.invoices WHERE id = $1`, first[0]).Scan(&amount); err != nil {
		t.Fatalf("read resume invoice: %v", err)
	}
	seedPaymentLink(pool, first[0], "cs_59a5_resume", "stripe", "USD", amount)
	postPaidStripeWebhook(t, billing.NewWebhookModuleEngine(pool, user, orgID), "cs_59a5_resume")
	if err := pool.QueryRow(t.Context(),
		`SELECT plan, cycle, status FROM billing.subscriptions WHERE id = $1`, subID).Scan(&plan, &cycle, &status); err != nil {
		t.Fatalf("read subscription after payment: %v", err)
	}
	if plan != "growth" || cycle != "monthly" || status != "active" {
		t.Errorf("after payment: want growth monthly active, got %s %s %s", plan, cycle, status)
	}
}

// A late payment of the renewal priced for the retired plan does not bring the
// subscription back once it moved to a higher plan at Resume: it would grant
// that plan for the retired plan's price.
func TestIntegration_RetiredPlan_LatePaymentAfterMoveDoesNotReactivate(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_retired_plan_late"
		orgID = "00000000-0000-0000-0000-0000000059a7"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	moveToRetiredPlan(t, pool, subID, "retired_r59g")
	rankPlan(t, pool, "retired_r59g", 0)
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_59a7_old", "expired")
	endSubscription(t, pool, subID)
	if _, err := pool.Exec(t.Context(), `UPDATE billing.invoices SET status = 'failed' WHERE id = $1`, renewal); err != nil {
		t.Fatalf("fail the renewal: %v", err)
	}
	e := billing.NewWebhookModuleEngine(pool, user, orgID)
	useProviderTransport(t, http.StatusInternalServerError)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/resume", `{"plan":"growth","cycle":"yearly"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("resume onto growth: want 200, got %d: %s", w.Code, w.Body)
	}

	postPaidStripeWebhook(t, e, "cs_59a7_old")

	if got := subscriptionStatus(t, pool, subID); got != "expired" {
		t.Errorf("late payment of the retired plan's renewal: want the subscription still expired, got %q", got)
	}
}

// Naming a plan at Resume changes the plan, so it passes the MFA gate; a plain
// Resume does not.
func TestResume_MFAOnlyWhenChoosingPlan(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gated := 0
	mfa := func(c *gin.Context) {
		gated++
		c.AbortWithStatus(http.StatusForbidden)
	}
	r := gin.New()
	r.POST("/resume", billing.MFAWhenChoosingPlan(mfa), func(c *gin.Context) {
		body, _ := io.ReadAll(c.Request.Body)
		c.String(http.StatusOK, string(body))
	})
	for _, tc := range []struct {
		body string
		want int
	}{
		{"", http.StatusOK},
		{"{}", http.StatusOK},
		{`{"plan":"growth","cycle":"yearly"}`, http.StatusForbidden},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/resume", strings.NewReader(tc.body)))
		if w.Code != tc.want {
			t.Errorf("body %q: want %d, got %d", tc.body, tc.want, w.Code)
		}
		if tc.want == http.StatusOK && w.Body.String() != tc.body {
			t.Errorf("body %q: the handler read %q", tc.body, w.Body.String())
		}
	}
	if gated != 1 {
		t.Errorf("want the MFA gate run once, got %d", gated)
	}
}

// A Resume invoice issued while the plan was on sale is still honored after it
// is retired: Resume again returns it rather than refusing.
func TestIntegration_RetiredPlan_ResumeInvoiceIssuedBeforeIsHonored(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_retired_plan_honored"
		orgID = "00000000-0000-0000-0000-0000000059a6"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "20 days")
	moveToRetiredPlan(t, pool, subID, "retired_r59f")
	endSubscription(t, pool, subID)
	useProviderTransport(t, http.StatusInternalServerError)
	engine := billing.NewModuleEngine(pool, user, orgID)
	resume := func() int {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/resume", ""))
		return w.Code
	}

	setActive := func(active bool) {
		if _, err := pool.Exec(t.Context(), `UPDATE billing.plans SET active = $2 WHERE id = $1`, "retired_r59f", active); err != nil {
			t.Fatalf("set plan active=%v: %v", active, err)
		}
	}
	setActive(true)
	if code := resume(); code != http.StatusOK {
		t.Fatalf("resume while on sale: want 200, got %d", code)
	}
	setActive(false)
	if code := resume(); code != http.StatusOK {
		t.Errorf("resume after retirement with its invoice pending: want 200, got %d", code)
	}
	if n := len(pendingInvoiceIDs(t, pool, subID, "subscription")); n != 1 {
		t.Errorf("want the one invoice issued before retirement, got %d", n)
	}
}
