package events

import "time"

const (
	RoutingKeySubscriptionActivated     = "billing.subscription.activated"
	RoutingKeySubscriptionCancelled     = "billing.subscription.cancelled"
	RoutingKeySubscriptionExpired       = "billing.subscription.expired"
	RoutingKeyInvoicePaid               = "billing.invoice.paid"
	RoutingKeyInvoiceFailed             = "billing.invoice.failed"
	RoutingKeySubscriptionCheck         = "billing.subscription.check"
	RoutingKeySubscriptionResumed       = "billing.subscription.resumed"
	RoutingKeySubscriptionExtended      = "billing.subscription.extended"
	RoutingKeySubscriptionRemind        = "billing.subscription.remind"
	RoutingKeySubscriptionAutoInvoice   = "billing.subscription.auto-invoice"
	RoutingKeyInvoiceCreated            = "billing.invoice.created"
	RoutingKeySubscriptionPaymentRemind = "billing.subscription.payment-remind"
	RoutingKeySubscriptionPaymentFinal  = "billing.subscription.payment-final"
	RoutingKeyTrialStarted              = "billing.subscription.trial-started"
	RoutingKeyUsageLimitWarning         = "billing.usage.limit-warning"
	RoutingKeySubscriptionGraceStarted  = "billing.subscription.grace-started"
)

// RoutingKeySubscriptionExpiringSoon
// The renewal reminder deliberately uses two keys. RoutingKeySubscriptionRemind
// is the scheduled check (a delayed outbox row due shortly before the period
// or trial ends) and only billing consumes it: the handler drops it when the
// subscription is no longer active/trialing or its end date moved, and
// otherwise publishes RoutingKeySubscriptionExpiringSoon, which notification
// sends. Billing's reminder queue binds RoutingKeySubscriptionRemind, so
// publishing the checked reminder under that key would feed the handler its
// own output on every relay tick; any other module binding it would receive
// unchecked, possibly stale reminders.
const RoutingKeySubscriptionExpiringSoon = "billing.subscription.expiring-soon"

// The day-3/day-7 dunning notices deliberately use two keys each, like the
// renewal reminder. RoutingKeySubscriptionPaymentRemind / -Final are the
// scheduled rows (delayed outbox rows written when a payment fails) and only
// billing consumes them: the handler drops a notice whose invoice is no
// longer pending, is not period-backing, or whose subscription has ended,
// and otherwise publishes RoutingKeyInvoicePaymentReminder /
// RoutingKeyInvoicePaymentFinalNotice, which notification sends.
const (
	RoutingKeyInvoicePaymentReminder    = "billing.invoice.payment-reminder"
	RoutingKeyInvoicePaymentFinalNotice = "billing.invoice.payment-final-notice"
)

// RoutingKeyPaymentLinkExpire asks billing to close a payment link's hosted
// checkout at its provider once the link was expired locally (its invoice
// voided, failed, or superseded by a new link), so the old checkout can no
// longer take money. Only billing consumes it; Studio enqueues it too when
// an operator voids an invoice.
const RoutingKeyPaymentLinkExpire = "billing.payment-link.expire"

// RoutingKeyInvoiceMarkPaid asks billing to apply an operator's "mark paid"
// from Studio exactly like a confirmed payment. Studio writes it straight to
// the outbox; only billing consumes it.
const RoutingKeyInvoiceMarkPaid = "billing.invoice.mark-paid"

// RoutingKeySubscriptionApplyScheduled applies a scheduled plan downgrade or
// add-on decrease at the boundary it was scheduled for (payload
// SubscriptionCheck, ExpectedEnd being that boundary). Delayed until then and
// checked on delivery; only billing consumes it.
const RoutingKeySubscriptionApplyScheduled = "billing.subscription.apply-scheduled"

// RoutingKeySubscriptionResumeCovered finishes a Resume whose reissued invoice
// a coupon now covers in full (payload SubscriptionCheck). It reactivates the
// subscription outside the transaction that reissued it, so the organization's
// suspension can be lifted once that reactivation commits. Only billing
// consumes it.
const RoutingKeySubscriptionResumeCovered = "billing.subscription.resume-covered"

// RoutingKeyOperatorTrialExtend and RoutingKeyOperatorPlanChange carry a
// Studio operator's trial extension and plan change to billing, which applies
// them through its own path: a trial extension moves the trial's end and
// reschedules renewal, and a plan change reprices what is pending exactly as
// an owner's would. Studio writes them straight to the outbox; only billing
// consumes them.
const (
	RoutingKeyOperatorTrialExtend = "billing.subscription.operator-trial-extend"
	RoutingKeyOperatorPlanChange  = "billing.subscription.operator-plan-change"
)

// OperatorTrialExtend sets a trialing organization's trial to end at TrialEnd.
// It carries the new end rather than a number of days, so a redelivery
// extends nothing twice.
type OperatorTrialExtend struct {
	OrgID    string    `json:"org_id"`
	TrialEnd time.Time `json:"trial_end"`
}

// OperatorPlanChange moves an organization's subscription to Plan and Cycle.
type OperatorPlanChange struct {
	OrgID string `json:"org_id"`
	Plan  string `json:"plan"`
	Cycle string `json:"cycle"`
}

type SubscriptionActivated struct {
	OrgID          string    `json:"org_id"`
	SubscriptionID string    `json:"subscription_id"`
	Plan           string    `json:"plan"`
	ActivatedAt    time.Time `json:"activated_at"`
}

// SubscriptionGraceStarted is published when a subscription's period ends with
// its renewal unpaid and it enters grace: access continues, at most until
// AccessUntil. PaymentProcessing is set when a payment that holds grace (the
// renewal's or an extension's) is on its way, which keeps access until
// AccessUntil unless that payment fails.
type SubscriptionGraceStarted struct {
	OrgID             string    `json:"org_id"`
	SubscriptionID    string    `json:"subscription_id"`
	Plan              string    `json:"plan"`
	AccessUntil       time.Time `json:"access_until"`
	PaymentProcessing bool      `json:"payment_processing"`
}

type SubscriptionCancelled struct {
	OrgID          string    `json:"org_id"`
	SubscriptionID string    `json:"subscription_id"`
	CancelledAt    time.Time `json:"cancelled_at"`
}

// SubscriptionExpired is published when a subscription's trial or paid
// period lapses unpaid (expireIfDue) — distinct from SubscriptionCancelled
// (an owner-initiated cancel, which stays active until period end): by the
// time this fires the organization has already been suspended.
type SubscriptionExpired struct {
	OrgID          string    `json:"org_id"`
	SubscriptionID string    `json:"subscription_id"`
	ExpiredAt      time.Time `json:"expired_at"`
}

type InvoicePaid struct {
	OrgID       string    `json:"org_id"`
	InvoiceID   string    `json:"invoice_id"`
	AmountCents int       `json:"amount_cents"`
	Currency    string    `json:"currency"`
	PaidAt      time.Time `json:"paid_at"`
}

// PaymentLinkExpire names one hosted checkout to close at its provider:
// Provider is "stripe" or "xendit", ExternalID the session or invoice ID the
// provider issued.
type PaymentLinkExpire struct {
	Provider   string `json:"provider"`
	ExternalID string `json:"external_id"`
}

// InvoiceMarkPaid is an operator's manual payment of one pending invoice.
type InvoiceMarkPaid struct {
	InvoiceID string `json:"invoice_id"`
}

type InvoiceFailed struct {
	OrgID     string    `json:"org_id"`
	InvoiceID string    `json:"invoice_id"`
	FailedAt  time.Time `json:"failed_at"`
}

type SubscriptionResumed struct {
	OrgID          string    `json:"org_id"`
	SubscriptionID string    `json:"subscription_id"`
	Plan           string    `json:"plan"`
	ResumedAt      time.Time `json:"resumed_at"`
}

type SubscriptionExtended struct {
	OrgID          string    `json:"org_id"`
	SubscriptionID string    `json:"subscription_id"`
	Plan           string    `json:"plan"`
	Months         int       `json:"months"`
	NewPeriodEnd   time.Time `json:"new_period_end"`
}

type InvoiceCreated struct {
	OrgID       string    `json:"org_id"`
	InvoiceID   string    `json:"invoice_id"`
	Plan        string    `json:"plan"`
	AmountCents int64     `json:"amount_cents"`
	Currency    string    `json:"currency"`
	DueAt       time.Time `json:"due_at"`
	// FromTrial is true when this invoice converts a trial to its first
	// paid period, rather than renewing an already-active subscription.
	FromTrial bool `json:"from_trial"`
}

type SubscriptionCheck struct {
	SubscriptionID string    `json:"subscription_id"`
	SubjectType    string    `json:"subject_type"`
	SubjectID      string    `json:"subject_id"`
	Plan           string    `json:"plan"`
	ExpectedEnd    time.Time `json:"expected_end"`
	// IsTrial is true when ExpectedEnd is a trial's end date rather than a
	// regular billing period's end date.
	IsTrial bool `json:"is_trial"`
}

// TrialStarted is published when a new organization's first-ever
// subscription is provisioned as a trial.
type TrialStarted struct {
	OrgID    string    `json:"org_id"`
	Plan     string    `json:"plan"`
	TrialEnd time.Time `json:"trial_end"`
}

// UsageLimitWarning is published the moment a metered feature's usage
// crosses 90% of its effective limit (plan + any attached addon delta) —
// fired once per crossing (checked against the pre-write value), not on
// every subsequent recordUsage call once already over the threshold.
type UsageLimitWarning struct {
	OrgID   string `json:"org_id"`
	Metric  string `json:"metric"`
	Current int64  `json:"current"`
	Limit   int    `json:"limit"`
}
