package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/platform/apperr"
	"github.com/aasumitro/stratum/internal/platform/db"
)

// Worker consumes domain events and drives billing side-effects.
type Worker struct {
	svc *service
}

// HandleOrganizationDeleted cancels the active subscription when an organization is deleted.
func (w *Worker) HandleOrganizationDeleted(ctx context.Context, body []byte) error {
	evt, err := events.Decode[events.OrganizationDeleted](body)
	if err != nil {
		return fmt.Errorf("billing.HandleOrganizationDeleted: decode: %w", err)
	}
	if err := w.svc.cancelOnDeletion(ctx, evt.OrganizationID); err != nil {
		return fmt.Errorf("billing.HandleOrganizationDeleted: %w", err)
	}
	return nil
}

// HandleOrganizationCreated provisions a subscription for the plan and cycle
// the creator chose at organization-creation time (evt.Plan, evt.Cycle) — both
// are required at the API boundary (organization.createOrganizationRequest),
// so no defaulting happens here. An empty value reaching this far (a
// malformed or pre-contract event) fails loudly on insert instead: plan is
// FK-constrained to billing.plans(id) and cycle is CHECK-constrained to
// ('monthly', 'yearly') — see db/migrations/000004_billing.up.sql.
func (w *Worker) HandleOrganizationCreated(ctx context.Context, body []byte) error {
	evt, err := events.Decode[events.OrganizationCreated](body)
	if err != nil {
		return fmt.Errorf("billing.HandleOrganizationCreated: decode: %w", err)
	}
	_, err = w.svc.provisionSubscription(ctx, subjectTypeOrganization, evt.OrganizationID,
		evt.Plan, evt.Cycle, evt.CreatedBy, evt.CountryCode, evt.Addons, evt.CouponCode)
	if err != nil {
		return fmt.Errorf("billing.HandleOrganizationCreated: %w", err)
	}
	return nil
}

// HandleSubscriptionCheck processes a delayed end-of-period check through
// expireIfDue: a subscription past its end date enters grace when its renewal
// is still owed, or ends — cancelled when a cancellation is scheduled, expired
// otherwise; one in grace stays there or ends when its grace is over.
func (w *Worker) HandleSubscriptionCheck(ctx context.Context, body []byte) error {
	check, err := events.Decode[events.SubscriptionCheck](body)
	if err != nil {
		return fmt.Errorf("billing.HandleSubscriptionCheck: decode: %w", err)
	}
	if err := w.svc.expireIfDue(ctx, check.SubscriptionID); err != nil {
		return fmt.Errorf("billing.HandleSubscriptionCheck: %w", err)
	}
	return nil
}

// staleSubscriptionCheck reports whether a delayed SubscriptionCheck message
// still matches the subscription's current end date. scheduleRenewalSequence
// is called every time period_end/trial_end changes (extend, reactivate,
// resume, plan change), but the previously-scheduled delayed message for the
// old end date is never cancelled — this platform's delayed-message path
// (events.EnqueueDelayed) has no cancellation primitive. A message whose
// ExpectedEnd no longer matches the subscription's current end date is one
// of those leftovers: a fresh message for the new end date was already
// enqueued by whatever changed it, so this one should no-op rather than act
// on a date that's no longer real. The comparison runs at microsecond
// precision: Postgres stores timestamptz in microseconds, while an end
// computed from time.Now() keeps nanoseconds on clocks that have them, so
// the stored and the scheduled value of the same instant can differ below
// one microsecond.
func staleSubscriptionCheck(sub *subscriptionRecord, check events.SubscriptionCheck) bool {
	currentEnd := sub.PeriodEnd
	if check.IsTrial {
		currentEnd = sub.TrialEnd
	}
	return currentEnd == nil ||
		!currentEnd.Truncate(time.Microsecond).Equal(check.ExpectedEnd.Truncate(time.Microsecond))
}

// HandleSubscriptionRemind checks a scheduled reminder against the live
// subscription and, if it still applies, publishes it under
// RoutingKeySubscriptionExpiringSoon for notification. It never publishes
// its own input key: this handler's queue binds that key, so doing so would
// loop.
func (w *Worker) HandleSubscriptionRemind(ctx context.Context, body []byte) error {
	check, err := events.Decode[events.SubscriptionCheck](body)
	if err != nil {
		return fmt.Errorf("billing.HandleSubscriptionRemind: decode: %w", err)
	}
	sub, err := w.svc.repo.findSubscriptionByID(ctx, w.svc.pool, check.SubscriptionID)
	if err != nil || (sub.Status != statusActive && sub.Status != statusTrialing) {
		return nil
	}
	if staleSubscriptionCheck(sub, check) {
		slog.Info("skipping stale subscription reminder",
			"subscription_id", sub.ID, "expected_end", check.ExpectedEnd)
		return nil
	}
	return w.svc.enqueueEvent(ctx, events.RoutingKeySubscriptionExpiringSoon, sub.SubjectID,
		events.SubscriptionCheck{
			SubscriptionID: sub.ID, SubjectType: sub.SubjectType, SubjectID: sub.SubjectID,
			Plan: sub.Plan, ExpectedEnd: check.ExpectedEnd, IsTrial: sub.TrialEnd != nil,
		})
}

// HandleSubscriptionPaymentRemind checks a scheduled day-3 dunning row
// against the live invoice and, if it still applies, publishes it under
// RoutingKeyInvoicePaymentReminder for notification.
func (w *Worker) HandleSubscriptionPaymentRemind(ctx context.Context, body []byte) error {
	return w.forwardDunningNotice(ctx, body, events.RoutingKeyInvoicePaymentReminder)
}

// HandleSubscriptionPaymentFinal is HandleSubscriptionPaymentRemind for the
// final notice (day 7 after a failed payment, day 6 of grace), published under
// RoutingKeyInvoicePaymentFinalNotice.
func (w *Worker) HandleSubscriptionPaymentFinal(ctx context.Context, body []byte) error {
	return w.forwardDunningNotice(ctx, body, events.RoutingKeyInvoicePaymentFinalNotice)
}

// forwardDunningNotice publishes a scheduled dunning notice (payload
// events.InvoiceFailed) under publishKey only while it is still true: the
// invoice is still pending, no payment of the subscription is processing, the
// invoice backs the subscription's own period (a failed extension or
// addon-increase payment leaves the current period paid), and the subscription
// has not ended. A renewal voided and issued again since the notice was queued
// (a schedule change reprices it) is replaced by the subscription's current
// pending renewal or activation, which the notice is then about. A renewal
// still unpaid at period_end keeps its subscription in grace, so its notices
// are sent until it is paid or the subscription ends. It never publishes its
// own input keys: its queues bind those, so doing so would loop.
func (w *Worker) forwardDunningNotice(ctx context.Context, body []byte, publishKey string) error {
	evt, err := events.Decode[events.InvoiceFailed](body)
	if err != nil {
		return fmt.Errorf("billing.forwardDunningNotice: decode: %w", err)
	}
	inv, err := w.svc.repo.findInvoiceByID(ctx, w.svc.pool, evt.InvoiceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("billing.forwardDunningNotice: find invoice: %w", err)
	}
	sub, err := w.svc.repo.findSubscriptionByID(ctx, w.svc.pool, inv.SubscriptionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("billing.forwardDunningNotice: find subscription: %w", err)
	}
	if inv.Status == statusVoid && isPeriodBacking(inv.Kind) {
		current, err := w.svc.repo.findPendingPeriodInvoice(ctx, w.svc.pool, sub.ID)
		switch {
		case err == nil:
			inv = current
			evt.InvoiceID = current.ID
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("billing.forwardDunningNotice: find current invoice: %w", err)
		}
	}
	live := sub.Status == statusActive || sub.Status == statusTrialing || sub.Status == statusPastDue ||
		sub.Status == statusGrace
	// While a payment of the subscription is on its way, no other is taken: a
	// reminder would ask for a payment Pay refuses.
	processing, err := w.svc.repo.hasProcessingPayment(ctx, w.svc.pool, sub.ID)
	if err != nil {
		return fmt.Errorf("billing.forwardDunningNotice: %w", err)
	}
	if inv.Status != statusPending || !isPeriodBacking(inv.Kind) || !live || processing {
		slog.Info("skipping dunning notice that no longer applies",
			"invoice_id", inv.ID, "invoice_status", inv.Status, "invoice_kind", inv.Kind,
			"subscription_status", sub.Status, "payment_processing", processing, "routing_key", publishKey)
		return nil
	}
	return w.svc.enqueueEvent(ctx, publishKey, evt.OrgID, evt)
}

// reconcileScheduledCancellation takes the row lock covering this renewal
// decision and hands the unlocked subscription back to the caller to
// compose a renewal invoice — unless a cancellation is scheduled: no
// renewal is invoiced for a period the owner has cancelled, and expireIfDue
// applies the cancellation when the current period ends. The lock is only
// held for this decision, not for the invoice/payment-link work that follows
// in the caller — that work makes a blocking call to Stripe/Xendit, and
// holding a transaction (and its pooled connection) open across an external
// HTTP round-trip is the same pool-exhaustion risk this module's billingPay
// route group already avoids for the interactive pay-invoice endpoint
// (module.go).
//
// Returns (nil, nil) when there is nothing for the caller to do: the
// subscription wasn't found, isn't active/trialing, the check is stale, or
// a cancellation is scheduled. Returns (sub, nil) when the caller should
// proceed to compose an invoice for sub. Returns (nil, err) on failure, in
// which case the transaction rolled back and nothing changed — a later
// redelivery of the same event retries from the same state.
func (w *Worker) reconcileScheduledCancellation(
	ctx context.Context, check events.SubscriptionCheck,
) (*subscriptionRecord, error) {
	var sub *subscriptionRecord
	err := db.WithTx(ctx, w.svc.pool, func(tx db.Querier) error {
		txCtx := db.WithQuerier(ctx, tx)
		q := w.svc.querier(txCtx)

		if err := w.svc.repo.lockSubscriptionForUpdate(txCtx, q, check.SubscriptionID); err != nil {
			return fmt.Errorf("billing.HandleSubscriptionAutoInvoice: %w", err)
		}
		found, err := w.svc.repo.findSubscriptionByID(txCtx, q, check.SubscriptionID)
		if err != nil || (found.Status != statusActive && found.Status != statusTrialing) {
			return nil
		}
		if staleSubscriptionCheck(found, check) {
			slog.Info("skipping stale auto-invoice", "subscription_id", found.ID, "expected_end", check.ExpectedEnd)
			return nil
		}
		if found.ScheduledCancelAt != nil {
			slog.Info("skipping renewal invoice: cancellation scheduled", "subscription_id", found.ID)
			return nil
		}
		sub = found
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// HandlePaymentLinkExpire closes a locally expired payment link's hosted
// checkout at its provider (events.RoutingKeyPaymentLinkExpire).
func (w *Worker) HandlePaymentLinkExpire(ctx context.Context, body []byte) error {
	evt, err := events.Decode[events.PaymentLinkExpire](body)
	if err != nil {
		return fmt.Errorf("billing.HandlePaymentLinkExpire: decode: %w", err)
	}
	return w.svc.expireCheckout(ctx, evt.Provider, evt.ExternalID)
}

// HandleInvoiceMarkPaid applies an operator's "mark paid" from Studio
// (events.RoutingKeyInvoiceMarkPaid) as a confirmed payment.
func (w *Worker) HandleInvoiceMarkPaid(ctx context.Context, body []byte) error {
	evt, err := events.Decode[events.InvoiceMarkPaid](body)
	if err != nil {
		return fmt.Errorf("billing.HandleInvoiceMarkPaid: decode: %w", err)
	}
	return w.svc.applyMarkedPaid(ctx, evt.InvoiceID)
}

// HandleApplyScheduled applies a scheduled plan downgrade or add-on decrease at
// the boundary it was scheduled for (events.RoutingKeySubscriptionApplyScheduled).
func (w *Worker) HandleApplyScheduled(ctx context.Context, body []byte) error {
	check, err := events.Decode[events.SubscriptionCheck](body)
	if err != nil {
		return fmt.Errorf("billing.HandleApplyScheduled: decode: %w", err)
	}
	return w.svc.applyScheduledAtBoundary(ctx, check)
}

// HandleCoveredResume finishes a Resume whose reissued invoice a coupon covers
// (events.RoutingKeySubscriptionResumeCovered) through the owner's own Resume
// path, which lifts the suspension after its transaction commits. A
// message is dropped when its subscription is gone, its end moved since it was
// written (a reactivation), its organization was deleted, or Resume refuses it
// (already resumed): retrying would not change the answer.
func (w *Worker) HandleCoveredResume(ctx context.Context, body []byte) error {
	check, err := events.Decode[events.SubscriptionCheck](body)
	if err != nil {
		return fmt.Errorf("billing.HandleCoveredResume: decode: %w", err)
	}
	sub, err := w.svc.repo.findSubscriptionByID(ctx, w.svc.pool, check.SubscriptionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("billing.HandleCoveredResume: %w", err)
	}
	// A reactivation since the message was written moved the end: this Resume is done.
	if staleSubscriptionCheck(sub, check) {
		slog.InfoContext(ctx, "billing.HandleCoveredResume: stale, the subscription's end moved since",
			"subscription_id", check.SubscriptionID)
		return nil
	}
	// A deleted organization's subscription stays ended, as for a late payment.
	deleted, err := w.svc.subjectDeleted(ctx, sub)
	if err != nil {
		return fmt.Errorf("billing.HandleCoveredResume: %w", err)
	}
	if deleted {
		slog.InfoContext(ctx, "billing.HandleCoveredResume: organization deleted, not resumed",
			"subscription_id", check.SubscriptionID)
		return nil
	}
	_, err = w.svc.resumeSubscription(ctx, check.SubjectType, check.SubjectID, changedBySystem, nil)
	var appErr *apperr.Error
	if errors.As(err, &appErr) && appErr.Kind != apperr.KindInternal {
		slog.WarnContext(ctx, "billing.HandleCoveredResume: not resumed", "subscription_id", check.SubscriptionID, "error", err)
		return nil
	}
	return err
}

// HandleOperatorTrialExtend applies a Studio operator's trial extension
// (events.RoutingKeyOperatorTrialExtend).
func (w *Worker) HandleOperatorTrialExtend(ctx context.Context, body []byte) error {
	evt, err := events.Decode[events.OperatorTrialExtend](body)
	if err != nil {
		return fmt.Errorf("billing.HandleOperatorTrialExtend: decode: %w", err)
	}
	return w.svc.extendTrialByOperator(ctx, evt.OrgID, evt.TrialEnd)
}

// HandleOperatorPlanChange applies a Studio operator's plan change
// (events.RoutingKeyOperatorPlanChange) through the same path as an owner's,
// so pending invoices are repriced and renewal follows a moved end. A request
// that can never apply (no subscription, an unknown plan, a cancelled
// subscription) is logged and dropped: retrying would not change the answer.
func (w *Worker) HandleOperatorPlanChange(ctx context.Context, body []byte) error {
	evt, err := events.Decode[events.OperatorPlanChange](body)
	if err != nil {
		return fmt.Errorf("billing.HandleOperatorPlanChange: decode: %w", err)
	}
	err = db.WithTx(ctx, w.svc.pool, func(tx db.Querier) error {
		_, _, err := w.svc.changePlanWithMetadata(db.WithQuerier(ctx, tx), subjectTypeOrganization,
			evt.OrgID, evt.Plan, evt.Cycle, changedByOperator, nil)
		return err
	})
	var appErr *apperr.Error
	if errors.As(err, &appErr) && appErr.Kind != apperr.KindInternal {
		slog.Warn("billing.HandleOperatorPlanChange: not applied", "organization_id", evt.OrgID,
			"plan", evt.Plan, "cycle", evt.Cycle, "error", err)
		return nil
	}
	return err
}

// HandleSubscriptionAutoInvoice generates a renewal invoice 3 days before expiry.
func (w *Worker) HandleSubscriptionAutoInvoice(ctx context.Context, body []byte) error {
	check, err := events.Decode[events.SubscriptionCheck](body)
	if err != nil {
		return fmt.Errorf("billing.HandleSubscriptionAutoInvoice: decode: %w", err)
	}

	sub, err := w.reconcileScheduledCancellation(ctx, check)
	if err != nil || sub == nil {
		// err nil + sub nil covers every early-return case (not found, wrong
		// status, stale check, cancellation scheduled) — either way there's
		// no invoice to compose.
		return err
	}

	taxRate := 0
	if w.svc.taxReader != nil {
		taxRate, _ = w.svc.taxReader.GetCountryTaxRate(ctx, countryFromCurrency(sub.Currency))
	}

	// The decision and the invoice happen under one row lock. Duplicate messages are
	// expected, since several paths queue one, and a delivery running beside another
	// must find the invoice it issued. A payment changing the addons must not land
	// between composing this invoice and issuing it. The payment link is a blocking
	// provider call, so it stays outside, after the commit.
	var inv, pending *invoiceRecord
	var covered *webhookOutcome
	err = db.WithTx(ctx, w.svc.pool, func(tx db.Querier) error {
		txCtx := db.WithQuerier(ctx, tx)
		if err := w.svc.repo.lockSubscriptionForUpdate(txCtx, tx, sub.ID); err != nil {
			return err
		}
		current, err := w.svc.repo.findSubscriptionByID(txCtx, tx, sub.ID)
		if err != nil {
			return err
		}
		if staleSubscriptionCheck(current, check) || current.ScheduledCancelAt != nil ||
			(current.Status != statusActive && current.Status != statusTrialing) {
			return nil
		}

		// A pending renewal or activation already exists — most likely a prior delivery
		// of this event created it but failed before creating its payment link (the
		// link is a separate write after the invoice's).
		found, err := w.svc.repo.findPendingPeriodInvoice(txCtx, tx, current.ID)
		switch {
		case err == nil:
			pending = found
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}

		// Priced from what applies at the boundary; nothing is applied here.
		planInfo, cycle, quantities, err := w.svc.futurePricing(txCtx, tx, current)
		if err != nil {
			return err
		}
		composed, addonLines, couponCode, discountCents, err := w.svc.composeInvoiceAmount(
			txCtx, tx, current.ID, planInfo, current.Currency, cycle, quantities)
		if err != nil {
			return err
		}
		if composed <= 0 {
			// A zero-priced plan (e.g. "custom", contact-us only, never self-service
			// selectable) with no addons has nothing to bill, and insertInvoice's
			// amount_cents CHECK requires > 0 anyway. Under a coupon covering the whole
			// charge there is nothing to pay either, but the period was paid for, so it
			// renews instead of lapsing.
			if couponCode == "" {
				return nil
			}
			covered, err = w.svc.settleCoveredCharge(txCtx, current, invoiceKindSubscription, couponCode, changedBySystem)
			return err
		}

		inv, err = w.svc.repo.insertInvoice(txCtx, tx, current.SubjectID, current.ID,
			composed, taxRate, calculateTax(composed, taxRate), current.Currency, invoiceKindSubscription, false, nil)
		if err != nil {
			return err
		}
		if err := w.svc.insertPlanLineItem(txCtx, inv, planInfo, cycle); err != nil {
			return err
		}
		if err := w.svc.applyInvoiceCharges(
			txCtx, tx, current.ID, inv.ID, current.Currency,
			addonLines, couponCode, discountCents,
		); err != nil {
			return err
		}
		// Enqueued inside this transaction — commits before the payment-link
		// HTTP call below starts, matching every other billingPay-group site:
		// the durability guarantee only needs to cover the DB write and the
		// outbox row, not a successful provider response too.
		return events.Enqueue(txCtx, tx, events.ExchangeBilling, events.RoutingKeyInvoiceCreated, "billing", current.SubjectID,
			events.InvoiceCreated{
				OrgID: current.SubjectID, InvoiceID: inv.ID,
				Plan: planInfo.ID, AmountCents: inv.AmountCents, Currency: inv.Currency, DueAt: *inv.DueAt,
				FromTrial: current.Status == statusTrialing,
			})
	})
	if err != nil {
		return fmt.Errorf("billing.HandleSubscriptionAutoInvoice: %w", err)
	}

	switch {
	case covered != nil:
		w.svc.afterOutcome(ctx, covered)
	case pending != nil:
		// Regenerate the link instead of leaving the invoice permanently
		// unpayable; if it already has one, there's nothing left to do.
		if _, linkErr := w.svc.repo.findActivePaymentLinkByInvoice(ctx, w.svc.pool, pending.ID); linkErr == nil {
			return nil
		}
		// While a payment of the subscription is on its way no checkout is opened;
		// Pay opens one once it has settled.
		if _, err := w.svc.createPaymentLink(ctx, "", "", pending.ID); err != nil && !errors.Is(err, ErrPaymentProcessing) {
			return fmt.Errorf("billing.HandleSubscriptionAutoInvoice: regenerate payment link: %w", err)
		}
	case inv != nil:
		if _, err := w.svc.createPaymentLink(ctx, "", "", inv.ID); err != nil && !errors.Is(err, ErrPaymentProcessing) {
			return fmt.Errorf("billing.HandleSubscriptionAutoInvoice: create payment link: %w", err)
		}
	}
	return nil
}
