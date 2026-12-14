package query_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/studio/internal/query"
)

func gracePool(t *testing.T) *pgxpool.Pool {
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

// seedGraceSubscription inserts a subscription in grace for subjectID in currency,
// removed with everything below it when the test ends.
func seedGraceSubscription(t *testing.T, pool *pgxpool.Pool, subjectID, currency string) string {
	t.Helper()
	var sub string
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO billing.subscriptions (subject_type, subject_id, status, currency, period_end, grace_until)
		VALUES ('organization', $1, 'grace', $2, now() - interval '1 day', now() + interval '6 days')
		RETURNING id`, subjectID, currency).Scan(&sub); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM billing.payment_links WHERE invoice_id IN (SELECT id FROM billing.invoices WHERE subscription_id = $1)`, sub)
		pool.Exec(ctx, `DELETE FROM billing.invoices WHERE subscription_id = $1`, sub)
		pool.Exec(ctx, `DELETE FROM billing.subscriptions WHERE id = $1`, sub)
	})
	return sub
}

// An invoice whose payment is processing is not voided: the customer already paid.
func TestSupportVoidInvoice_RefusesProcessingPayment(t *testing.T) {
	pool := gracePool(t)
	ctx := t.Context()
	sub := seedGraceSubscription(t, pool, "0e1e0000-0000-0000-0000-0000000096e1", "USD")
	var inv string
	if err := pool.QueryRow(ctx, `
		INSERT INTO billing.invoices (subscription_id, amount_cents, currency) VALUES ($1, 900, 'USD') RETURNING id`,
		sub).Scan(&inv); err != nil {
		t.Fatalf("seed invoice: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO billing.payment_links (invoice_id, provider, currency, amount_cents, external_id, status)
		VALUES ($1, 'stripe', 'USD', 900, 'cs_96e1', 'processing')`, inv); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	err := query.SupportVoidInvoice(ctx, pool, inv)
	if err == nil || !strings.Contains(err.Error(), "processing") {
		t.Fatalf("want a processing refusal, got %v", err)
	}
	var status string
	pool.QueryRow(ctx, `SELECT status FROM billing.invoices WHERE id = $1`, inv).Scan(&status)
	if status != "pending" {
		t.Errorf("invoice: want pending, got %q", status)
	}
}

// A currency a subscription in grace still bills in cannot be deleted.
func TestDeleteRefCurrency_KeepsACurrencyInGrace(t *testing.T) {
	pool := gracePool(t)
	ctx := t.Context()
	const code = "ZG1"
	if _, err := pool.Exec(ctx, `INSERT INTO ref.currencies (code, name) VALUES ($1, 'Grace test')`, code); err != nil {
		t.Fatalf("seed currency: %v", err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM ref.currencies WHERE code = $1`, code) })
	seedGraceSubscription(t, pool, "0e1e0000-0000-0000-0000-0000000096e2", code)

	err := query.DeleteRefCurrency(ctx, pool, code)
	if err == nil || !strings.Contains(err.Error(), "used by 1 live subscription") {
		t.Errorf("want the currency kept, got %v", err)
	}
}

// seedProcessingInvoice adds a pending invoice to sub with a checkout whose payment
// is processing, created age ago.
func seedProcessingInvoice(t *testing.T, pool *pgxpool.Pool, sub, externalID, age string) string {
	t.Helper()
	var inv string
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO billing.invoices (subscription_id, amount_cents, currency) VALUES ($1, 900, 'USD') RETURNING id`,
		sub).Scan(&inv); err != nil {
		t.Fatalf("seed invoice: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO billing.payment_links (invoice_id, provider, currency, amount_cents, external_id, status, created_at)
		VALUES ($1, 'stripe', 'USD', 900, $2, 'processing', now() - $3::interval)`, inv, externalID, age); err != nil {
		t.Fatalf("seed link: %v", err)
	}
	return inv
}

// Mark paid and Change plan wait for a payment that is processing, as Void does.
// One whose checkout is older than the app counts a processing payment blocks nothing.
func TestSupport_RefusesWhilePaymentProcessing(t *testing.T) {
	pool := gracePool(t)
	ctx := t.Context()
	const org = "0e1e0000-0000-0000-0000-0000000096e3"
	sub := seedGraceSubscription(t, pool, org, "USD")
	if _, err := pool.Exec(ctx, `UPDATE billing.subscriptions SET plan = 'solo' WHERE id = $1`, sub); err != nil {
		t.Fatalf("set plan: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM messaging.outbox WHERE payload->>'org_id' = $1`, org)
	})
	inv := seedProcessingInvoice(t, pool, sub, "cs_96e3", "1 hour")

	if err := query.SupportMarkInvoicePaid(ctx, pool, inv); err == nil || !strings.Contains(err.Error(), "processing") {
		t.Errorf("mark paid: want a processing refusal, got %v", err)
	}
	if err := query.SupportChangePlan(ctx, pool, org, "growth", "monthly"); err == nil || !strings.Contains(err.Error(), "processing") {
		t.Errorf("change plan: want a processing refusal, got %v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE billing.payment_links SET created_at = now() - interval '15 days' WHERE invoice_id = $1`, inv); err != nil {
		t.Fatalf("age link: %v", err)
	}
	if err := query.SupportMarkInvoicePaid(ctx, pool, inv); err != nil {
		t.Errorf("mark paid past the limit: want it queued, got %v", err)
	}
	if err := query.SupportVoidInvoice(ctx, pool, inv); err != nil {
		t.Errorf("void past the limit: want it voided, got %v", err)
	}
}

// Marking another invoice of the subscription paid would apply effects that can
// close the invoice a processing payment lands on, so it waits too. On an ended
// subscription the late payment of its closed renewal holds a plan change.
func TestSupport_WaitsForAnyPaymentOfTheSubscription(t *testing.T) {
	pool := gracePool(t)
	ctx := t.Context()
	const org = "0e1e0000-0000-0000-0000-0000000096e4"
	sub := seedGraceSubscription(t, pool, org, "USD")
	if _, err := pool.Exec(ctx, `UPDATE billing.subscriptions SET plan = 'solo' WHERE id = $1`, sub); err != nil {
		t.Fatalf("set plan: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM messaging.outbox WHERE payload->>'org_id' = $1`, org)
	})
	seedProcessingInvoice(t, pool, sub, "cs_96e4", "1 hour")
	var ext string
	if err := pool.QueryRow(ctx, `
		INSERT INTO billing.invoices (subscription_id, amount_cents, currency, kind, extension_months)
		VALUES ($1, 900, 'USD', 'extension', 1) RETURNING id`, sub).Scan(&ext); err != nil {
		t.Fatalf("seed extension: %v", err)
	}
	if err := query.SupportMarkInvoicePaid(ctx, pool, ext); err == nil || !strings.Contains(err.Error(), "processing") {
		t.Errorf("mark another invoice paid: want a processing refusal, got %v", err)
	}
	if err := query.SupportVoidInvoice(ctx, pool, ext); err == nil || !strings.Contains(err.Error(), "processing") {
		t.Errorf("void another invoice: want a processing refusal, got %v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'expired', grace_until = now() WHERE id = $1`, sub); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE billing.invoices SET status = 'failed' WHERE subscription_id = $1`, sub); err != nil {
		t.Fatalf("fail invoices: %v", err)
	}
	if err := query.SupportChangePlan(ctx, pool, org, "growth", "monthly"); err == nil || !strings.Contains(err.Error(), "processing") {
		t.Errorf("change plan while the closed renewal's payment is on its way: want a processing refusal, got %v", err)
	}
}

// An organization on a plan retired from sale can be moved off it: billing
// prices the plan a subscription is on whatever its status.
func TestSupportChangePlan_MovesOffARetiredPlan(t *testing.T) {
	pool := gracePool(t)
	ctx := t.Context()
	const org = "0e1e0000-0000-0000-0000-0000000096e9"
	if _, err := pool.Exec(ctx, `
		INSERT INTO billing.plans (id, name, description, prices, sort_order, active)
		VALUES ('retired_s59', 'retired_s59', '', '{"USD":{"monthly":700,"yearly":7000}}', 99, false)`); err != nil {
		t.Fatalf("seed retired plan: %v", err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM billing.plans WHERE id = 'retired_s59'`) })
	sub := seedGraceSubscription(t, pool, org, "USD")
	if _, err := pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'active', grace_until = NULL, plan = 'retired_s59' WHERE id = $1`, sub); err != nil {
		t.Fatalf("move to retired plan: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM messaging.outbox WHERE payload->>'org_id' = $1`, org)
	})

	if err := query.SupportChangePlan(ctx, pool, org, "growth", "monthly"); err != nil {
		t.Errorf("change off a retired plan: want it queued, got %v", err)
	}
	if err := query.SupportChangePlan(ctx, pool, org, "retired_s59", "yearly"); err == nil || !strings.Contains(err.Error(), "not active") {
		t.Errorf("change onto a retired plan: want a not-active refusal, got %v", err)
	}
}
