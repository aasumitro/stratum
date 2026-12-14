package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/platform/apperr"
	"github.com/aasumitro/stratum/internal/platform/db"
)

// maxRunwayMonths caps prepaid future runway, not subscription lifetime: at
// any point in time, period_end may never sit more than this many calendar
// months ahead of now. A subscription may be renewed indefinitely — each
// extension just isn't allowed to push period_end past the 24-month horizon
// measured from the moment of that extension. Extensions that would exceed
// it are rejected outright rather than silently clamped, so the owner always
// knows exactly how much runway an extension purchase bought.
const maxRunwayMonths = 24

// maxExtendableMonths answers "how many more months, if any, can this
// subscription be extended by right now" — the single place that computes
// this, so extendSubscription's reject-if-exceeds check and the
// frontend-facing max_extendable_months field on the subscription GET
// response can never disagree. A bounded loop over n = 0..maxRunwayMonths
// (not a closed-form calculation): AddDate's calendar-month semantics
// (28/30/31-day months) aren't cleanly invertible into a formula, and the
// bound is tiny enough that a loop is simpler and provably correct.
//
// Both sides of the comparison go through AddDate (calendar arithmetic), not
// a fixed-duration Add: comparing a fixed 24*30-ish-day duration against
// calendar-month increments drifts by a day whenever a leap day falls inside
// the window, which previously undercounted the allowance by a full month
// for anyone whose 24-month horizon crossed a Feb 29. Using AddDate on both
// sides keeps them exactly in step regardless of leap years.
//
// Compared at day granularity, not exact timestamps: period_end's
// time-of-day drifts away from now's whenever a plan change reprorates the
// period (changePlanWithMetadata anchors the new period to time.Now() of the
// change). A few hours of drift shouldn't cost the owner a whole month of
// extendable runway — only full elapsed days should.
func maxExtendableMonths(periodEnd, now time.Time) int {
	maxAllowedEnd := truncateToDay(now.AddDate(0, maxRunwayMonths, 0))
	for n := maxRunwayMonths; n >= 0; n-- {
		if !truncateToDay(periodEnd.AddDate(0, n, 0)).After(maxAllowedEnd) {
			return n
		}
	}
	return 0
}

func truncateToDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// periodMonths returns the whole number of calendar months periodStart to
// periodEnd most closely spans — nearest, not floor. Ordinary calendar
// variance (28/30/31-day months) means a period landing near, but not
// exactly on, a whole-month boundary is still that month: a subscription's
// single-cycle period is frequently a few days off an exact AddDate
// boundary (e.g. a 30-day test period vs. AddDate's 31-day August month, or
// any period reshaped by prorate()'s day-based math) and flooring such a
// near-miss down would drop an entire pricing tier — for a period just
// under one month, all the way to zero. A period produced by
// extendSubscription (AddDate(0, months, 0)) always lands on an exact
// whole-month boundary, so it always wins its own exact match regardless.
// Mirrors maxExtendableMonths' AddDate-loop technique for calendar-exact
// month counting instead of a fixed-day-length division — AddDate's
// calendar semantics aren't cleanly invertible into a formula, and the
// bound is tiny enough that scanning every candidate is simpler and
// provably correct.
func periodMonths(periodStart, periodEnd time.Time) int {
	end := truncateToDay(periodEnd)
	best := 0
	bestDiff := truncateToDay(periodStart).Sub(end).Abs()
	for n := 1; n <= maxRunwayMonths; n++ {
		diff := truncateToDay(periodStart.AddDate(0, n, 0)).Sub(end).Abs()
		if diff < bestDiff {
			best, bestDiff = n, diff
		}
	}
	return best
}

// computeExtensionSubtotal implements the tiered extension-pricing rule:
// every full 12-month block bills at the plan's yearly price, and any
// remainder bills at the monthly price (e.g. 13 months = 1 yearly block +
// 1 month). months < 12 collapses to blocks == 0, i.e. today's flat
// monthly × months calculation — the same formula handles both cases, no
// separate branch needed.
func computeExtensionSubtotal(planInfo *contracts.PlanInfo, currency string, months int) int64 {
	blocks := months / 12
	remainder := months % 12
	return int64(blocks)*planInfo.Price(currency, cycleYearly) + int64(remainder)*planInfo.Price(currency, cycleMonthly)
}

// computeExtensionAddonSubtotal applies computeExtensionSubtotal's same
// tiered rule to every currently attached addon, so an extension purchase
// can no longer buy addon runway for free: previously extendSubscription
// priced the plan only, and since addons ride the subscription's
// period_end with no expiry of their own, the regular renewal invoice
// (the only thing that normally bills them) got rescheduled past the
// bought window entirely. Uses each addon's live Quantity — never
// ScheduledQuantity/PendingQuantity, which describe changes that aren't
// in effect yet.
func computeExtensionAddonSubtotal(addons []attachedAddonRecord, currency string, months int) int64 {
	blocks := int64(months / 12)
	remainder := int64(months % 12)
	var total int64
	for _, a := range addons {
		prices, ok := a.Prices[currency]
		if !ok {
			continue
		}
		total += (blocks*int64(prices.Yearly) + remainder*int64(prices.Monthly)) * int64(a.Quantity)
	}
	return total
}

// insertExtensionLineItems writes the invoice line item(s) for an extension
// purchase, split so every line's unit_price_cents × quantity == its own
// total_cents — the invoice PDF (pdf.LineItem, handler_invoice.go) shows
// quantity/unit-price/amount as separate columns without recomputing them,
// so a mismatch would look like a math error on a document the customer
// reads. Every line's quantity is expressed in months, never blocks,
// specifically so handleWebhook can recover the total extension length by
// summing every one of the invoice's line items' quantities, instead of
// assuming a single line item at a fixed index — see the matching comment
// there. addons is only the plan's own block/remainder lines' sibling data;
// each attached addon gets the same block/remainder line treatment appended
// after the plan's lines, priced via computeExtensionAddonSubtotal's same
// rule, using each addon's live Quantity only.
func (s *service) insertExtensionLineItems(
	ctx context.Context, invoiceID string,
	planInfo *contracts.PlanInfo, addons []attachedAddonRecord, currency string, months int,
) error {
	blocks, remainder := months/12, months%12
	sortOrder := 0

	if blocks > 0 {
		yearlyPrice := planInfo.Price(currency, cycleYearly)
		desc := fmt.Sprintf("%s plan — 12-month block", planInfo.Name)
		if blocks > 1 {
			desc = fmt.Sprintf("%s plan — %d × 12-month blocks", planInfo.Name, blocks)
		}
		// unit_price_cents is a monthly-equivalent display rate (yearlyPrice/12,
		// floor-rounded) — total_cents stays the exact blocks*yearlyPrice
		// regardless, so the actual charge is never affected by this rounding,
		// only the displayed per-month figure (the same "billed annually at $X,
		// ~$Y/mo" rounding any annual-pricing display already carries).
		if err := s.repo.insertLineItem(
			ctx, s.querier(ctx), invoiceID, desc, currency,
			blocks*12, yearlyPrice/12, int64(blocks)*yearlyPrice, sortOrder,
		); err != nil {
			return fmt.Errorf("billing.insertExtensionLineItems: %w", err)
		}
		sortOrder++
	}

	if remainder > 0 {
		monthlyPrice := planInfo.Price(currency, cycleMonthly)
		desc := fmt.Sprintf("%s plan — %d month extension", planInfo.Name, remainder)
		if err := s.repo.insertLineItem(
			ctx, s.querier(ctx), invoiceID, desc, currency,
			remainder, monthlyPrice, int64(remainder)*monthlyPrice, sortOrder,
		); err != nil {
			return fmt.Errorf("billing.insertExtensionLineItems: %w", err)
		}
		sortOrder++
	}

	// Every addon line's Quantity is expressed in months too, matching the
	// plan lines above — never in addon units. applyExtensionPayment
	// (service_webhook.go) recovers the total extension length by summing
	// every one of the invoice's line items' Quantity fields; an addon line
	// quantified by addon-units × months instead of months alone would
	// inflate that sum and roll the period forward further than what was
	// actually paid for. The addon's own attached quantity is folded into
	// total_cents (and named in the description) instead.
	for _, a := range addons {
		prices, ok := a.Prices[currency]
		if !ok || a.Quantity <= 0 {
			continue
		}
		if blocks > 0 {
			qty := blocks * 12
			desc := fmt.Sprintf("%s (×%d) — 12-month block", a.Name, a.Quantity)
			if blocks > 1 {
				desc = fmt.Sprintf("%s (×%d) — %d × 12-month blocks", a.Name, a.Quantity, blocks)
			}
			total := int64(blocks) * int64(prices.Yearly) * int64(a.Quantity)
			if err := s.repo.insertLineItem(
				ctx, s.querier(ctx), invoiceID, desc, currency,
				qty, total/int64(qty), total, sortOrder,
			); err != nil {
				return fmt.Errorf("billing.insertExtensionLineItems: %w", err)
			}
			sortOrder++
		}
		if remainder > 0 {
			desc := fmt.Sprintf("%s (×%d) — %d month extension", a.Name, a.Quantity, remainder)
			total := int64(remainder) * int64(prices.Monthly) * int64(a.Quantity)
			if err := s.repo.insertLineItem(
				ctx, s.querier(ctx), invoiceID, desc, currency,
				remainder, total/int64(remainder), total, sortOrder,
			); err != nil {
				return fmt.Errorf("billing.insertExtensionLineItems: %w", err)
			}
			sortOrder++
		}
	}

	return nil
}

// extendSubscription buys `months` of additional runway on an active
// subscription's current period (a dedicated invoice, independent of the
// regular renewal cycle), priced by computeExtensionSubtotal for the plan
// plus computeExtensionAddonSubtotal for every currently attached addon —
// addons ride the subscription's period_end with no expiry of their own, so
// without this the regular renewal invoice (the only thing that normally
// bills them) would get rescheduled past the bought window and the addon
// would run free for its length. Coupons still don't apply here: unlike
// addons, skipping a coupon only reduces what's charged, it doesn't open a
// free-access path, so there's no equivalent leak to close.
// Capped by maxRunwayMonths: period_end may never end up more than 24 months
// ahead of now — rejected outright rather than silently clamped, so the
// caller always knows exactly how much time an extension bought.
//
// switchToAnnual additionally converts the subscription's billing cycle to
// yearly — but not synchronously here: this function only ever creates the
// invoice (see the transaction below); the period/cycle mutation itself
// happens later, asynchronously, in handleWebhook when the invoice is
// actually paid (service_webhook.go). switchToAnnual is persisted onto the
// invoice (invoices.switch_to_annual) precisely so that later, payment-time
// code can read back what was requested here.
// Bare repo-call returns in extendSubscription/activateTrialNow/
// resumeSubscription below are deliberate — same funnel-into-one-deferred-
// apperr-classification tradeoff as changePlanWithMetadata/cancelSubscription
// (service_subscription.go) and redeemCoupon (service_coupon.go): every repo
// call already self-prefixes, and errors.Is classification on the sentinels
// above runs on the raw error before any of this would wrap it anyway.
func (s *service) extendSubscription(
	ctx context.Context, subjectType, subjectID string,
	months int, switchToAnnual bool, _ string,
) (inv *invoiceRecord, err error) {
	defer func() {
		if err == nil {
			return
		}
		inv = nil
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return
		}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = apperr.NotFound("SUBSCRIPTION_NOT_FOUND", "subscription not found", err)
		case errors.Is(err, ErrSubscriptionNotExtendable):
			err = apperr.Validation("SUBSCRIPTION_NOT_EXTENDABLE", "subscription cannot be extended in its current state")
		case errors.Is(err, ErrExtensionAlreadyPending):
			err = apperr.Validation("EXTENSION_ALREADY_PENDING", "an invoice is already pending payment for this subscription — pay or void it before requesting an extension")
		case errors.Is(err, ErrExtensionExceedsMaxDuration):
			// Deliberately err.Error(), not the bare sentinel — the actual
			// returned error (below) appends dynamic "at most until <date>"
			// detail via %w that the user needs to see, unlike
			// redeemCoupon's ErrCouponNotRedeemable case. The
			// "billing.extendSubscription:" prefix baked into that same
			// construction leaks into this user-facing validation message
			// too — a minor cosmetic wart, left as is.
			err = apperr.Validation("EXTENSION_EXCEEDS_MAX_DURATION", err.Error())
		case errors.Is(err, ErrAlreadyYearly):
			err = apperr.Validation("SUBSCRIPTION_ALREADY_YEARLY", "subscription is already on the yearly cycle")
		case errors.Is(err, ErrUnknownPlan):
			err = apperr.Validation("UNKNOWN_PLAN", "unknown plan")
		default:
			err = apperr.Internal("SUBSCRIPTION_EXTEND_FAILED", "failed to extend subscription", err)
		}
	}()

	var sub *subscriptionRecord
	err = s.withOrgTx(ctx, subjectType, subjectID, func(tx db.Querier) error {
		var findErr error
		sub, findErr = s.repo.findSubscriptionBySubject(db.WithQuerier(ctx, tx), tx, subjectType, subjectID)
		return findErr
	})
	if err != nil {
		return nil, err
	}
	taxRate := 0
	if s.taxReader != nil {
		taxRate, _ = s.taxReader.GetCountryTaxRate(ctx, countryFromCurrency(sub.Currency))
	}

	// The checks, the price and the invoice happen under one row lock: a request beside
	// this one must find the invoice it issued, and the addon lines must include a change
	// in flight, or that quantity would ride the months bought at the old price. The
	// payment link (blocking Stripe/Xendit HTTP call) and event publish stay outside —
	// same "persist in tx, integrate after commit" shape as provisionSubscription. This
	// route deliberately doesn't run under the group-level RLS tx (billing/module.go) so
	// that HTTP call never holds a pooled DB connection open.
	var newPeriodEnd time.Time
	err = s.withOrgTx(ctx, subjectType, subjectID, func(tx db.Querier) error {
		ctx := db.WithQuerier(ctx, tx)
		if err := s.repo.lockSubscriptionForUpdate(ctx, tx, sub.ID); err != nil {
			return err
		}
		var err error
		if sub, err = s.repo.findSubscriptionByID(ctx, tx, sub.ID); err != nil {
			return err
		}
		// In grace the months would stack on a period still unpaid.
		if sub.Status == statusGrace {
			return errGracePaymentRequired()
		}
		if sub.Status != statusActive || sub.PeriodStart == nil || sub.PeriodEnd == nil {
			return ErrSubscriptionNotExtendable
		}
		// Paying the extension voids a pending renewal or add-on increase, which a
		// payment on its way would then arrive for.
		if err := s.refuseWhileProcessing(ctx, sub); err != nil {
			return err
		}
		// The renewal priced from a schedule is paid: the months after it are
		// already at the scheduled price, so nothing is added until it applies.
		if scheduleLocked(sub) {
			return errAmendmentAlreadyPaid()
		}
		if switchToAnnual {
			if sub.Cycle != cycleMonthly {
				return ErrAlreadyYearly
			}
			months = 12
		}
		isPending, err := s.repo.hasPendingInvoiceBlockingExtend(ctx, tx, sub.ID)
		if err != nil {
			return err
		}
		if isPending {
			return ErrExtensionAlreadyPending
		}

		newPeriodEnd = sub.PeriodEnd.AddDate(0, months, 0)
		now := time.Now()
		if months > maxExtendableMonths(*sub.PeriodEnd, now) {
			maxAllowedEnd := truncateToDay(now.AddDate(0, maxRunwayMonths, 0))
			return fmt.Errorf("billing.extendSubscription: %w: at most until %s",
				ErrExtensionExceedsMaxDuration, maxAllowedEnd.Format(time.RFC3339))
		}

		planInfo, err := s.subscribedPlanCatalog(ctx, sub.Plan)
		if err != nil {
			return ErrUnknownPlan
		}
		addons, err := s.repo.listAttachedAddonsWithPricing(ctx, tx, sub.ID)
		if err != nil {
			return err
		}
		subtotal := computeExtensionSubtotal(planInfo, sub.Currency, months) +
			computeExtensionAddonSubtotal(addons, sub.Currency, months)
		if subtotal <= 0 {
			// A plan with no price is arranged with sales, including how long it runs.
			return ErrSubscriptionNotExtendable
		}

		inv, err = s.repo.insertInvoice(ctx, tx, sub.SubjectID, sub.ID, subtotal,
			taxRate, calculateTax(subtotal, taxRate), sub.Currency, invoiceKindExtension, switchToAnnual, &months)
		if err != nil {
			return err
		}
		if err := s.insertExtensionLineItems(ctx, inv.ID, planInfo, addons, sub.Currency, months); err != nil {
			return err
		}
		// Enqueued inside this transaction — commits before the payment-link
		// HTTP call below starts, same billingPay-group pattern as every
		// other site here: the durability guarantee only needs to cover the
		// DB write and the outbox row, not a successful provider response.
		return events.Enqueue(ctx, tx, events.ExchangeBilling, events.RoutingKeyInvoiceCreated, "billing", subjectID,
			events.InvoiceCreated{
				OrgID: subjectID, InvoiceID: inv.ID,
				Plan: sub.Plan, AmountCents: inv.AmountCents,
				Currency: sub.Currency, DueAt: *inv.DueAt,
			})
	})
	if err != nil {
		return nil, err
	}

	// Payment link is a convenience, not load-bearing — a missing/unconfigured
	// provider shouldn't block the extension itself; the invoice is already
	// created and can be paid via the regular POST .../invoices/:id/pay flow,
	// same fail-open convention as provisionSubscription.
	_, _ = s.createPaymentLink(ctx, subjectType, subjectID, inv.ID)

	s.scheduleRenewalSequence(ctx, &subscriptionRecord{
		ID: sub.ID, SubjectType: sub.SubjectType,
		SubjectID: sub.SubjectID, PeriodEnd: &newPeriodEnd,
	})

	return inv, nil
}

// activateTrialNow lets a trialing organization skip the rest of its trial
// and start a paid period immediately: invoices the current plan (full
// cycle price, addons/coupons included via composeInvoiceAmount, same as
// any other invoice-creation site) and converts the subscription to active
// with a fresh period starting now.
func (s *service) activateTrialNow(
	ctx context.Context, subjectType, subjectID, activatedBy string,
) (inv *invoiceRecord, err error) {
	defer func() {
		if err == nil {
			return
		}
		inv = nil
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return
		}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = apperr.NotFound("SUBSCRIPTION_NOT_FOUND", "subscription not found", err)
		case errors.Is(err, ErrSubscriptionNotTrialing):
			err = apperr.Validation("SUBSCRIPTION_NOT_TRIALING", "subscription is not currently trialing")
		case errors.Is(err, ErrCancellationScheduled):
			err = apperr.Validation(cancellationScheduledCode, cancellationScheduledMsg)
		case errors.Is(err, ErrUnknownPlan):
			err = apperr.Validation("UNKNOWN_PLAN", "unknown plan")
		case errors.Is(err, ErrPlanNotSelfServe):
			err = apperr.Validation(planNotSelfServeCode, planNotSelfServeMsg)
		default:
			err = apperr.Internal("SUBSCRIPTION_ACTIVATE_FAILED", "failed to activate subscription", err)
		}
	}()

	var sub *subscriptionRecord
	err = s.withOrgTx(ctx, subjectType, subjectID, func(tx db.Querier) error {
		var findErr error
		sub, findErr = s.repo.findSubscriptionBySubject(db.WithQuerier(ctx, tx), tx, subjectType, subjectID)
		return findErr
	})
	if err != nil {
		return nil, err
	}
	taxRate := 0
	if s.taxReader != nil {
		taxRate, _ = s.taxReader.GetCountryTaxRate(ctx, countryFromCurrency(sub.Currency))
	}

	// The checks, the price and the invoice happen under one row lock — see
	// extendSubscription. A trial applies an addon change at once, so one composed
	// around this request would otherwise ride the whole cycle unpriced.
	now := time.Now()
	var periodEnd time.Time
	err = s.withOrgTx(ctx, subjectType, subjectID, func(tx db.Querier) error {
		ctx := db.WithQuerier(ctx, tx)
		if err := s.repo.lockSubscriptionForUpdate(ctx, tx, sub.ID); err != nil {
			return err
		}
		var err error
		if sub, err = s.repo.findSubscriptionByID(ctx, tx, sub.ID); err != nil {
			return err
		}
		if sub.Status != statusTrialing {
			return ErrSubscriptionNotTrialing
		}
		// Paying for a full cycle would not undo the scheduled cancellation, so
		// the owner undoes it first instead of buying a period that ends in a
		// cancellation anyway.
		if sub.ScheduledCancelAt != nil {
			return ErrCancellationScheduled
		}
		// Activating voids the invoice converting the trial, which a payment on its
		// way would then arrive for.
		if err := s.refuseWhileProcessing(ctx, sub); err != nil {
			return err
		}
		// An invoice converting the trial may already be out, in its last three days.
		// This replaces it: paying both would buy two cycles, and either one left open
		// would dun or block an organization that has paid. Voided first, so the discount
		// it used comes back for this one.
		if err := s.voidSuperseded(ctx, sub, invoiceKindSubscription); err != nil {
			return err
		}
		planInfo, err := s.subscribedPlanCatalog(ctx, sub.Plan)
		if err != nil {
			return err
		}
		composed, addonLines, couponCode, discountCents, err := s.composeInvoiceAmount(
			ctx, tx, sub.ID, planInfo, sub.Currency, sub.Cycle, nil)
		if err != nil {
			return err
		}
		// Nothing to charge and no coupon behind that: a plan arranged with sales.
		if composed <= 0 && couponCode == "" {
			return ErrPlanNotSelfServe
		}
		periodEnd = cycleEnd(now, sub.Cycle)

		if composed > 0 {
			inv, err = s.repo.insertInvoice(ctx, tx, sub.SubjectID, sub.ID, composed,
				taxRate, calculateTax(composed, taxRate), sub.Currency, invoiceKindActivation, false, nil)
			if err != nil {
				return err
			}
			if err := s.insertPlanLineItem(ctx, inv, planInfo, sub.Cycle); err != nil {
				return err
			}
			if err := s.applyInvoiceCharges(ctx, tx, sub.ID, inv.ID, sub.Currency,
				addonLines, couponCode, discountCents); err != nil {
				return err
			}
		}

		updated, err := s.repo.activateTrialImmediately(ctx, tx, sub.ID, now, periodEnd)
		if err != nil {
			return err
		}
		if _, err := s.repo.insertHistory(
			ctx, tx, sub.ID, "activate", &sub.Plan,
			&sub.Plan, composed, sub.Currency, activatedBy, nil,
		); err != nil {
			return err
		}
		// Enqueued inside this transaction — see extendSubscription's
		// comment on why this must commit before the payment-link call below.
		if err := events.Enqueue(ctx, tx, events.ExchangeBilling, events.RoutingKeySubscriptionActivated, "billing", subjectID,
			events.SubscriptionActivated{
				OrgID: subjectID, SubscriptionID: updated.ID, Plan: updated.Plan, ActivatedAt: now,
			}); err != nil {
			return err
		}
		if inv == nil {
			_, err := s.settleCoveredCharge(ctx, updated, invoiceKindActivation, couponCode, activatedBy)
			return err
		}
		return events.Enqueue(ctx, tx, events.ExchangeBilling, events.RoutingKeyInvoiceCreated, "billing", subjectID,
			events.InvoiceCreated{
				OrgID: subjectID, InvoiceID: inv.ID,
				Plan: sub.Plan, AmountCents: inv.AmountCents,
				Currency: sub.Currency, DueAt: *inv.DueAt,
			})
	})
	if err != nil {
		return nil, err
	}

	if inv != nil {
		// Payment link is a convenience, not load-bearing — see extendSubscription.
		_, _ = s.createPaymentLink(ctx, subjectType, subjectID, inv.ID)
	}

	s.scheduleRenewalSequence(ctx, &subscriptionRecord{
		ID: sub.ID, SubjectType: sub.SubjectType,
		SubjectID: sub.SubjectID, PeriodEnd: &periodEnd,
	})

	return inv, nil
}

// planOnSale is planCatalog with a plan not on sale reported as ErrUnknownPlan.
func (s *service) planOnSale(ctx context.Context, id string) (*contracts.PlanInfo, error) {
	p, err := s.planCatalog(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("billing.planOnSale: %w", ErrUnknownPlan)
	}
	return p, err
}

// moveEndedToChosenPlan puts ended subscription sub, whose Resume would price a
// plan retired from sale, on target before it is invoiced, under the row lock
// resumeWithInvoice holds. The move is written as an applied upgrade with its
// cycles, so a late payment of an invoice priced for the old plan no longer
// brings it back (purchaseGrewSince).
func (s *service) moveEndedToChosenPlan(
	ctx context.Context, sub *subscriptionRecord, target *planChoice, changedBy string,
) (*subscriptionRecord, error) {
	q := s.querier(ctx)
	leaving := sub.Plan
	if sub.ScheduledPlan != nil {
		leaving = *sub.ScheduledPlan
	}
	_, onSaleErr := s.planCatalog(ctx, leaving)
	if onSaleErr == nil {
		return nil, ErrPlanChangeNotAllowed
	}
	if !errors.Is(onSaleErr, pgx.ErrNoRows) {
		return nil, onSaleErr
	}
	from, err := s.subscribedPlanCatalog(ctx, leaving)
	if err != nil {
		return nil, err
	}
	chosen, err := s.planOnSale(ctx, target.Plan)
	if err != nil {
		return nil, err
	}
	if !chosen.SelfServe(sub.Currency, target.Cycle) {
		return nil, ErrPlanNotSelfServe
	}
	if chosen.SortOrder < from.SortOrder {
		return nil, apperr.Validation("PLAN_CHANGE_IS_DOWNGRADE", "a lower plan goes through the downgrade flow")
	}
	// The Resume invoice it voids may have a payment on its way.
	processing, err := s.repo.hasProcessingPayment(ctx, q, sub.ID)
	if err != nil {
		return nil, err
	}
	if processing {
		return nil, ErrPaymentProcessing
	}
	if err := s.voidSuperseded(ctx, sub, invoiceKindSubscription); err != nil {
		return nil, err
	}
	if _, err := s.repo.updateSubscriptionPlan(ctx, q, sub.ID, target.Plan, target.Cycle); err != nil {
		return nil, err
	}
	if err := s.repo.clearScheduledPlanDowngrade(ctx, q, sub.ID); err != nil {
		return nil, err
	}
	if _, err := s.repo.syncScheduledEffectiveAt(ctx, q, sub.ID); err != nil {
		return nil, err
	}
	phase := historyPhaseApplied
	now := time.Now()
	if _, err := s.repo.insertHistoryWithCycle(ctx, q, sub.ID, actionUpgrade,
		&sub.Plan, &target.Plan, 0, sub.Currency, changedBy, nil, &phase, &now, &sub.Cycle, &target.Cycle); err != nil {
		return nil, err
	}
	return s.repo.findSubscriptionByID(ctx, q, sub.ID)
}

// planChoice is the plan and cycle an owner resumes an ended subscription on.
type planChoice struct {
	Plan, Cycle string
}

func (s *service) resumeSubscription(
	ctx context.Context, subjectType, subjectID, resumedBy string, target *planChoice,
) (sub *subscriptionRecord, err error) {
	defer func() {
		if err == nil {
			return
		}
		sub = nil
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return
		}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = apperr.NotFound("SUBSCRIPTION_NOT_FOUND", "subscription not found", err)
		case errors.Is(err, ErrPlanChangeNotAllowed):
			err = apperr.Validation("PLAN_CHANGE_NOT_ALLOWED", "a plan is chosen at Resume only off a plan retired from sale")
		case errors.Is(err, ErrSubscriptionNotResumable):
			err = apperr.Validation("SUBSCRIPTION_NOT_RESUMABLE", "subscription cannot be resumed in its current state")
		case errors.Is(err, ErrUnknownPlan):
			err = apperr.Validation("UNKNOWN_PLAN", "unknown plan")
		case errors.Is(err, ErrPlanNotSelfServe):
			err = apperr.Validation(planNotSelfServeCode, planNotSelfServeMsg)
		case errors.Is(err, ErrPaymentProcessing):
			err = errPaymentProcessing()
		default:
			err = apperr.Internal("SUBSCRIPTION_RESUME_FAILED", "failed to resume subscription", err)
		}
	}()

	err = s.withOrgTx(ctx, subjectType, subjectID, func(tx db.Querier) error {
		txCtx := db.WithQuerier(ctx, tx)
		var findErr error
		sub, findErr = s.repo.findSubscriptionBySubject(txCtx, tx, subjectType, subjectID)
		return findErr
	})
	if err != nil {
		return nil, err
	}

	if sub.Status != statusCancelled && sub.Status != statusExpired {
		return nil, ErrSubscriptionNotResumable
	}
	return s.resumeWithInvoice(ctx, sub, resumedBy, target)
}

// resumeWithInvoice invoices a cancelled or expired subscription's next
// period at its current plan (addons/coupons included via
// composeInvoiceAmount, same as any other invoice) without changing its
// status yet — the subscription stays as it is until handleWebhook
// (service_webhook.go) confirms this invoice paid, at which point it
// reactivates. Only creating the invoice here (rather than reactivating
// immediately) means an owner who starts but never completes this payment
// never silently regains access. A renewal invoice still pending from an
// earlier Resume is reused rather than joined by a second one, so a repeat
// or concurrent request can't leave the owner two invoices for one period.
// A coupon covering the whole charge leaves nothing to pay, so it reactivates at
// once; a plan with no price and no coupon is arranged with sales, so it does not.
//
// An ended subscription does not come back on a plan retired from sale: target,
// a plan on sale, moves it there first (voiding a Resume invoice still pending
// for the old plan), and without one a retired plan is refused. A target is
// taken only off a retired plan, and never a lower plan: /downgrade is what
// resolves the members over a lower plan's limit. A target naming the plan and
// cycle the subscription already has changes nothing, so a repeated request
// reuses its invoice. A Resume invoice already issued is still honored when paid.
func (s *service) resumeWithInvoice(
	ctx context.Context, sub *subscriptionRecord, resumedBy string, target *planChoice,
) (*subscriptionRecord, error) {
	taxRate := 0
	if s.taxReader != nil {
		taxRate, _ = s.taxReader.GetCountryTaxRate(ctx, countryFromCurrency(sub.Currency))
	}

	// The checks, the price and the invoice happen under one row lock — see
	// extendSubscription. An ended subscription applies an addon increase at once, so
	// one composed around this request would otherwise come back free with the payment.
	var inv *invoiceRecord
	var covered *webhookOutcome
	err := s.withOrgTx(ctx, subjectTypeOrganization, sub.SubjectID, func(tx db.Querier) error {
		ctx := db.WithQuerier(ctx, tx)
		if err := s.repo.lockSubscriptionForUpdate(ctx, s.querier(ctx), sub.ID); err != nil {
			return err
		}
		current, err := s.repo.findSubscriptionByID(ctx, s.querier(ctx), sub.ID)
		if err != nil {
			return err
		}
		if current.Status != statusCancelled && current.Status != statusExpired {
			return ErrSubscriptionNotResumable
		}
		// The payment of the period its end closed is still on its way, and brings
		// it back when it lands (recoverLatePayment): a Resume paid meanwhile would
		// pay for the same period twice.
		late, err := s.repo.latePaymentProcessing(ctx, s.querier(ctx), sub.ID)
		if err != nil {
			return err
		}
		if late {
			return ErrPaymentProcessing
		}
		if target != nil && target.Plan == current.Plan && target.Cycle == current.Cycle && current.ScheduledPlan == nil {
			target = nil
		}
		if target != nil {
			if current, err = s.moveEndedToChosenPlan(ctx, current, target, resumedBy); err != nil {
				return err
			}
		}
		kinds, err := s.repo.pendingInvoiceKinds(ctx, s.querier(ctx), sub.ID)
		if err != nil {
			return err
		}
		if kinds[invoiceKindSubscription] {
			return nil
		}
		resumePlan := current.Plan
		if current.ScheduledPlan != nil {
			resumePlan = *current.ScheduledPlan
		}
		if _, err := s.planOnSale(ctx, resumePlan); err != nil {
			return err
		}
		planInfo, cycle, quantities, err := s.futurePricing(ctx, tx, current)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("billing.resumeWithInvoice: %w", ErrUnknownPlan)
		}
		if err != nil {
			return fmt.Errorf("billing.resumeWithInvoice: %w", err)
		}
		composed, addonLines, couponCode, discountCents, err := s.composeInvoiceAmount(
			ctx, tx, current.ID, planInfo, current.Currency, cycle, quantities)
		if err != nil {
			return err
		}
		if composed <= 0 {
			if couponCode == "" {
				return ErrPlanNotSelfServe
			}
			if covered, err = s.settleCoveredCharge(ctx, current, invoiceKindSubscription, couponCode, resumedBy); err != nil {
				return err
			}
			sub, err = s.repo.findSubscriptionByID(ctx, s.querier(ctx), sub.ID)
			return err
		}
		// Kind "subscription", not "activation": the webhook dispatches
		// this invoice's payment by subscription status (cancelled or
		// expired, both checked before the generic renewal case) to
		// applyExpiredReactivation, which starts a fresh period.
		inv, err = s.repo.insertInvoice(ctx, s.querier(ctx), current.SubjectID,
			current.ID, composed, taxRate, calculateTax(composed, taxRate), current.Currency, invoiceKindSubscription, false, nil)
		if err != nil {
			return err
		}
		if err := s.insertPlanLineItem(ctx, inv, planInfo, cycle); err != nil {
			return err
		}
		if err := s.applyInvoiceCharges(
			ctx, s.querier(ctx), current.ID, inv.ID, current.Currency,
			addonLines, couponCode, discountCents,
		); err != nil {
			return err
		}
		if _, err = s.repo.insertHistory(
			ctx, s.querier(ctx), current.ID, "resume", &current.Plan,
			&current.Plan, composed, current.Currency, resumedBy, nil,
		); err != nil {
			return err
		}
		// An owner who pressed Resume sees the invoice at once. One issued while a
		// Resume is finished in the background (a coupon that stopped covering it)
		// is how the owner learns there is something to pay.
		if resumedBy != changedBySystem {
			return nil
		}
		return events.Enqueue(ctx, s.querier(ctx), events.ExchangeBilling, events.RoutingKeyInvoiceCreated, "billing", current.SubjectID,
			events.InvoiceCreated{
				OrgID: current.SubjectID, InvoiceID: inv.ID, Plan: planInfo.ID,
				AmountCents: inv.AmountCents, Currency: inv.Currency, DueAt: *inv.DueAt,
			})
	})
	if err != nil {
		return nil, err
	}

	if inv != nil {
		// Payment link is a convenience, not load-bearing — see extendSubscription.
		_, _ = s.createPaymentLink(ctx, subjectTypeOrganization, sub.SubjectID, inv.ID)
	}
	s.afterOutcome(ctx, covered)

	return sub, nil
}

// renewalCheck builds the SubscriptionCheck every renewal message for sub
// carries. Its end is trial_end while trialing, period_end otherwise; ok is
// false when sub has neither.
func renewalCheck(sub *subscriptionRecord) (check events.SubscriptionCheck, ok bool) {
	end := sub.PeriodEnd
	if sub.TrialEnd != nil {
		end = sub.TrialEnd
	}
	if end == nil {
		return events.SubscriptionCheck{}, false
	}
	return events.SubscriptionCheck{
		SubscriptionID: sub.ID,
		SubjectType:    sub.SubjectType,
		SubjectID:      sub.SubjectID,
		ExpectedEnd:    *end,
	}, true
}

// enqueueAutoInvoice queues the renewal-invoice message for sub's current
// end, due 3 days before it — or in one second once that moment has passed,
// so a caller that moves the end to within 3 days, or restores renewal after
// the original message was skipped, still gets its invoice. A no-op when the
// end isn't in the future. Duplicates are harmless: the auto-invoice
// consumer reuses a pending invoice instead of issuing a second one. Returns
// the enqueue error so a caller inside a transaction can roll back.
func (s *service) enqueueAutoInvoice(ctx context.Context, sub *subscriptionRecord) error {
	check, ok := renewalCheck(sub)
	if !ok || !time.Now().Before(check.ExpectedEnd) {
		return nil
	}
	delay := max(time.Until(check.ExpectedEnd.AddDate(0, 0, -3)), time.Second)
	return events.EnqueueDelayed(ctx, s.querier(ctx), events.ExchangeBilling,
		events.RoutingKeySubscriptionAutoInvoice, "billing", sub.SubjectID, check, delay)
}

// enqueueCoveredResume queues finishing an ended subscription's Resume, whose
// reissued invoice a coupon now covers in full, in the caller's transaction so it
// commits with the reissue. HandleCoveredResume runs the Resume again on delivery:
// it settles the charge and reactivates, or issues an invoice if the coupon no
// longer covers it.
func (s *service) enqueueCoveredResume(ctx context.Context, sub *subscriptionRecord) error {
	// The end it carries marks the Resume it finishes: an ended subscription's
	// period_end stays put (one that ended from a trial has it equal to trial_end),
	// and any reactivation since moves it (HandleCoveredResume).
	if sub.PeriodEnd == nil {
		return fmt.Errorf("billing.enqueueCoveredResume: subscription %s has no period end", sub.ID)
	}
	check := events.SubscriptionCheck{
		SubscriptionID: sub.ID, SubjectType: sub.SubjectType, SubjectID: sub.SubjectID, ExpectedEnd: *sub.PeriodEnd,
	}
	if err := events.Enqueue(ctx, s.querier(ctx), events.ExchangeBilling,
		events.RoutingKeySubscriptionResumeCovered, "billing", sub.SubjectID, check); err != nil {
		return fmt.Errorf("billing.enqueueCoveredResume: %w", err)
	}
	return nil
}

// scheduleRenewalSequence enqueues delayed messages for the renewal flow:
// remind (7 days before a normal period end, 2 days before a trial end —
// trials run exactly 7 days, so a 7-day lead would resolve to ~now and
// never actually fire), the auto-invoice (enqueueAutoInvoice), and at end →
// expire check. Most callers run it after their own state-changing
// transaction has committed, so there's no transaction left for an enqueue
// failure to roll back — errors are logged, not propagated, matching this
// function's existing "duplicate delayed messages are harmless" tolerance
// for the class of loss this can still leave (a rare DB-level failure on the
// outbox insert itself, not a broker outage — the outbox+relay already
// covers that case durably). changePlanWithMetadata and issuePeriodInvoice
// run it inside their caller's transaction instead, where a failed insert
// aborts that transaction and the change fails as a whole.
func (s *service) scheduleRenewalSequence(ctx context.Context, sub *subscriptionRecord) {
	checkPayload, ok := renewalCheck(sub)
	if !ok {
		return
	}
	endTime := checkPayload.ExpectedEnd

	remindLeadDays := 7
	if sub.TrialEnd != nil {
		remindLeadDays = 2
	}
	if d := time.Until(endTime.AddDate(0, 0, -remindLeadDays)); d > 0 {
		if err := events.EnqueueDelayed(ctx, s.querier(ctx), events.ExchangeBilling,
			events.RoutingKeySubscriptionRemind, "billing", sub.SubjectID, checkPayload, d); err != nil {
			slog.Error("billing.scheduleRenewalSequence: enqueue remind failed", "subscription_id", sub.ID, "error", err)
		}
	}

	if err := s.enqueueAutoInvoice(ctx, sub); err != nil {
		slog.Error("billing.scheduleRenewalSequence: enqueue auto-invoice failed", "subscription_id", sub.ID, "error", err)
	}

	d := time.Until(endTime)
	if d <= 0 {
		d = time.Second
	}
	if err := events.EnqueueDelayed(ctx, s.querier(ctx), events.ExchangeBilling,
		events.RoutingKeySubscriptionCheck, "billing", sub.SubjectID, checkPayload, d); err != nil {
		slog.Error("billing.scheduleRenewalSequence: enqueue expiry check failed", "subscription_id", sub.ID, "error", err)
	}
}

// extendTrialByOperator sets a trialing subscription's trial, and with it the
// period, to end at trialEnd, and schedules renewal for that end: the
// conversion invoice, its reminder and the expiry check all key on the end.
// Only a later end applies, so a redelivery changes nothing.
func (s *service) extendTrialByOperator(ctx context.Context, organizationID string, trialEnd time.Time) error {
	return db.WithTx(ctx, s.pool, func(tx db.Querier) error {
		ctx := db.WithQuerier(ctx, tx)
		q := s.querier(ctx)
		sub, err := s.repo.findSubscriptionBySubject(ctx, q, subjectTypeOrganization, organizationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("billing.extendTrialByOperator: %w", err)
		}
		if err := s.repo.lockSubscriptionForUpdate(ctx, q, sub.ID); err != nil {
			return fmt.Errorf("billing.extendTrialByOperator: %w", err)
		}
		if sub, err = s.repo.findSubscriptionByID(ctx, q, sub.ID); err != nil {
			return fmt.Errorf("billing.extendTrialByOperator: %w", err)
		}
		if sub.Status != statusTrialing || sub.TrialEnd == nil || !trialEnd.After(*sub.TrialEnd) {
			return nil
		}
		if err := s.repo.updateTrialEnd(ctx, q, sub.ID, trialEnd); err != nil {
			return fmt.Errorf("billing.extendTrialByOperator: %w", err)
		}
		if sub, err = s.repo.findSubscriptionByID(ctx, q, sub.ID); err != nil {
			return fmt.Errorf("billing.extendTrialByOperator: %w", err)
		}
		s.scheduleRenewalSequence(ctx, sub)
		return nil
	})
}
