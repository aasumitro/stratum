package billing_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/modules/billing"
	"github.com/aasumitro/stratum/internal/platform/httpserver"
)

// graceState is what the grace tests read back about a subscription.
type graceState struct {
	status     string
	periodEnd  time.Time
	graceUntil *time.Time
	trialEnd   *time.Time
}

func readGraceState(t *testing.T, pool *pgxpool.Pool, subID string) graceState {
	t.Helper()
	var g graceState
	if err := pool.QueryRow(t.Context(),
		`SELECT status, period_end, grace_until, trial_end FROM billing.subscriptions WHERE id = $1`, subID,
	).Scan(&g.status, &g.periodEnd, &g.graceUntil, &g.trialEnd); err != nil {
		t.Fatalf("read subscription: %v", err)
	}
	return g
}

// endPeriod moves subID's period (and trial, when it has one) to have ended ago.
func endPeriod(t *testing.T, pool *pgxpool.Pool, subID, ago string) time.Time {
	t.Helper()
	var end time.Time
	if err := pool.QueryRow(t.Context(), `
		UPDATE billing.subscriptions
		SET period_end = now() - $2::interval,
		    trial_end = CASE WHEN trial_end IS NULL THEN NULL ELSE now() - $2::interval END
		WHERE id = $1 RETURNING period_end`, subID, ago).Scan(&end); err != nil {
		t.Fatalf("end the period: %v", err)
	}
	return end
}

func runCheck(t *testing.T, mod *billing.Module, subID, orgID string) {
	t.Helper()
	if err := mod.Worker.HandleSubscriptionCheck(t.Context(), encodeSubscriptionCheckEvent(subID, orgID, time.Now())); err != nil {
		t.Fatalf("HandleSubscriptionCheck: %v", err)
	}
}

// endedWithRenewal provisions an active subscription whose renewal is pending,
// with a pending checkout extID, and ends its period ago.
func endedWithRenewal(t *testing.T, pool *pgxpool.Pool, orgID, user, extID, ago string) (subID, renewal string, end time.Time) {
	t.Helper()
	subID = provisionActive(t, pool, orgID, user, "2 days")
	renewal = issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, extID, "pending")
	end = endPeriod(t, pool, subID, ago)
	return subID, renewal, end
}

func near(a, b time.Time) bool { return a.Sub(b).Abs() < time.Minute }

// An active subscription whose renewal is unpaid when the period ends keeps access in
// grace for seven days: nothing fails, nobody is suspended, and the owner hears of it
// with two reminders before access ends.
func TestIntegration_Grace_ActiveEntersGrace(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_enter_user"
		orgID = "00000000-0000-0000-0000-000000009601"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, end := endedWithRenewal(t, pool, orgID, user, "cs_9601", "1 minute")

	suspender := &stubOrgSuspender{}
	mod := billing.NewModuleForTestWithSuspender(pool, suspender)
	runCheck(t, mod, subID, orgID)

	g := readGraceState(t, pool, subID)
	if g.status != "grace" || g.graceUntil == nil || !near(*g.graceUntil, end.AddDate(0, 0, 7)) {
		t.Fatalf("want grace until end+7d, got %q %v", g.status, g.graceUntil)
	}
	if got := invoiceStatus(t, pool, renewal); got != "pending" {
		t.Errorf("renewal: want pending, got %q", got)
	}
	if len(suspender.calls) != 0 {
		t.Errorf("want no suspension in grace, got %v", suspender.calls)
	}
	for key, want := range map[string]int{
		events.RoutingKeySubscriptionGraceStarted:  1,
		events.RoutingKeySubscriptionPaymentRemind: 1,
		events.RoutingKeySubscriptionPaymentFinal:  1,
		events.RoutingKeySubscriptionExpired:       0,
	} {
		if got := countOrgOutboxRows(t, pool, key, orgID); got != want {
			t.Errorf("%s: want %d outbox rows, got %d", key, want, got)
		}
	}
	var started events.SubscriptionGraceStarted
	if payloads := queuedPayloads(t, pool, events.RoutingKeySubscriptionGraceStarted, orgID); len(payloads) == 1 {
		started, _ = events.Decode[events.SubscriptionGraceStarted](payloads[0])
	}
	if started.PaymentProcessing || !near(started.AccessUntil, end.AddDate(0, 0, 7)) {
		t.Errorf("grace-started: want access until end+7d without a processing payment, got %+v", started)
	}
	var history int
	pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM billing.subscription_history WHERE subscription_id = $1 AND action = 'grace'`, subID).Scan(&history)
	if history != 1 {
		t.Errorf("want one grace history row, got %d", history)
	}

	// A second check inside grace changes nothing.
	runCheck(t, mod, subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Errorf("second check: want grace, got %q", got)
	}
}

// A past_due subscription's failed payment already queued its own reminders; grace adds none.
func TestIntegration_Grace_PastDueEntersGraceWithoutNewNotices(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_pastdue_user"
		orgID = "00000000-0000-0000-0000-000000009602"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, _ := endedWithRenewal(t, pool, orgID, user, "cs_9602", "1 minute")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET status = 'past_due' WHERE id = $1`, subID); err != nil {
		t.Fatalf("set past_due: %v", err)
	}
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)

	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Fatalf("want grace, got %q", got)
	}
	if got := countOrgOutboxRows(t, pool, events.RoutingKeySubscriptionPaymentRemind, orgID); got != 0 {
		t.Errorf("want no new day-3 notice, got %d", got)
	}
}

// Grace is only for a paid period whose renewal is owed. Everything else ends at the
// period end as before.
func TestIntegration_Grace_NotEntered(t *testing.T) {
	cases := []struct {
		name, orgID, ago, want string
		renewal                bool
		setup                  string
	}{
		{"no renewal pending", "00000000-0000-0000-0000-000000009611", "1 minute", "expired", false, ""},
		{"an activation still unpaid", "00000000-0000-0000-0000-000000009612", "1 minute", "expired", true,
			`INSERT INTO billing.invoices (subscription_id, amount_cents, currency, kind) VALUES ($1, 900, 'USD', 'activation')`},
		{"a cancellation scheduled", "00000000-0000-0000-0000-000000009613", "1 minute", "cancelled", true,
			`UPDATE billing.subscriptions SET scheduled_cancel_at = now() WHERE id = $1`},
		{"the check runs after the grace days", "00000000-0000-0000-0000-000000009614", "8 days", "expired", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPoolBilling(t)
			user := "integ_grace_not_" + tc.orgID[len(tc.orgID)-2:]
			setupBillingTest(t, pool, tc.orgID)
			subID := provisionActive(t, pool, tc.orgID, user, "2 days")
			if tc.renewal {
				issueRenewal(t, pool, subID, tc.orgID)
			}
			if tc.setup != "" {
				if _, err := pool.Exec(t.Context(), tc.setup, subID); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			endPeriod(t, pool, subID, tc.ago)
			runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, tc.orgID)
			if got := readGraceState(t, pool, subID); got.status != tc.want || got.graceUntil != nil {
				t.Errorf("want %s without grace_until, got %q %v", tc.want, got.status, got.graceUntil)
			}
		})
	}
}

// A trial was never paid for: it ends at trial_end unless a payment of its conversion
// invoice is on its way, which holds it until that payment settles.
func TestIntegration_Grace_TrialOnlyWithProcessingPayment(t *testing.T) {
	cases := []struct {
		name, orgID, link, want string
	}{
		{"unpaid", "00000000-0000-0000-0000-000000009621", "pending", "expired"},
		{"payment processing", "00000000-0000-0000-0000-000000009622", "processing", "grace"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPoolBilling(t)
			user := "integ_grace_trial_" + tc.orgID[len(tc.orgID)-2:]
			setupBillingTest(t, pool, tc.orgID)
			mod := billing.NewModuleForTest(pool, stubRefReader{})
			if err := mod.Worker.HandleOrganizationCreated(t.Context(), encodeOrganizationCreatedEventFor(tc.orgID, user)); err != nil {
				t.Fatalf("provision: %v", err)
			}
			subID := getSubscriptionID(pool, tc.orgID)
			if _, err := pool.Exec(t.Context(),
				`UPDATE billing.subscriptions SET trial_end = now() + interval '2 days', period_end = now() + interval '2 days' WHERE id = $1`,
				subID); err != nil {
				t.Fatalf("move trial end: %v", err)
			}
			conversion := issueRenewal(t, pool, subID, tc.orgID)
			seedLinkWithStatus(t, pool, conversion, "cs_"+tc.orgID[len(tc.orgID)-4:], tc.link)
			end := endPeriod(t, pool, subID, "1 minute")

			runCheck(t, mod, subID, tc.orgID)
			g := readGraceState(t, pool, subID)
			if g.status != tc.want {
				t.Fatalf("want %s, got %q", tc.want, g.status)
			}
			if tc.want != "grace" {
				return
			}
			if g.graceUntil == nil || !near(*g.graceUntil, end) {
				t.Errorf("a trial's grace ends at trial_end, got %v", g.graceUntil)
			}
			// The processing payment holds it past grace_until.
			runCheck(t, mod, subID, tc.orgID)
			if got := readGraceState(t, pool, subID).status; got != "grace" {
				t.Errorf("held by the processing payment: want grace, got %q", got)
			}
		})
	}
}

// Grace ends unpaid at grace_until: the subscription expires as it would have at the
// period end, and records when, for the Resume.
func TestIntegration_Grace_EndsAtGraceUntil(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_end_user"
		orgID = "00000000-0000-0000-0000-000000009603"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, _ := endedWithRenewal(t, pool, orgID, user, "cs_9603", "1 minute")
	suspender := &stubOrgSuspender{}
	mod := billing.NewModuleForTestWithSuspender(pool, suspender)
	runCheck(t, mod, subID, orgID)
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = now() - interval '1 minute' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end grace: %v", err)
	}

	runCheck(t, mod, subID, orgID)
	g := readGraceState(t, pool, subID)
	if g.status != "expired" || g.graceUntil == nil || !near(*g.graceUntil, time.Now()) {
		t.Fatalf("want expired with grace_until at the end, got %q %v", g.status, g.graceUntil)
	}
	if got := invoiceStatus(t, pool, renewal); got != "failed" {
		t.Errorf("renewal: want failed, got %q", got)
	}
	if len(suspender.calls) != 1 || suspender.calls[0].reason != "subscription expired" {
		t.Errorf("want one expiry suspension, got %v", suspender.calls)
	}
}

// A processing payment holds grace past grace_until, but never past fourteen days after
// the period end.
func TestIntegration_Grace_ProcessingHoldsUntilTheLimit(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_hold_user"
		orgID = "00000000-0000-0000-0000-000000009604"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, _ := endedWithRenewal(t, pool, orgID, user, "cs_9604", "1 minute")
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	runCheck(t, mod, subID, orgID)
	if _, err := pool.Exec(t.Context(), `UPDATE billing.payment_links SET status = 'processing' WHERE external_id = 'cs_9604'`); err != nil {
		t.Fatalf("processing: %v", err)
	}

	endPeriod(t, pool, subID, "10 days")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = period_end + interval '7 days' WHERE id = $1`, subID); err != nil {
		t.Fatalf("grace until: %v", err)
	}
	runCheck(t, mod, subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Fatalf("day 10 with a processing payment: want grace, got %q", got)
	}

	endPeriod(t, pool, subID, "15 days")
	runCheck(t, mod, subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "expired" {
		t.Fatalf("day 15: want expired, got %q", got)
	}
	// The payment may still arrive: its link stays processing.
	if got := linkStatuses(t, pool, latestRenewal(t, pool, subID)); len(got) != 1 || got[0] != "processing" {
		t.Errorf("want the processing link kept, got %v", got)
	}
}

// latestRenewal returns subID's renewal invoice, whatever its status.
func latestRenewal(t *testing.T, pool *pgxpool.Pool, subID string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(t.Context(),
		`SELECT id FROM billing.invoices WHERE subscription_id = $1 AND kind = 'subscription' ORDER BY created_at DESC LIMIT 1`,
		subID).Scan(&id); err != nil {
		t.Fatalf("find renewal: %v", err)
	}
	return id
}

// Paying the renewal in grace rolls the period from the old end: the grace days are
// inside what it paid for.
func TestIntegration_Grace_RenewalPaidRollsFromTheOldEnd(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_paid_user"
		orgID = "00000000-0000-0000-0000-000000009605"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, end := endedWithRenewal(t, pool, orgID, user, "cs_9605", "3 days")
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)

	postPaidStripeWebhook(t, billing.NewWebhookModuleEngine(pool, user, orgID), "cs_9605")

	g := readGraceState(t, pool, subID)
	if g.status != "active" || g.graceUntil != nil || !near(g.periodEnd, end.AddDate(0, 1, 0)) {
		t.Errorf("want active from the old end + 1 month, got %q %v %v", g.status, g.periodEnd, g.graceUntil)
	}
	if got := invoiceStatus(t, pool, renewal); got != "paid" {
		t.Errorf("renewal: want paid, got %q", got)
	}
}

// A Resume after grace ended unpaid comes back shorter by the grace days used, once.
func TestIntegration_Grace_ResumeDeductsTheDaysUsed(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_resume_user"
		orgID = "00000000-0000-0000-0000-000000009606"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	if _, err := pool.Exec(t.Context(), `
		UPDATE billing.subscriptions
		SET status = 'expired', period_end = now() - interval '10 days', grace_until = now() - interval '7 days'
		WHERE id = $1`, subID); err != nil {
		t.Fatalf("expire out of grace: %v", err)
	}
	invID := seedInvoice(pool, subID, "USD", 900)

	mod := billing.NewModuleForTestWithSuspender(pool, &stubOrgSuspender{})
	if err := mod.Worker.HandleInvoiceMarkPaid(t.Context(),
		encodeEnvelope(t, events.RoutingKeyInvoiceMarkPaid, events.InvoiceMarkPaid{InvoiceID: invID})); err != nil {
		t.Fatalf("mark paid: %v", err)
	}
	g := readGraceState(t, pool, subID)
	if g.status != "active" || g.graceUntil != nil || !near(g.periodEnd, time.Now().AddDate(0, 1, 0).Add(-3*24*time.Hour)) {
		t.Errorf("want active for a month less 3 days, got %q %v %v", g.status, g.periodEnd, g.graceUntil)
	}
}

// A checkout completed unpaid marks its payment processing: Pay refuses a second
// checkout, the link stays listed, and the async outcome settles it.
func TestIntegration_Webhook_UnpaidCheckoutIsProcessing(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_user"
		orgID = "00000000-0000-0000-0000-000000009607"
		extID = "cs_9607"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, extID, "pending")
	engine := billing.NewWebhookModuleEngine(pool, user, orgID)

	postStripeEvent(t, engine, "checkout.session.completed", extID, "unpaid")
	if got := linkStatuses(t, pool, renewal); len(got) != 1 || got[0] != "processing" {
		t.Fatalf("want processing, got %v", got)
	}
	// A repeated report that it is still on its way changes nothing.
	postStripeEvent(t, engine, "checkout.session.completed", extID, "")
	if got := linkStatuses(t, pool, renewal); got[0] != "processing" {
		t.Fatalf("unknown status moved the link to %v", got)
	}

	api := billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{})
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/invoices/"+renewal+"/pay", ""))
	if w.Code != http.StatusConflict || !bodyContains(w, "PAYMENT_PROCESSING") {
		t.Errorf("pay: want 409 PAYMENT_PROCESSING, got %d: %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	api.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodGet, billingURL(orgID)+"/payment-links", ""))
	if !bodyContains(w, `"processing"`) {
		t.Errorf("payment links: want the processing link listed, got %s", w.Body)
	}

	postStripeEvent(t, engine, "checkout.session.async_payment_succeeded", extID, "paid")
	if got := invoiceStatus(t, pool, renewal); got != "paid" {
		t.Errorf("renewal: want paid, got %q", got)
	}
}

// A processing payment that fails in grace ends the hold at once, without a new
// round of reminders.
func TestIntegration_Grace_ProcessingFailureEndsTheHold(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_fail_user"
		orgID = "00000000-0000-0000-0000-000000009608"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, _ := endedWithRenewal(t, pool, orgID, user, "cs_9608", "1 minute")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.payment_links SET status = 'processing' WHERE external_id = 'cs_9608'`); err != nil {
		t.Fatalf("processing: %v", err)
	}
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	runCheck(t, mod, subID, orgID)
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = now() - interval '1 minute' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end grace: %v", err)
	}
	reminders := countOrgOutboxRows(t, pool, events.RoutingKeySubscriptionPaymentRemind, orgID)
	checks := countOrgOutboxRows(t, pool, events.RoutingKeySubscriptionCheck, orgID)
	failures := countOrgOutboxRows(t, pool, events.RoutingKeyInvoiceFailed, orgID)

	postStripeEvent(t, billing.NewWebhookModuleEngine(pool, user, orgID), "checkout.session.async_payment_failed", "cs_9608", "")

	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Errorf("a failed payment keeps grace until the check, got %q", got)
	}
	if got := countOrgOutboxRows(t, pool, events.RoutingKeySubscriptionPaymentRemind, orgID); got != reminders {
		t.Errorf("want no new reminder, got %d (was %d)", got, reminders)
	}
	if got := countOrgOutboxRows(t, pool, events.RoutingKeyInvoiceFailed, orgID); got != failures+1 {
		t.Errorf("want the failure still notified, got %d (was %d)", got, failures)
	}
	if got := countOrgOutboxRows(t, pool, events.RoutingKeySubscriptionCheck, orgID); got != checks+1 {
		t.Errorf("want a check queued, got %d (was %d)", got, checks)
	}
	runCheck(t, mod, subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "expired" {
		t.Errorf("after the check: want expired, got %q", got)
	}
}

// While a payment is processing, every owner action that voids or reissues a pending
// invoice waits for it.
func TestIntegration_Processing_RefusesActionsThatReissue(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_refuse_user"
		orgID = "00000000-0000-0000-0000-000000009609"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET plan = 'growth' WHERE id = $1`, subID); err != nil {
		t.Fatalf("set plan: %v", err)
	}
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9609", "processing")

	api := billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{})
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPatch, "/plan", `{"plan":"growth","cycle":"yearly","terms_agreed":true}`},
		{http.MethodPost, "/downgrade", `{"plan":"solo","cycle":"monthly"}`},
		{http.MethodPost, "/downgrade/undo", ``},
		{http.MethodPost, "/cancel", `{"reason":"other"}`},
		{http.MethodPost, "/addons", `{"addon_id":"extra-seat","quantity":1}`},
		{http.MethodDelete, "/addons/extra-seat", ``},
		{http.MethodPost, "/addons/extra-seat/undo", ``},
		{http.MethodPost, "/extend", `{"months":1}`},
	} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httpserver.JSONTestRequest(r.method, billingURL(orgID)+r.path, r.body))
		if w.Code != http.StatusUnprocessableEntity || !bodyContains(w, "PAYMENT_PROCESSING") {
			t.Errorf("%s %s: want 422 PAYMENT_PROCESSING, got %d: %s", r.method, r.path, w.Code, w.Body)
		}
	}
	if got := invoiceStatus(t, pool, renewal); got != "pending" {
		t.Errorf("renewal: want pending, got %q", got)
	}
}

// In grace, what adds to what the renewal pays for waits until it is paid. What
// reduces it still works: the pending renewal is reissued at the lower price.
func TestIntegration_Grace_GrowthLocked(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_locked_user"
		orgID = "00000000-0000-0000-0000-00000000960a"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET plan = 'growth' WHERE id = $1`, subID); err != nil {
		t.Fatalf("set plan: %v", err)
	}
	renewal := issueRenewal(t, pool, subID, orgID)
	endPeriod(t, pool, subID, "1 minute")
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Fatalf("want grace, got %q", got)
	}

	api := billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{})
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPatch, "/plan", `{"plan":"growth","cycle":"yearly","terms_agreed":true}`},
		{http.MethodPost, "/addons", `{"addon_id":"extra-seat","quantity":1}`},
		{http.MethodPost, "/extend", `{"months":1}`},
	} {
		useProviderTransport(t, http.StatusInternalServerError)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httpserver.JSONTestRequest(r.method, billingURL(orgID)+r.path, r.body))
		if w.Code != http.StatusUnprocessableEntity || !bodyContains(w, "GRACE_PAYMENT_REQUIRED") {
			t.Errorf("%s %s: want 422 GRACE_PAYMENT_REQUIRED, got %d: %s", r.method, r.path, w.Code, w.Body)
		}
	}

	useProviderTransport(t, http.StatusInternalServerError)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/downgrade", `{"plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("downgrade: want 200, got %d: %s", w.Code, w.Body)
	}
	if got := invoiceStatus(t, pool, renewal); got != "void" {
		t.Errorf("old renewal: want void, got %q", got)
	}
	if ids := pendingInvoiceIDs(t, pool, subID, "subscription"); len(ids) != 1 {
		t.Errorf("want the renewal reissued, got %v", ids)
	}
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Errorf("after the downgrade: want grace, got %q", got)
	}
}

// Cancelling in grace ends the subscription at once: its paid period is already over.
// Undone before the check, the renewal comes back to pay.
func TestIntegration_Grace_Cancel(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_cancel_user"
		orgID = "00000000-0000-0000-0000-00000000960b"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, _ := endedWithRenewal(t, pool, orgID, user, "cs_960b", "2 days")
	suspender := &stubOrgSuspender{}
	mod := billing.NewModuleForTestWithSuspender(pool, suspender)
	runCheck(t, mod, subID, orgID)
	api := billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{})
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+path, body))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: want 200, got %d: %s", path, w.Code, w.Body)
		}
		return w
	}

	post("/cancel", `{"reason":"other"}`)
	if ids := pendingInvoiceIDs(t, pool, subID, "subscription"); len(ids) != 0 {
		t.Fatalf("cancel: want the renewal voided, got %v", ids)
	}
	post("/cancel/undo", ``)
	if ids := pendingInvoiceIDs(t, pool, subID, "subscription"); len(ids) != 1 {
		t.Fatalf("undo: want the renewal issued again, got %v", ids)
	}

	// The answer still shows grace with the cancellation scheduled, and the check
	// that applies it is queued at once rather than left to the hourly reconcile.
	dueChecks := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(t.Context(), `
			SELECT count(*) FROM messaging.outbox
			WHERE routing_key = $1 AND payload->>'org_id' = $2 AND not_before <= now() + interval '5 seconds'`,
			events.RoutingKeySubscriptionCheck, orgID).Scan(&n); err != nil {
			t.Fatalf("count due checks: %v", err)
		}
		return n
	}
	checks := dueChecks()
	w := post("/cancel", `{"reason":"other"}`)
	var answer struct {
		Data struct {
			Status            string     `json:"status"`
			ScheduledCancelAt *time.Time `json:"scheduled_cancel_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode cancel answer: %v", err)
	}
	if answer.Data.Status != "grace" || answer.Data.ScheduledCancelAt == nil {
		t.Errorf("cancel answer: want grace with scheduled_cancel_at, got %+v", answer.Data)
	}
	if got := dueChecks(); got != checks+1 {
		t.Errorf("want the check queued at once, got %d due (was %d)", got, checks)
	}
	runCheck(t, mod, subID, orgID)
	g := readGraceState(t, pool, subID)
	if g.status != "cancelled" || g.graceUntil == nil || !near(*g.graceUntil, time.Now()) {
		t.Errorf("want cancelled now, with grace_until at the end, got %q %v", g.status, g.graceUntil)
	}
	if len(suspender.calls) != 1 || suspender.calls[0].reason != "subscription cancelled" {
		t.Errorf("want one cancellation suspension, got %v", suspender.calls)
	}
}

// The hourly reconcile re-sends the check for a grace that is due to end or has a
// cancellation scheduled, and leaves one a processing payment holds.
func TestIntegration_Reconcile_GraceDueToEnd(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_reconcile_user"
		orgID = "00000000-0000-0000-0000-00000000960c"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, _ := endedWithRenewal(t, pool, orgID, user, "cs_960c", "1 minute")
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	runCheck(t, mod, subID, orgID)

	reconcileChecks := func() int {
		t.Helper()
		before := countOrgOutboxRows(t, pool, events.RoutingKeySubscriptionCheck, orgID)
		mod.ReconcileOverdueSubscriptions(t.Context())
		return countOrgOutboxRows(t, pool, events.RoutingKeySubscriptionCheck, orgID) - before
	}
	if got := reconcileChecks(); got != 0 {
		t.Errorf("inside grace: want no check, got %d", got)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = now() - interval '1 minute' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end grace: %v", err)
	}
	if got := reconcileChecks(); got != 1 {
		t.Errorf("grace over: want one check, got %d", got)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE billing.payment_links SET status = 'processing' WHERE external_id = 'cs_960c'`); err != nil {
		t.Fatalf("processing: %v", err)
	}
	if got := reconcileChecks(); got != 0 {
		t.Errorf("held by a processing payment: want no check, got %d", got)
	}

	// A cancellation scheduled in grace applies at once, so the check is re-sent
	// whatever grace_until says.
	if _, err := pool.Exec(t.Context(), `UPDATE billing.payment_links SET status = 'pending' WHERE external_id = 'cs_960c'`); err != nil {
		t.Fatalf("pending: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `
		UPDATE billing.subscriptions SET grace_until = now() + interval '6 days', scheduled_cancel_at = now()
		WHERE id = $1`, subID); err != nil {
		t.Fatalf("schedule cancel: %v", err)
	}
	if got := reconcileChecks(); got != 1 {
		t.Errorf("cancel scheduled in grace: want one check, got %d", got)
	}
}

func postStripeEvent(t *testing.T, e http.Handler, eventType, externalID, paymentStatus string) {
	t.Helper()
	payload := `{"type":"` + eventType + `","data":{"object":{"id":"` + externalID + `","payment_status":"` + paymentStatus + `"}}}`
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/webhooks/stripe", payload))
	if w.Code != http.StatusOK {
		t.Fatalf("%s webhook: want 200, got %d: %s", eventType, w.Code, w.Body)
	}
}

func bodyContains(w *httptest.ResponseRecorder, s string) bool {
	return strings.Contains(w.Body.String(), s)
}

// graceRenewal provisions an active subscription on plan whose renewal is pending
// and whose period ended a minute ago, runs the check, and fails unless it is in grace.
func graceRenewal(t *testing.T, pool *pgxpool.Pool, orgID, user, plan string) (subID, renewal string, end time.Time) {
	t.Helper()
	subID = provisionActive(t, pool, orgID, user, "2 days")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET plan = $2 WHERE id = $1`, subID, plan); err != nil {
		t.Fatalf("set plan: %v", err)
	}
	renewal = issueRenewal(t, pool, subID, orgID)
	end = endPeriod(t, pool, subID, "1 minute")
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Fatalf("want grace, got %q", got)
	}
	return subID, renewal, end
}

// seedExtension inserts a pending one-month extension invoice for subID.
func seedExtension(t *testing.T, pool *pgxpool.Pool, subID string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO billing.invoices (subscription_id, amount_cents, currency, kind, extension_months)
		VALUES ($1, 900, 'USD', 'extension', 1) RETURNING id`, subID).Scan(&id); err != nil {
		t.Fatalf("seed extension: %v", err)
	}
	return id
}

func ageLinks(t *testing.T, pool *pgxpool.Pool, invoiceID, age string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(),
		`UPDATE billing.payment_links SET created_at = now() - $2::interval WHERE invoice_id = $1`, invoiceID, age); err != nil {
		t.Fatalf("age links: %v", err)
	}
}

// An extension paid in grace ends it as a paid renewal would: the months count from
// the old end, and the renewal it replaces is voided.
func TestIntegration_Grace_ExtensionPaidEndsGrace(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_ext_user"
		orgID = "00000000-0000-0000-0000-000000009631"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, end := graceRenewal(t, pool, orgID, user, "solo")
	ext := seedExtension(t, pool, subID)
	seedLinkWithStatus(t, pool, ext, "cs_9631", "pending")

	postPaidStripeWebhook(t, billing.NewWebhookModuleEngine(pool, user, orgID), "cs_9631")

	g := readGraceState(t, pool, subID)
	if g.status != "active" || g.graceUntil != nil || !near(g.periodEnd, end.AddDate(0, 1, 0)) {
		t.Errorf("want active a month from the old end, got %q %v %v", g.status, g.periodEnd, g.graceUntil)
	}
	if got := invoiceStatus(t, pool, renewal); got != "void" {
		t.Errorf("renewal: want void, got %q", got)
	}
}

// An operator's mark-paid of the renewal ends grace like a payment.
func TestIntegration_Grace_MarkPaid(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_markpaid_user"
		orgID = "00000000-0000-0000-0000-000000009632"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, end := graceRenewal(t, pool, orgID, user, "solo")

	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleInvoiceMarkPaid(t.Context(),
		encodeEnvelope(t, events.RoutingKeyInvoiceMarkPaid, events.InvoiceMarkPaid{InvoiceID: renewal})); err != nil {
		t.Fatalf("mark paid: %v", err)
	}
	g := readGraceState(t, pool, subID)
	if g.status != "active" || g.graceUntil != nil || !near(g.periodEnd, end.AddDate(0, 1, 0)) {
		t.Errorf("want active from the old end, got %q %v %v", g.status, g.periodEnd, g.graceUntil)
	}
}

// A renewal reissued in grace that a coupon covers in full settles at once: it is
// already due, and the auto-invoice ignores a subscription in grace.
func TestIntegration_Grace_CoveredRenewalSettlesAtOnce(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_covered_user"
		orgID = "00000000-0000-0000-0000-000000009633"
		code  = "GRACE_9633"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, end := graceRenewal(t, pool, orgID, user, "growth")
	seedCoupon(t, pool, code, couponSeedOpts{DiscountType: "percent", PercentOff: percentOff(100), Cadence: "once"})
	redeem(t, pool, user, orgID, code)

	useProviderTransport(t, http.StatusInternalServerError)
	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/downgrade", `{"plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("downgrade: want 200, got %d: %s", w.Code, w.Body)
	}
	g := readGraceState(t, pool, subID)
	if g.status != "active" || !near(g.periodEnd, end.AddDate(0, 1, 0)) {
		t.Errorf("want active from the old end, got %q %v", g.status, g.periodEnd)
	}
	if ids := pendingInvoiceIDs(t, pool, subID, "subscription"); len(ids) != 0 {
		t.Errorf("want nothing left to pay, got %v", ids)
	}
}

// A trial held in grace by its processing payment leaves the trial when that payment
// arrives: active, trial_end cleared, the period counted from the old end.
func TestIntegration_Grace_TrialPaymentArrives(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_trial_paid_user"
		orgID = "00000000-0000-0000-0000-000000009634"
	)
	setupBillingTest(t, pool, orgID)
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleOrganizationCreated(t.Context(), encodeOrganizationCreatedEventFor(orgID, user)); err != nil {
		t.Fatalf("provision: %v", err)
	}
	subID := getSubscriptionID(pool, orgID)
	if _, err := pool.Exec(t.Context(),
		`UPDATE billing.subscriptions SET trial_end = now() + interval '2 days', period_end = now() + interval '2 days' WHERE id = $1`,
		subID); err != nil {
		t.Fatalf("move trial end: %v", err)
	}
	conversion := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, conversion, "cs_9634", "processing")
	end := endPeriod(t, pool, subID, "1 minute")
	runCheck(t, mod, subID, orgID)

	postStripeEvent(t, billing.NewWebhookModuleEngine(pool, user, orgID), "checkout.session.async_payment_succeeded", "cs_9634", "paid")

	g := readGraceState(t, pool, subID)
	if g.status != "active" || g.trialEnd != nil || g.graceUntil != nil || !near(g.periodEnd, end.AddDate(0, 1, 0)) {
		t.Errorf("want active without trial_end from the old end, got %q %v %v %v", g.status, g.trialEnd, g.graceUntil, g.periodEnd)
	}
}

// The deduction on Resume is capped at fourteen days, however late the end was recorded.
func TestIntegration_Grace_ResumeDeductionCapped(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_cap_user"
		orgID = "00000000-0000-0000-0000-000000009635"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	if _, err := pool.Exec(t.Context(), `
		UPDATE billing.subscriptions
		SET status = 'expired', period_end = now() - interval '20 days', grace_until = now() - interval '1 day'
		WHERE id = $1`, subID); err != nil {
		t.Fatalf("expire out of grace: %v", err)
	}
	invID := seedInvoice(pool, subID, "USD", 900)
	mod := billing.NewModuleForTestWithSuspender(pool, &stubOrgSuspender{})
	if err := mod.Worker.HandleInvoiceMarkPaid(t.Context(),
		encodeEnvelope(t, events.RoutingKeyInvoiceMarkPaid, events.InvoiceMarkPaid{InvoiceID: invID})); err != nil {
		t.Fatalf("mark paid: %v", err)
	}
	if g := readGraceState(t, pool, subID); !near(g.periodEnd, time.Now().AddDate(0, 1, 0).Add(-14*24*time.Hour)) {
		t.Errorf("want a month less 14 days, got %v", g.periodEnd)
	}
}

// Activating a trial voids its conversion invoice, so it waits for a payment of it
// that is on its way.
func TestIntegration_Processing_RefusesActivate(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_activate_user"
		orgID = "00000000-0000-0000-0000-000000009636"
	)
	setupBillingTest(t, pool, orgID)
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleOrganizationCreated(t.Context(), encodeOrganizationCreatedEventFor(orgID, user)); err != nil {
		t.Fatalf("provision: %v", err)
	}
	subID := getSubscriptionID(pool, orgID)
	if _, err := pool.Exec(t.Context(),
		`UPDATE billing.subscriptions SET trial_end = now() + interval '2 days', period_end = now() + interval '2 days' WHERE id = $1`,
		subID); err != nil {
		t.Fatalf("move trial end: %v", err)
	}
	conversion := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, conversion, "cs_9636", "processing")

	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/activate", ``))
	if w.Code != http.StatusUnprocessableEntity || !bodyContains(w, "PAYMENT_PROCESSING") {
		t.Errorf("activate: want 422 PAYMENT_PROCESSING, got %d: %s", w.Code, w.Body)
	}
	if got := invoiceStatus(t, pool, conversion); got != "pending" {
		t.Errorf("conversion: want pending, got %q", got)
	}
}

// The auto-invoice finds a pending renewal with a payment on its way: that payment is
// the link it needs, so the delivery succeeds instead of retrying.
func TestIntegration_AutoInvoice_ProcessingRenewalIsDone(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_autoinvoice_user"
		orgID = "00000000-0000-0000-0000-000000009637"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9637", "processing")

	end, isTrial := getSubscriptionExpectedEnd(pool, subID)
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleSubscriptionAutoInvoice(t.Context(), encodeSubscriptionCheckEvent(subID, orgID, end, isTrial)); err != nil {
		t.Errorf("auto-invoice: want nil, got %v", err)
	}
	if got := linkStatuses(t, pool, renewal); len(got) != 1 {
		t.Errorf("want no second checkout, got %v", got)
	}
}

// A checkout that started processing while another was being created keeps the
// invoice: the new one is not recorded.
func TestIntegration_InsertPaymentLink_RefusedBesideProcessing(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_insert_user"
		orgID = "00000000-0000-0000-0000-000000009638"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9638", "processing")

	err := billing.NewModuleForTest(pool, stubRefReader{}).InsertPaymentLinkForTest(t.Context(), renewal, "cs_9638_b")
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("want no row, got %v", err)
	}
	ageLinks(t, pool, renewal, "15 days")
	if err := billing.NewModuleForTest(pool, stubRefReader{}).InsertPaymentLinkForTest(t.Context(), renewal, "cs_9638_c"); err != nil {
		t.Errorf("a processing payment past its count: want the checkout recorded, got %v", err)
	}
}

// One failed attempt leaves the checkout open: finished with a slower method, it is
// processing. The checkout's own failure closes it: a redelivered "completed" for it
// changes nothing.
func TestIntegration_Webhook_FailureThenCompleted(t *testing.T) {
	cases := []struct {
		name, orgID, failure, want string
	}{
		{"a failed attempt", "00000000-0000-0000-0000-000000009639", "payment_intent.payment_failed", "processing"},
		{"the checkout failed", "00000000-0000-0000-0000-00000000963a", "checkout.session.async_payment_failed", "expired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPoolBilling(t)
			user := "integ_failure_order_" + tc.orgID[len(tc.orgID)-2:]
			extID := "cs_" + tc.orgID[len(tc.orgID)-4:]
			setupBillingTest(t, pool, tc.orgID)
			subID := provisionActive(t, pool, tc.orgID, user, "2 days")
			renewal := issueRenewal(t, pool, subID, tc.orgID)
			seedLinkWithStatus(t, pool, renewal, extID, "pending")
			var linkID string
			pool.QueryRow(t.Context(), `SELECT id FROM billing.payment_links WHERE external_id = $1`, extID).Scan(&linkID)
			engine := billing.NewWebhookModuleEngine(pool, user, tc.orgID)

			payload := `{"type":"` + tc.failure + `","data":{"object":{"id":"` + extID + `"}}}`
			if tc.failure == "payment_intent.payment_failed" {
				payload = `{"type":"payment_intent.payment_failed","data":{"object":{"id":"pi_` + extID +
					`","metadata":{"invoice_id":"` + renewal + `","payment_link_id":"` + linkID + `"}}}}`
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, "/webhooks/stripe", payload))
			if w.Code != http.StatusOK {
				t.Fatalf("failure webhook: %d %s", w.Code, w.Body)
			}
			postStripeEvent(t, engine, "checkout.session.completed", extID, "unpaid")
			if got := linkStatuses(t, pool, renewal); len(got) != 1 || got[0] != tc.want {
				t.Errorf("want %s, got %v", tc.want, got)
			}
		})
	}
}

// The checkout's own failure after one already applied from an attempt only closes it.
func TestIntegration_Webhook_CheckoutFailureAfterAttemptFailure(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_failure_twice_user"
		orgID = "00000000-0000-0000-0000-00000000963b"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_963b", "failed")
	failures := countOrgOutboxRows(t, pool, events.RoutingKeyInvoiceFailed, orgID)

	postStripeEvent(t, billing.NewWebhookModuleEngine(pool, user, orgID), "checkout.session.async_payment_failed", "cs_963b", "")

	if got := linkStatuses(t, pool, renewal); got[0] != "expired" {
		t.Errorf("want the checkout closed, got %v", got)
	}
	if got := countOrgOutboxRows(t, pool, events.RoutingKeyInvoiceFailed, orgID); got != failures {
		t.Errorf("want the failure not applied twice, got %d (was %d)", got, failures)
	}
}

// A processing payment counts for fourteen days after its checkout was created: past
// that it blocks nothing and holds no grace.
func TestIntegration_Processing_StopsCountingAfterTheLimit(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_age_user"
		orgID = "00000000-0000-0000-0000-00000000963c"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_963c", "processing")
	endPeriod(t, pool, subID, "10 days")
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	runCheck(t, mod, subID, orgID)
	runCheck(t, mod, subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Fatalf("past grace_until with a counted processing payment: want grace, got %q", got)
	}

	ageLinks(t, pool, renewal, "15 days")
	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/downgrade/undo", ``))
	if bodyContains(w, "PAYMENT_PROCESSING") {
		t.Errorf("past the limit: want no PAYMENT_PROCESSING, got %d: %s", w.Code, w.Body)
	}
	runCheck(t, mod, subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "expired" {
		t.Errorf("past the limit: want expired, got %q", got)
	}
	if got := linkStatuses(t, pool, renewal); got[0] != "processing" {
		t.Errorf("want the link kept processing, got %v", got)
	}
}

// After an expiry, Resume waits while the payment of the renewal the expiry closed is
// still on its way: that payment brings the subscription back.
func TestIntegration_Processing_ResumeWaitsForALatePayment(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_resume_user"
		orgID = "00000000-0000-0000-0000-00000000963d"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_963d", "processing")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET status = 'expired', period_end = now() - interval '15 days' WHERE id = $1`, subID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE billing.invoices SET status = 'failed' WHERE id = $1`, renewal); err != nil {
		t.Fatalf("fail renewal: %v", err)
	}
	api := billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{})
	resume := func() *httptest.ResponseRecorder {
		useProviderTransport(t, http.StatusInternalServerError)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/resume", ``))
		return w
	}
	if w := resume(); w.Code != http.StatusUnprocessableEntity || !bodyContains(w, "PAYMENT_PROCESSING") {
		t.Fatalf("resume: want 422 PAYMENT_PROCESSING, got %d: %s", w.Code, w.Body)
	}

	// A Resume invoice issued before that payment began cannot be paid either.
	resumeInv := seedInvoice(pool, subID, "USD", 900)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/invoices/"+resumeInv+"/pay", ""))
	if w.Code != http.StatusConflict || !bodyContains(w, "PAYMENT_PROCESSING") {
		t.Errorf("pay: want 409 PAYMENT_PROCESSING, got %d: %s", w.Code, w.Body)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE billing.invoices SET status = 'void' WHERE id = $1`, resumeInv); err != nil {
		t.Fatalf("void resume invoice: %v", err)
	}

	ageLinks(t, pool, renewal, "15 days")
	if w := resume(); w.Code != http.StatusOK {
		t.Errorf("past the limit: want resume 200, got %d: %s", w.Code, w.Body)
	}
}

// Entering grace voids a pending add-on increase, even one whose payment is on its
// way: that payment would otherwise keep the renewal from being paid through grace.
func TestIntegration_Grace_VoidsAProcessingAddonIncrease(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_addon_user"
		orgID = "00000000-0000-0000-0000-00000000963e"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	var paying string
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO billing.invoices (subscription_id, amount_cents, currency, kind)
		VALUES ($1, 300, 'USD', 'addon_increase') RETURNING id`, subID).Scan(&paying); err != nil {
		t.Fatalf("seed addon increase: %v", err)
	}
	seedLinkWithStatus(t, pool, paying, "cs_963e", "processing")
	endPeriod(t, pool, subID, "1 minute")

	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Fatalf("want grace, got %q", got)
	}
	if got := invoiceStatus(t, pool, paying); got != "void" {
		t.Errorf("processing increase: want void, got %q", got)
	}
	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/invoices/"+renewal+"/pay", ""))
	if bodyContains(w, "PAYMENT_PROCESSING") {
		t.Errorf("pay the renewal in grace: want it open, got %d: %s", w.Code, w.Body)
	}
}

// A processing extension holds grace past grace_until like a processing renewal.
func TestIntegration_Grace_ProcessingExtensionHolds(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_ext_hold_user"
		orgID = "00000000-0000-0000-0000-00000000963f"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, _ := graceRenewal(t, pool, orgID, user, "solo")
	seedLinkWithStatus(t, pool, seedExtension(t, pool, subID), "cs_963f", "processing")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = now() - interval '1 minute' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end grace: %v", err)
	}
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Errorf("want grace held by the extension's payment, got %q", got)
	}
}

// A check later than the grace days still enters grace while a payment is processing,
// up to the processing limit.
func TestIntegration_Grace_LateCheckWithProcessingPayment(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_late_user"
		orgID = "00000000-0000-0000-0000-000000009640"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9640", "processing")
	endPeriod(t, pool, subID, "10 days")
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)
	if got := readGraceState(t, pool, subID).status; got != "grace" {
		t.Errorf("want grace, got %q", got)
	}
}

// A reminder queued for a renewal that a downgrade in grace has since reissued is
// about the reissued one.
func TestIntegration_Grace_ReminderFollowsTheReissuedRenewal(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_reminder_user"
		orgID = "00000000-0000-0000-0000-000000009641"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, _ := graceRenewal(t, pool, orgID, user, "growth")
	useProviderTransport(t, http.StatusInternalServerError)
	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/downgrade", `{"plan":"solo","cycle":"monthly"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("downgrade: %d %s", w.Code, w.Body)
	}
	reissued := pendingInvoiceIDs(t, pool, subID, "subscription")
	if len(reissued) != 1 || reissued[0] == renewal {
		t.Fatalf("want a reissued renewal, got %v", reissued)
	}

	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleSubscriptionPaymentRemind(t.Context(), encodeInvoiceFailedBody(t, orgID, renewal)); err != nil {
		t.Fatalf("remind: %v", err)
	}
	var forwarded string
	if err := pool.QueryRow(t.Context(), `
		SELECT payload->'data'->>'invoice_id' FROM messaging.outbox
		WHERE routing_key = $1 AND payload->>'org_id' = $2`,
		events.RoutingKeyInvoicePaymentReminder, orgID).Scan(&forwarded); err != nil {
		t.Fatalf("read forwarded reminder: %v", err)
	}
	if forwarded != reissued[0] {
		t.Errorf("want the reminder about %s, got %s", reissued[0], forwarded)
	}
}

// An operator's mark-paid or plan change queued while a payment is processing is not
// applied: the payment would then land on a closed invoice.
func TestIntegration_Processing_OperatorRequestsDropped(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_operator_user"
		orgID = "00000000-0000-0000-0000-000000009642"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9642", "processing")
	mod := billing.NewModuleForTest(pool, stubRefReader{})

	if err := mod.Worker.HandleInvoiceMarkPaid(t.Context(),
		encodeEnvelope(t, events.RoutingKeyInvoiceMarkPaid, events.InvoiceMarkPaid{InvoiceID: renewal})); err != nil {
		t.Fatalf("mark paid: %v", err)
	}
	if err := mod.Worker.HandleOperatorPlanChange(t.Context(), encodeEnvelope(t, events.RoutingKeyOperatorPlanChange,
		events.OperatorPlanChange{OrgID: orgID, Plan: "growth", Cycle: "monthly"})); err != nil {
		t.Fatalf("plan change: %v", err)
	}
	if got := invoiceStatus(t, pool, renewal); got != "pending" {
		t.Errorf("renewal: want pending, got %q", got)
	}
	var plan string
	pool.QueryRow(t.Context(), `SELECT plan FROM billing.subscriptions WHERE id = $1`, subID).Scan(&plan)
	if plan != "solo" {
		t.Errorf("plan: want solo kept, got %q", plan)
	}
}

// A lower plan asked through PATCH in grace is pointed at the downgrade flow, which
// works in grace, rather than told to pay first.
func TestIntegration_Grace_PatchToALowerPlan(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_patch_lower_user"
		orgID = "00000000-0000-0000-0000-000000009643"
	)
	setupBillingTest(t, pool, orgID)
	graceRenewal(t, pool, orgID, user, "growth")
	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPatch, billingURL(orgID)+"/plan", `{"plan":"solo","cycle":"monthly","terms_agreed":true}`))
	if w.Code != http.StatusUnprocessableEntity || !bodyContains(w, "PLAN_CHANGE_IS_DOWNGRADE") {
		t.Errorf("want 422 PLAN_CHANGE_IS_DOWNGRADE, got %d: %s", w.Code, w.Body)
	}
}

// An operator's plan change is an override: in grace it applies at once, where an
// owner's upgrade waits for the renewal to be paid, and the renewal is reissued at the
// new plan's price. The period and the grace window stay as they were.
func TestIntegration_Grace_OperatorPlanChangeApplies(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_operator_plan_user"
		orgID = "00000000-0000-0000-0000-000000009675"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, _ := graceRenewal(t, pool, orgID, user, "solo")
	before := readGraceState(t, pool, subID)

	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleOperatorPlanChange(t.Context(), encodeEnvelope(t, events.RoutingKeyOperatorPlanChange,
		events.OperatorPlanChange{OrgID: orgID, Plan: "growth", Cycle: "monthly"})); err != nil {
		t.Fatalf("plan change: %v", err)
	}

	after := readGraceState(t, pool, subID)
	if after.status != "grace" {
		t.Errorf("status: want grace, got %q", after.status)
	}
	if !after.periodEnd.Equal(before.periodEnd) || after.graceUntil == nil || !after.graceUntil.Equal(*before.graceUntil) {
		t.Errorf("period_end and grace_until must stay: got %v / %v, were %v / %v",
			after.periodEnd, after.graceUntil, before.periodEnd, before.graceUntil)
	}
	var plan string
	if err := pool.QueryRow(t.Context(), `SELECT plan FROM billing.subscriptions WHERE id = $1`, subID).Scan(&plan); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	if plan != "growth" {
		t.Errorf("plan: want growth at once, got %q", plan)
	}
	reissued := latestRenewal(t, pool, subID)
	if reissued == renewal || invoiceStatus(t, pool, renewal) != "void" || invoiceStatus(t, pool, reissued) != "pending" {
		t.Fatalf("want the old renewal void and a new pending one, got %s %s and %s %s",
			renewal, invoiceStatus(t, pool, renewal), reissued, invoiceStatus(t, pool, reissued))
	}
	var oldAmount, newAmount int64
	if err := pool.QueryRow(t.Context(), `SELECT
		(SELECT amount_cents FROM billing.invoices WHERE id = $1),
		(SELECT amount_cents FROM billing.invoices WHERE id = $2)`, renewal, reissued).Scan(&oldAmount, &newAmount); err != nil {
		t.Fatalf("read amounts: %v", err)
	}
	if newAmount <= oldAmount {
		t.Errorf("reissued renewal: want the higher plan's price, got %d (was %d)", newAmount, oldAmount)
	}
}

// A payment completed on a checkout opened before another payment of the subscription
// began processing can still close the processing invoice. That payment's failure,
// arriving after, changes only its link: no past_due, no failure notice.
func TestIntegration_Webhook_FailureOnAClosedInvoiceChangesOnlyTheLink(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_closed_failure_user"
		orgID = "00000000-0000-0000-0000-000000009651"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9651_r", "processing")
	ext := seedExtension(t, pool, subID)
	seedLinkWithStatus(t, pool, ext, "cs_9651_e", "pending")
	engine := billing.NewWebhookModuleEngine(pool, user, orgID)

	postPaidStripeWebhook(t, engine, "cs_9651_e")
	if got := invoiceStatus(t, pool, renewal); got != "void" {
		t.Fatalf("renewal: want void after the extension, got %q", got)
	}
	failures := countOrgOutboxRows(t, pool, events.RoutingKeyInvoiceFailed, orgID)

	postStripeEvent(t, engine, "checkout.session.async_payment_failed", "cs_9651_r", "")

	if got := readGraceState(t, pool, subID).status; got != "active" {
		t.Errorf("want active, got %q", got)
	}
	if got := countOrgOutboxRows(t, pool, events.RoutingKeyInvoiceFailed, orgID); got != failures {
		t.Errorf("want no failure notice for a closed invoice, got %d (was %d)", got, failures)
	}
	if got := linkStatuses(t, pool, renewal); got[0] != "expired" {
		t.Errorf("want the checkout closed, got %v", got)
	}
}

// One payment on its way per subscription: while one invoice's payment is
// processing, no other invoice of it can be paid.
func TestIntegration_Processing_PayRefusedForEveryInvoice(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_pay_all_user"
		orgID = "00000000-0000-0000-0000-000000009652"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9652", "processing")
	ext := seedExtension(t, pool, subID)

	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/invoices/"+ext+"/pay", ""))
	if w.Code != http.StatusConflict || !bodyContains(w, "PAYMENT_PROCESSING") {
		t.Errorf("pay another invoice: want 409 PAYMENT_PROCESSING, got %d: %s", w.Code, w.Body)
	}
}

// On an ended subscription whose closed renewal's payment is on its way, a plan or
// add-on change waits too: it would stop that payment bringing the subscription back.
func TestIntegration_Processing_EndedSubscriptionChangesWait(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_ended_changes_user"
		orgID = "00000000-0000-0000-0000-000000009653"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9653", "processing")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET status = 'expired', period_end = now() - interval '15 days' WHERE id = $1`, subID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE billing.invoices SET status = 'failed' WHERE id = $1`, renewal); err != nil {
		t.Fatalf("fail renewal: %v", err)
	}

	api := billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{})
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPatch, "/plan", `{"plan":"growth","cycle":"monthly","terms_agreed":true}`},
		{http.MethodPost, "/addons", `{"addon_id":"extra-seat","quantity":1}`},
	} {
		useProviderTransport(t, http.StatusInternalServerError)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httpserver.JSONTestRequest(r.method, billingURL(orgID)+r.path, r.body))
		if w.Code != http.StatusUnprocessableEntity || !bodyContains(w, "PAYMENT_PROCESSING") {
			t.Errorf("%s %s: want 422 PAYMENT_PROCESSING, got %d: %s", r.method, r.path, w.Code, w.Body)
		}
	}
}

// A subscription in grace whose organization is deleted records when its grace ended.
func TestIntegration_Grace_OrganizationDeleted(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_deleted_user"
		orgID = "00000000-0000-0000-0000-000000009654"
	)
	setupBillingTest(t, pool, orgID)
	subID, _, _ := graceRenewal(t, pool, orgID, user, "solo")
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleOrganizationDeleted(t.Context(), encodeEnvelope(t, events.RoutingKeyOrganizationDeleted,
		events.OrganizationDeleted{OrganizationID: orgID, DeletedAt: time.Now()})); err != nil {
		t.Fatalf("deleted: %v", err)
	}
	g := readGraceState(t, pool, subID)
	if g.status != "cancelled" || g.graceUntil == nil || !near(*g.graceUntil, time.Now()) {
		t.Errorf("want cancelled with grace_until at the deletion, got %q %v", g.status, g.graceUntil)
	}
}

// An operator's mark-paid of another invoice of the subscription waits too: an
// extension marked paid would void the renewal a processing payment lands on.
func TestIntegration_Processing_MarkPaidOfAnotherInvoiceDropped(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_markpaid_other_user"
		orgID = "00000000-0000-0000-0000-000000009661"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, renewal, "cs_9661", "processing")
	ext := seedExtension(t, pool, subID)

	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleInvoiceMarkPaid(t.Context(),
		encodeEnvelope(t, events.RoutingKeyInvoiceMarkPaid, events.InvoiceMarkPaid{InvoiceID: ext})); err != nil {
		t.Fatalf("mark paid: %v", err)
	}
	if got := invoiceStatus(t, pool, ext); got != "pending" {
		t.Errorf("extension: want pending, got %q", got)
	}
	if got := invoiceStatus(t, pool, renewal); got != "pending" {
		t.Errorf("renewal: want pending, got %q", got)
	}
}

// While any payment of the subscription is on its way, a reminder to pay the
// renewal would ask for a payment Pay refuses.
func TestIntegration_DunningNotice_AnotherPaymentProcessing(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_reminder_other_user"
		orgID = "00000000-0000-0000-0000-000000009662"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, _ := graceRenewal(t, pool, orgID, user, "solo")
	seedLinkWithStatus(t, pool, seedExtension(t, pool, subID), "cs_9662", "processing")

	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleSubscriptionPaymentRemind(t.Context(), encodeInvoiceFailedBody(t, orgID, renewal)); err != nil {
		t.Fatalf("remind: %v", err)
	}
	if got := countOrgOutboxRows(t, pool, events.RoutingKeyInvoicePaymentReminder, orgID); got != 0 {
		t.Errorf("want no reminder, got %d", got)
	}
}

// The auto-invoice issues the renewal while another payment of the subscription is
// processing; opening its checkout waits, and the delivery succeeds.
func TestIntegration_AutoInvoice_NewRenewalBesideAProcessingPayment(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_autoinvoice_new_user"
		orgID = "00000000-0000-0000-0000-000000009663"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	seedLinkWithStatus(t, pool, seedExtension(t, pool, subID), "cs_9663", "processing")

	end, isTrial := getSubscriptionExpectedEnd(pool, subID)
	mod := billing.NewModuleForTest(pool, stubRefReader{})
	if err := mod.Worker.HandleSubscriptionAutoInvoice(t.Context(), encodeSubscriptionCheckEvent(subID, orgID, end, isTrial)); err != nil {
		t.Errorf("auto-invoice: want nil, got %v", err)
	}
	ids := pendingInvoiceIDs(t, pool, subID, "subscription")
	if len(ids) != 1 {
		t.Fatalf("want the renewal issued, got %v", ids)
	}
	if got := linkStatuses(t, pool, ids[0]); len(got) != 0 {
		t.Errorf("want no checkout opened for it yet, got %v", got)
	}
}

// The checkout insert refuses while a payment of another invoice of the same
// subscription is processing.
func TestIntegration_InsertPaymentLink_RefusedBesideAnotherInvoiceProcessing(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_processing_insert_other_user"
		orgID = "00000000-0000-0000-0000-000000009664"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	renewal := issueRenewal(t, pool, subID, orgID)
	seedLinkWithStatus(t, pool, seedExtension(t, pool, subID), "cs_9664", "processing")

	err := billing.NewModuleForTest(pool, stubRefReader{}).InsertPaymentLinkForTest(t.Context(), renewal, "cs_9664_r")
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("want no row, got %v", err)
	}
}

// A processing payment can hold access past grace_until, never shorten it: the
// grace notice names the later date.
func TestIntegration_Grace_NoticeNeverShortensAccess(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_grace_notice_user"
		orgID = "00000000-0000-0000-0000-000000009671"
	)
	setupBillingTest(t, pool, orgID)
	subID := provisionActive(t, pool, orgID, user, "2 days")
	issueRenewal(t, pool, subID, orgID)
	ext := seedExtension(t, pool, subID)
	seedLinkWithStatus(t, pool, ext, "cs_9671", "processing")
	ageLinks(t, pool, ext, "10 days")
	end := endPeriod(t, pool, subID, "1 minute")
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)

	payloads := queuedPayloads(t, pool, events.RoutingKeySubscriptionGraceStarted, orgID)
	if len(payloads) != 1 {
		t.Fatalf("want one grace-started event, got %d", len(payloads))
	}
	started, _ := events.Decode[events.SubscriptionGraceStarted](payloads[0])
	if !near(started.AccessUntil, end.AddDate(0, 0, 7)) {
		t.Errorf("want access until grace_until (end+7d), got %v (end %v)", started.AccessUntil, end)
	}
}

// A renewal checkout completed with a slower method in the moment between its close
// here and at the provider is recorded as processing, and Resume waits for it.
func TestIntegration_Webhook_CheckoutCompletedJustAfterTheEnd(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_completed_after_end_user"
		orgID = "00000000-0000-0000-0000-000000009672"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, _ := graceRenewal(t, pool, orgID, user, "solo")
	seedLinkWithStatus(t, pool, renewal, "cs_9672", "pending")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = now() - interval '1 minute' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end grace: %v", err)
	}
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)
	if got := linkStatuses(t, pool, renewal); len(got) != 1 || got[0] != "expired" {
		t.Fatalf("after the end: want the checkout closed, got %v", got)
	}

	postStripeEvent(t, billing.NewWebhookModuleEngine(pool, user, orgID), "checkout.session.completed", "cs_9672", "unpaid")
	if got := linkStatuses(t, pool, renewal); got[0] != "processing" {
		t.Fatalf("want the late checkout processing, got %v", got)
	}
	useProviderTransport(t, http.StatusInternalServerError)
	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPost, billingURL(orgID)+"/resume", ``))
	if w.Code != http.StatusUnprocessableEntity || !bodyContains(w, "PAYMENT_PROCESSING") {
		t.Errorf("resume: want 422 PAYMENT_PROCESSING, got %d: %s", w.Code, w.Body)
	}
}

// A late checkout report is recorded as processing only when its payment would bring
// the subscription back: after a plan change on the ended subscription it would not
// (reactivating reads the current plan), so nothing waits for it.
func TestIntegration_Webhook_LateCheckoutAfterAPlanChange(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_late_checkout_changed_user"
		orgID = "00000000-0000-0000-0000-000000009673"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, _ := graceRenewal(t, pool, orgID, user, "solo")
	seedLinkWithStatus(t, pool, renewal, "cs_9673", "pending")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = now() - interval '1 minute' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end grace: %v", err)
	}
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)

	w := httptest.NewRecorder()
	billing.NewModuleEngineWithRealRLS(pool, user, orgID, stubRefReader{}).ServeHTTP(w,
		httpserver.JSONTestRequest(http.MethodPatch, billingURL(orgID)+"/plan", `{"plan":"growth","cycle":"monthly","terms_agreed":true}`))
	if w.Code != http.StatusOK {
		t.Fatalf("plan change on the ended subscription: want 200, got %d: %s", w.Code, w.Body)
	}

	postStripeEvent(t, billing.NewWebhookModuleEngine(pool, user, orgID), "checkout.session.completed", "cs_9673", "unpaid")
	if got := linkStatuses(t, pool, renewal); got[0] != "expired" {
		t.Errorf("want the checkout left closed, got %v", got)
	}
}

// A late checkout report is not recorded as processing for a deleted organization:
// its payment would not bring the subscription back.
func TestIntegration_Webhook_LateCheckoutForADeletedOrganization(t *testing.T) {
	pool := testPoolBilling(t)
	const (
		user  = "integ_late_checkout_deleted_user"
		orgID = "00000000-0000-0000-0000-000000009674"
	)
	setupBillingTest(t, pool, orgID)
	subID, renewal, _ := graceRenewal(t, pool, orgID, user, "solo")
	seedLinkWithStatus(t, pool, renewal, "cs_9674", "pending")
	if _, err := pool.Exec(t.Context(), `UPDATE billing.subscriptions SET grace_until = now() - interval '1 minute' WHERE id = $1`, subID); err != nil {
		t.Fatalf("end grace: %v", err)
	}
	runCheck(t, billing.NewModuleForTest(pool, stubRefReader{}), subID, orgID)

	postStripeEvent(t, billing.NewWebhookModuleEngineWithOrgReader(
		pool, user, orgID, &stubOrgSuspender{}, orgStatusReader{status: "deleted"}), "checkout.session.completed", "cs_9674", "unpaid")
	if got := linkStatuses(t, pool, renewal); got[0] != "expired" {
		t.Errorf("want the checkout left closed, got %v", got)
	}
}
