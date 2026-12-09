package query

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The app's billing outbox vocabulary (contracts/events in the API repo):
// rows Studio writes are relayed to the billing exchange and consumed by the
// billing worker like any event the app enqueues itself.
const (
	outboxExchangeBilling   = "billing.events"
	routingKeyMarkPaid      = "billing.invoice.mark-paid"
	routingKeyCheckoutClose = "billing.payment-link.expire"
	routingKeyTrialExtend   = "billing.subscription.operator-trial-extend"
	routingKeyPlanChange    = "billing.subscription.operator-plan-change"

	// processingLink is true, for a payment link aliased pl, while a customer's
	// payment of it is on its way and still counts, by the app's billing rule: a
	// processing payment stops counting 14 days after its checkout was created.
	processingLink = `(pl.status = 'processing' AND pl.created_at > now() - interval '14 days')`

	// paymentOnItsWay is true, for the subscription whose id is the query's $1,
	// while a customer's payment of it is on its way, by the app's billing rules:
	// a payment of one of its pending invoices is processing, or it has ended and
	// the payment of the renewal or activation its end closed is still processing
	// (that payment brings it back when it lands). The app takes no other payment
	// and makes no change that would close an invoice meanwhile.
	paymentOnItsWay = `(
		EXISTS (
			SELECT 1 FROM billing.payment_links pl
			JOIN billing.invoices i ON i.id = pl.invoice_id
			WHERE i.subscription_id = $1 AND i.status = 'pending' AND ` + processingLink + `)
		OR EXISTS (
			SELECT 1 FROM billing.payment_links pl
			JOIN billing.invoices i ON i.id = pl.invoice_id
			JOIN billing.subscriptions s ON s.id = i.subscription_id
			WHERE s.id = $1 AND s.status IN ('expired', 'cancelled')
			  AND i.status IN ('failed', 'void') AND i.kind IN ('subscription', 'activation')
			  AND ` + processingLink + `))`
)

type SupportUser struct {
	AuthSub    string
	FullName   string
	Email      string
	AvatarURL  string
	LastSeenAt *time.Time
}

type SupportOrganization struct {
	ID            string
	Name          string
	Slug          string
	Status        string
	Role          string
	Plan          string
	PlanName      string
	BillingStatus string
	TrialEnd      *time.Time
	PeriodEnd     *time.Time
	CustomRoles   []string
}

type SupportInvoice struct {
	ID          string
	AmountCents int64
	Currency    string
	Status      string
	CreatedAt   time.Time
	PaidAt      *time.Time
}

func SearchSupportUsers(ctx context.Context, pool *pgxpool.Pool, q string) ([]SupportUser, error) {
	rows, err := pool.Query(ctx, `
		SELECT auth_sub, COALESCE(full_name,''), COALESCE(email,''),
		       COALESCE(avatar_url,''), last_seen_at
		FROM account.users
		WHERE $1 = '' OR email ILIKE '%' || $1 || '%'
		   OR full_name ILIKE '%' || $1 || '%' OR auth_sub = $1
		ORDER BY last_seen_at DESC NULLS LAST
		LIMIT 20
	`, q)
	if err != nil {
		return nil, fmt.Errorf("query.SearchSupportUsers: %w", err)
	}
	defer rows.Close()

	var out []SupportUser
	for rows.Next() {
		var u SupportUser
		if err := rows.Scan(&u.AuthSub, &u.FullName, &u.Email, &u.AvatarURL, &u.LastSeenAt); err != nil {
			return nil, fmt.Errorf("query.SearchSupportUsers: scan: %w", err)
		}
		out = append(out, u)
	}
	return out, nil
}

func GetSupportUserOrganizations(ctx context.Context, pool *pgxpool.Pool, authSub string) ([]SupportOrganization, error) {
	rows, err := pool.Query(ctx, `
		SELECT
			t.id, t.name, t.slug, t.status,
			m.role,
			COALESCE(s.plan, '')        AS plan,
			COALESCE(p.name, '')        AS plan_name,
			COALESCE(s.status, '')      AS billing_status,
			s.trial_end,
			s.period_end,
			COALESCE((
				SELECT array_agg(DISTINCT r.name ORDER BY r.name)
				FROM organization.role_grants g
				JOIN organization.roles r ON r.organization_id = g.organization_id AND r.id = g.role_id
				WHERE g.organization_id = t.id AND g.auth_sub = $1
			), '{}') AS custom_roles
		FROM organization.organizations t
		JOIN organization.memberships m ON m.organization_id = t.id AND m.auth_sub = $1
		LEFT JOIN billing.subscriptions s ON s.subject_id = t.id::text
		LEFT JOIN billing.plans p ON p.id = s.plan
		WHERE t.status != 'deleted'
		ORDER BY m.joined_at DESC
	`, authSub)
	if err != nil {
		return nil, fmt.Errorf("query.GetSupportUserOrganizations: %w", err)
	}
	defer rows.Close()

	var out []SupportOrganization
	for rows.Next() {
		var o SupportOrganization
		if err := rows.Scan(
			&o.ID, &o.Name, &o.Slug, &o.Status,
			&o.Role, &o.Plan, &o.PlanName, &o.BillingStatus,
			&o.TrialEnd, &o.PeriodEnd, &o.CustomRoles,
		); err != nil {
			return nil, fmt.Errorf("query.GetSupportUserOrganizations: scan: %w", err)
		}
		out = append(out, o)
	}
	return out, nil
}

type SupportLoginEvent struct {
	IPAddress string
	UserAgent string
	CreatedAt time.Time
}

// ListSupportUserLoginEvents returns a user's most recent login events,
// newest first — same table the account API's own GET /me/sessions reads,
// queried directly since Studio has no API layer.
func ListSupportUserLoginEvents(ctx context.Context, pool *pgxpool.Pool, authSub string, limit int) ([]SupportLoginEvent, error) {
	rows, err := pool.Query(ctx, `
		SELECT ip_address, user_agent, created_at
		FROM account.login_events
		WHERE auth_sub = $1
		ORDER BY created_at DESC
		LIMIT $2
	`, authSub, limit)
	if err != nil {
		return nil, fmt.Errorf("query.ListSupportUserLoginEvents: %w", err)
	}
	defer rows.Close()

	var out []SupportLoginEvent
	for rows.Next() {
		var e SupportLoginEvent
		if err := rows.Scan(&e.IPAddress, &e.UserAgent, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("query.ListSupportUserLoginEvents: scan: %w", err)
		}
		out = append(out, e)
	}
	return out, nil
}

func ListSupportOrganizationInvoices(ctx context.Context, pool *pgxpool.Pool, organizationID string) ([]SupportInvoice, error) {
	rows, err := pool.Query(ctx, `
		SELECT i.id, i.amount_cents, i.currency, i.status, i.created_at, i.paid_at
		FROM billing.invoices i
		JOIN billing.subscriptions s ON s.id = i.subscription_id
		WHERE s.subject_id = $1
		ORDER BY i.created_at DESC
		LIMIT 10
	`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("query.ListSupportOrganizationInvoices: %w", err)
	}
	defer rows.Close()

	var out []SupportInvoice
	for rows.Next() {
		var inv SupportInvoice
		if err := rows.Scan(&inv.ID, &inv.AmountCents, &inv.Currency, &inv.Status, &inv.CreatedAt, &inv.PaidAt); err != nil {
			return nil, fmt.Errorf("query.ListSupportOrganizationInvoices: scan: %w", err)
		}
		out = append(out, inv)
	}
	return out, nil
}

// SupportExtendTrial asks the app's billing worker to move a trialing
// subscription's trial end by days. Billing moves the period with it and
// reschedules the conversion invoice, its reminder and the expiry check, which
// all key on the end. The new end is computed here, so a redelivered request
// extends nothing twice.
func SupportExtendTrial(ctx context.Context, pool *pgxpool.Pool, organizationID string, days int) error {
	tag, err := pool.Exec(ctx, `
		WITH target AS (
			SELECT gen_random_uuid() AS id, s.subject_id,
			       s.trial_end + make_interval(days => $2) AS trial_end
			FROM billing.subscriptions s
			WHERE s.subject_id = $1 AND s.status = 'trialing' AND s.trial_end IS NOT NULL
		)
		INSERT INTO messaging.outbox (id, exchange, routing_key, payload)
		SELECT t.id, $3::text, $4::text,
		       jsonb_build_object('id', t.id, 'type', $4::text, 'source', 'studio', 'time', now(),
		                          'org_id', t.subject_id,
		                          'data', jsonb_build_object('org_id', t.subject_id, 'trial_end', t.trial_end))
		FROM target t
	`, organizationID, days, outboxExchangeBilling, routingKeyTrialExtend)
	if err != nil {
		return fmt.Errorf("query.SupportExtendTrial: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("no trialing subscription found for organization %s", organizationID)
	}
	return nil
}

// SupportActivateSubscription marks a trialing or past_due subscription
// active for its current period. A cancelled one is left out: it only exists
// once its period has ended and the organization is suspended, so it comes
// back through the customer's own Resume and payment.
func SupportActivateSubscription(ctx context.Context, pool *pgxpool.Pool, organizationID string) error {
	tag, err := pool.Exec(ctx, `
		UPDATE billing.subscriptions
		SET status = 'active', trial_end = NULL
		WHERE subject_id = $1 AND status IN ('trialing', 'past_due')
	`, organizationID)
	if err != nil {
		return fmt.Errorf("query.SupportActivateSubscription: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("no subscription eligible for activation found for organization %s", organizationID)
	}
	return nil
}

// SupportChangePlan asks the app's billing worker to change an organization's
// plan through the same path an owner's change takes, so pending invoices are
// repriced and renewal follows a moved end. Billing applies it moments later.
//
// The worker cannot answer back: a change it refuses is only logged there. So
// the refusals that depend on state Studio can read are checked here first,
// with billing's own rules: both plans must be active (billing prices the
// change from each), a cancelled subscription is resumed by its owner first,
// a scheduled downgrade whose renewal is already paid cannot be replaced
// until it applies, and nothing pending is voided and reissued while a
// customer's payment of it is processing. A change of state between this read
// and the worker's apply still ends in the worker's log.
func SupportChangePlan(ctx context.Context, pool *pgxpool.Pool, organizationID, plan, cycle string) error {
	var targetActive bool
	err := pool.QueryRow(ctx, `SELECT active FROM billing.plans WHERE id = $1`, plan).Scan(&targetActive)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("plan %q does not exist", plan)
	}
	if err != nil {
		return fmt.Errorf("query.SupportChangePlan: %w", err)
	}
	if !targetActive {
		return fmt.Errorf("plan %q is not active; billing only changes to an active plan", plan)
	}

	var (
		subscriptionID, status, currentPlan string
		currentPlanActive                   bool
		scheduledFrom                       *time.Time
		scheduleLocked                      bool
	)
	err = pool.QueryRow(ctx, `
		SELECT s.id::text,
		       s.status,
		       s.plan,
		       p.active,
		       s.scheduled_effective_at,
		       COALESCE(s.period_end > s.scheduled_effective_at, false) AS schedule_locked
		FROM billing.subscriptions s
		JOIN billing.plans p ON p.id = s.plan
		WHERE s.subject_id = $1
	`, organizationID).Scan(&subscriptionID, &status, &currentPlan, &currentPlanActive, &scheduledFrom, &scheduleLocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no subscription found for organization %s", organizationID)
	}
	if err != nil {
		return fmt.Errorf("query.SupportChangePlan: %w", err)
	}
	processing, err := subscriptionPaymentOnItsWay(ctx, pool, subscriptionID)
	if err != nil {
		return fmt.Errorf("query.SupportChangePlan: %w", err)
	}
	switch {
	case !currentPlanActive:
		return fmt.Errorf("the organization's current plan %q is not active; billing cannot price a change from it", currentPlan)
	case status == "cancelled":
		return fmt.Errorf("the subscription is cancelled; the owner resumes it before its plan can change")
	case scheduleLocked && scheduledFrom != nil:
		return fmt.Errorf("a scheduled change is already paid for and takes effect on %s; change the plan after that",
			scheduledFrom.UTC().Format("2006-01-02"))
	case processing:
		return fmt.Errorf("a payment of the subscription is processing; change the plan once it settles or fails")
	}

	tag, err := pool.Exec(ctx, `
		WITH target AS (
			SELECT gen_random_uuid() AS id, s.subject_id
			FROM billing.subscriptions s
			WHERE s.subject_id = $1
		)
		INSERT INTO messaging.outbox (id, exchange, routing_key, payload)
		SELECT t.id, $4::text, $5::text,
		       jsonb_build_object('id', t.id, 'type', $5::text, 'source', 'studio', 'time', now(),
		                          'org_id', t.subject_id,
		                          'data', jsonb_build_object('org_id', t.subject_id, 'plan', $2::text, 'cycle', $3::text))
		FROM target t
	`, organizationID, plan, cycle, outboxExchangeBilling, routingKeyPlanChange)
	if err != nil {
		return fmt.Errorf("query.SupportChangePlan: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("no subscription found for organization %s", organizationID)
	}
	return nil
}

type AtRiskInvoice struct {
	InvoiceID        string
	OrganizationID   string
	OrganizationName string
	OrganizationSlug string
	AmountCents      int64
	Currency         string
	Status           string
	CreatedAt        time.Time
	DaysPending      int
}

func GetAtRiskInvoices(ctx context.Context, pool *pgxpool.Pool) ([]AtRiskInvoice, error) {
	rows, err := pool.Query(ctx, `
		SELECT i.id,
		       t.id::text AS organization_id, t.name AS organization_name, t.slug AS organization_slug,
		       i.amount_cents, i.currency, i.status, i.created_at,
		       EXTRACT(DAY FROM now() - i.created_at)::int AS days_pending
		FROM billing.invoices i
		JOIN billing.subscriptions s ON s.id = i.subscription_id
		JOIN organization.organizations t ON t.id::text = s.subject_id
		WHERE i.status IN ('pending', 'failed')
		  AND (i.status = 'failed' OR i.created_at < now() - INTERVAL '7 days')
		ORDER BY i.status DESC, i.created_at ASC
		LIMIT 200
	`)
	if err != nil {
		return nil, fmt.Errorf("query.GetAtRiskInvoices: %w", err)
	}
	defer rows.Close()

	var out []AtRiskInvoice
	for rows.Next() {
		var inv AtRiskInvoice
		if err := rows.Scan(
			&inv.InvoiceID,
			&inv.OrganizationID, &inv.OrganizationName, &inv.OrganizationSlug,
			&inv.AmountCents, &inv.Currency, &inv.Status, &inv.CreatedAt,
			&inv.DaysPending,
		); err != nil {
			return nil, fmt.Errorf("query.GetAtRiskInvoices: scan: %w", err)
		}
		out = append(out, inv)
	}
	return out, nil
}

// SupportMarkInvoicePaid hands an operator's "mark paid" to the app's
// billing worker, which applies it exactly like a confirmed payment: the
// invoice turns paid, the subscription renews or reactivates, a billing
// suspension lifts and the next renewal is scheduled. Studio only writes the
// outbox row for a still-pending invoice; the invoice changes once the
// worker has run. It is refused while a payment of the subscription is on its
// way: that payment would then arrive for a paid invoice, or this one's effects
// would close the invoice it lands on.
func SupportMarkInvoicePaid(ctx context.Context, pool *pgxpool.Pool, invoiceID string) error {
	var subscriptionID string
	err := pool.QueryRow(ctx, `SELECT subscription_id::text FROM billing.invoices WHERE id = $1`, invoiceID).Scan(&subscriptionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("invoice %s not found or not in pending status", invoiceID)
	}
	if err != nil {
		return fmt.Errorf("query.SupportMarkInvoicePaid: %w", err)
	}
	processing, err := subscriptionPaymentOnItsWay(ctx, pool, subscriptionID)
	if err != nil {
		return fmt.Errorf("query.SupportMarkInvoicePaid: %w", err)
	}
	if processing {
		return fmt.Errorf("a payment of this subscription is processing; mark the invoice paid once it settles or fails")
	}
	tag, err := pool.Exec(ctx, `
		WITH target AS (
			SELECT gen_random_uuid() AS id, i.id AS invoice_id, s.subject_id
			FROM billing.invoices i
			JOIN billing.subscriptions s ON s.id = i.subscription_id
			WHERE i.id = $1 AND i.status = 'pending'
		)
		INSERT INTO messaging.outbox (id, exchange, routing_key, payload)
		SELECT t.id, $2::text, $3::text,
		       jsonb_build_object('id', t.id, 'type', $3::text, 'source', 'studio', 'time', now(),
		                          'org_id', t.subject_id, 'data', jsonb_build_object('invoice_id', t.invoice_id))
		FROM target t
	`, invoiceID, outboxExchangeBilling, routingKeyMarkPaid)
	if err != nil {
		return fmt.Errorf("query.SupportMarkInvoicePaid: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("invoice %s not found or not in pending status", invoiceID)
	}
	return nil
}

// SupportVoidInvoice voids a pending invoice, expires its open payment links
// and queues closing each link's checkout at its provider (the app's billing
// worker calls Stripe/Xendit), all in one transaction — a voided invoice must
// not stay payable on a checkout the provider still has open. It is refused while
// a payment of the subscription is on its way, as the app refuses any change that
// closes an invoice meanwhile.
func SupportVoidInvoice(ctx context.Context, pool *pgxpool.Pool, invoiceID string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The app moves a payment link under its subscription's row lock, so taking it
	// first means a payment that starts processing is either seen here or waits.
	var lockedSubscription string
	err = tx.QueryRow(ctx, `
		SELECT s.id::text FROM billing.subscriptions s
		JOIN billing.invoices i ON i.subscription_id = s.id
		WHERE i.id = $1
		FOR UPDATE OF s`, invoiceID).Scan(&lockedSubscription)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("invoice %s not found or not in pending status", invoiceID)
	}
	if err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: lock subscription: %w", err)
	}
	processing, err := subscriptionPaymentOnItsWay(ctx, tx, lockedSubscription)
	if err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: %w", err)
	}
	if processing {
		return fmt.Errorf("a payment of this subscription is processing; void the invoice once it settles or fails")
	}

	var orgID, subscriptionID string
	err = tx.QueryRow(ctx, `
		UPDATE billing.invoices i
		SET status = 'void', updated_at = now()
		FROM billing.subscriptions s
		WHERE i.id = $1 AND i.status = 'pending' AND s.id = i.subscription_id
		RETURNING s.subject_id, s.id::text
	`, invoiceID).Scan(&orgID, &subscriptionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("invoice %s not found or not in pending status", invoiceID)
	}
	if err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: %w", err)
	}
	// An add-on increase gated on this invoice no longer waits for anything, as
	// when the app voids it.
	if _, err := tx.Exec(ctx, `
		UPDATE billing.subscription_addons
		SET pending_quantity = NULL, pending_invoice_id = NULL
		WHERE pending_invoice_id = $1
	`, invoiceID); err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: clear pending add-on: %w", err)
	}
	// A voided invoice used no coupon application, so its discount lines give
	// theirs back, as the app's own void does. The app names a discount line
	// "Discount: <coupon code>".
	if _, err := tx.Exec(ctx, `
		UPDATE billing.coupon_redemptions cr
		SET applied_count = GREATEST(cr.applied_count - used.invoices, 0)
		FROM (
			SELECT li.description, COUNT(*) AS invoices
			FROM billing.invoice_line_items li
			WHERE li.invoice_id = $1 AND li.total_cents < 0
			GROUP BY li.description
		) used
		WHERE cr.subscription_id = $2::uuid AND used.description = 'Discount: ' || cr.coupon_id
	`, invoiceID, subscriptionID); err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: release coupon application: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		WITH closed AS (
			UPDATE billing.payment_links SET status = 'expired'
			WHERE invoice_id = $1 AND status IN ('pending', 'failed')
			RETURNING provider, external_id
		), rows AS (
			SELECT gen_random_uuid() AS id, provider, external_id
			FROM closed
			WHERE external_id IS NOT NULL AND external_id <> ''
		)
		INSERT INTO messaging.outbox (id, exchange, routing_key, payload)
		SELECT r.id, $3::text, $4::text,
		       jsonb_build_object('id', r.id, 'type', $4::text, 'source', 'studio', 'time', now(),
		                          'org_id', $2::text,
		                          'data', jsonb_build_object('provider', r.provider, 'external_id', r.external_id))
		FROM rows r
	`, invoiceID, orgID, outboxExchangeBilling, routingKeyCheckoutClose); err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: close payment links: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("query.SupportVoidInvoice: %w", err)
	}
	return nil
}

// PaymentToReview is money a provider took that settled nothing: a payment on
// an invoice already void, failed or paid. The app records it as unapplied and
// applies nothing, since there is no refund path; an operator refunds it at
// the provider and then marks it refunded.
type PaymentToReview struct {
	PaymentID        string
	InvoiceID        string
	InvoiceStatus    string
	OrganizationID   string
	OrganizationName string
	OrganizationSlug string
	AmountCents      int64
	Currency         string
	Provider         string
	ExternalID       string
	PaidAt           time.Time
}

func GetPaymentsToReview(ctx context.Context, pool *pgxpool.Pool) ([]PaymentToReview, error) {
	rows, err := pool.Query(ctx, `
		SELECT p.id::text, i.id::text, i.status,
		       s.subject_id, COALESCE(t.name, ''), COALESCE(t.slug, ''),
		       p.amount_cents, p.currency, p.provider, COALESCE(p.external_id, ''), p.paid_at
		FROM billing.payments p
		JOIN billing.invoices i ON i.id = p.invoice_id
		JOIN billing.subscriptions s ON s.id = i.subscription_id
		LEFT JOIN organization.organizations t ON t.id::text = s.subject_id
		WHERE p.status = 'completed' AND p.unapplied
		ORDER BY p.paid_at DESC
		LIMIT 200
	`)
	if err != nil {
		return nil, fmt.Errorf("query.GetPaymentsToReview: %w", err)
	}
	defer rows.Close()

	var out []PaymentToReview
	for rows.Next() {
		var p PaymentToReview
		if err := rows.Scan(
			&p.PaymentID, &p.InvoiceID, &p.InvoiceStatus,
			&p.OrganizationID, &p.OrganizationName, &p.OrganizationSlug,
			&p.AmountCents, &p.Currency, &p.Provider, &p.ExternalID, &p.PaidAt,
		); err != nil {
			return nil, fmt.Errorf("query.GetPaymentsToReview: scan: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query.GetPaymentsToReview: %w", err)
	}
	return out, nil
}

// SupportMarkPaymentRefunded records that an operator returned a payment at
// its provider. Only an unapplied payment still listed for review can be marked.
func SupportMarkPaymentRefunded(ctx context.Context, pool *pgxpool.Pool, paymentID string) error {
	tag, err := pool.Exec(ctx, `
		UPDATE billing.payments
		SET status = 'refunded'
		WHERE id = $1 AND status = 'completed' AND unapplied
	`, paymentID)
	if err != nil {
		return fmt.Errorf("query.SupportMarkPaymentRefunded: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("payment %s not found or not waiting for review", paymentID)
	}
	return nil
}

// subscriptionPaymentOnItsWay reports paymentOnItsWay for subscriptionID.
func subscriptionPaymentOnItsWay(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, subscriptionID string) (bool, error) {
	var processing bool
	err := q.QueryRow(ctx, `SELECT `+paymentOnItsWay, subscriptionID).Scan(&processing)
	return processing, err
}
