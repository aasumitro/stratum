package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/contracts/events"
	"github.com/aasumitro/stratum/internal/platform/apperr"
	"github.com/aasumitro/stratum/internal/platform/db"
)

const (
	addonAttachFailedCode   = "ADDON_ATTACH_FAILED"
	addonAttachFailedMsg    = "failed to attach addon"
	addonDetachFailedCode   = "ADDON_DETACH_FAILED"
	addonDetachFailedMsg    = "failed to detach addon"
	addonInvoicePendingCode = "PERIOD_INVOICE_PENDING"
	addonInvoicePendingMsg  = "pay the pending invoice before adding to this subscription"
)

// addonChangeMetadata is the subscription_history.metadata shape every
// "addon_change" history row carries — addon_id plus the quantity change,
// deliberately no addon name (the worker's renewal-reconciliation loop must
// stay catalog-lookup-free; the frontend resolves addon_id -> name from the
// addons catalog it already has loaded wherever history renders).
type addonChangeMetadata struct {
	AddonID      string `json:"addon_id"`
	FromQuantity int    `json:"from_quantity"`
	ToQuantity   int    `json:"to_quantity"`
	// Pending marks the one addon_change row that doesn't mean "quantity
	// changed to ToQuantity" the way every other row does: requestAddonIncrease's
	// invoice-creation row records a quantity increase that's only requested,
	// gated on that invoice's payment — the live quantity is still FromQuantity
	// until handleWebhook confirms paid. Omitted (false) for every other
	// addon_change row, where the quantity change already happened or is a
	// renewal-scheduled certainty.
	Pending bool `json:"pending,omitempty"`
}

// insertAddonChangeHistory writes one "addon_change" subscription_history
// row — shared by every addon lifecycle call site (attach/increase/decrease,
// detach, undo, and the renewal worker's scheduled-addon loop) so the
// metadata shape and action value can't drift between them. q is the
// caller's own querier so this participates in whatever transaction (if
// any) the caller is already inside.
func (s *service) insertAddonChangeHistory(
	ctx context.Context, q db.Querier, sub *subscriptionRecord, addonID string,
	fromQuantity, toQuantity int, changedBy string,
	phase *string, effectiveAt *time.Time, pending bool,
) error {
	metadata, _ := json.Marshal(addonChangeMetadata{
		AddonID: addonID, FromQuantity: fromQuantity, ToQuantity: toQuantity, Pending: pending,
	})
	if _, err := s.repo.insertHistoryWithPhase(ctx, q, sub.ID, "addon_change",
		nil, nil, 0, sub.Currency, changedBy, metadata, phase, effectiveAt); err != nil {
		return fmt.Errorf("billing.insertAddonChangeHistory: %w", err)
	}
	return nil
}

// scopeAddonPrice trims a's full multi-currency Prices map down to the
// subscription's own currency — the same "never show a currency the caller
// can't be charged in" rule reference.scopedPrices enforces for the catalog
// browsing endpoints (GET /references/plans|addons). This is a different,
// billing-owned endpoint (GET/POST/DELETE .../billing/addons) that leaked
// the same way and wasn't caught by that earlier pass. currency is always
// the subscription's own already-resolved sub.Currency here, never GeoIP —
// an existing org's currency is fixed at creation and must never silently
// drift based on where its owner currently is to ensure predictable billing.
// Falls back to USD if that currency has no entry, matching
// contracts.ResolveCurrency's own fallback semantics — never the full map.
func scopeAddonPrice(a *attachedAddonRecord, currency string) *attachedAddonRecord {
	price, ok := a.Prices[currency]
	if !ok {
		price, ok = a.Prices[contracts.CurrencyUSD]
		currency = contracts.CurrencyUSD
	}
	if !ok {
		a.Prices = map[string]contracts.PlanPrices{}
		return a
	}
	a.Prices = map[string]contracts.PlanPrices{currency: price}
	return a
}

// attachAddon attaches a new addon, or changes the quantity of one already
// attached. Trialing subscriptions apply every change immediately, matching
// today's behavior — trials have no paid period to protect and no revenue
// at stake either way. Active/past_due/grace/expired subscriptions apply a
// decrease by deferring it to renewal (never reducing entitlement
// mid-period), same as before, but an increase — a brand-new attach or a
// further bump on one already paid for — no longer applies immediately:
// it gates the higher quantity on a day-prorated invoice's payment
// (requestAddonIncrease), closing the revenue-collection gap where a raised
// limit used to take effect with nothing billed until whatever invoice
// happened next, up to a full cycle away. Whatever was priced from the old quantity
// is reissued or dropped once the new one is live (repriceAfterAddonChange). In
// grace an increase waits until the overdue renewal is paid.
//
// The lock-through-decision sequence runs inside its own transaction rather
// than the group-level RLS transaction attachAddon's route used to run
// under (module.go moved this route to the RLS-free group): the increase
// path's payment-link creation is a blocking provider HTTP call, and the
// existing convention (extendSubscription, activateTrialNow) is to never
// hold a pooled DB connection open across one — see requestAddonIncrease.
func (s *service) attachAddon(ctx context.Context, organizationID, addonID string, quantity int, changedBy string) (*attachedAddonRecord, error) {
	addonInfo, err := s.addonCatalog(ctx, addonID)
	if err != nil {
		return nil, apperr.NotFound("ADDON_NOT_FOUND", "addon not found", ErrAddonNotFound)
	}
	var sub *subscriptionRecord
	err = s.withOrgTx(ctx, subjectTypeOrganization, organizationID, func(tx db.Querier) error {
		txCtx := db.WithQuerier(ctx, tx)
		var findErr error
		sub, findErr = s.repo.findSubscriptionBySubject(txCtx, tx, subjectTypeOrganization, organizationID)
		return findErr
	})
	if err != nil {
		return nil, apperr.Internal(addonAttachFailedCode, addonAttachFailedMsg, err)
	}

	var pendingInvoice *invoiceRecord
	err = s.withOrgTx(ctx, subjectTypeOrganization, organizationID, func(tx db.Querier) error {
		txCtx := db.WithQuerier(ctx, tx)
		if err := s.repo.lockSubscriptionForUpdate(txCtx, tx, sub.ID); err != nil {
			return err
		}
		// Re-read under the lock: what follows branches on the status and reprices from
		// the plan, and either can have changed since the read above.
		var findErr error
		if sub, findErr = s.repo.findSubscriptionByID(txCtx, tx, sub.ID); findErr != nil {
			return findErr
		}
		// Every change below voids or reissues something pending.
		if err := s.refuseWhileProcessing(txCtx, sub); err != nil {
			return err
		}

		existing, findErr := s.repo.findAttachedAddon(txCtx, tx, sub.ID, addonID)
		existingQuantity, rowExists := 0, false
		switch {
		case findErr == nil:
			existingQuantity, rowExists = existing.Quantity, true
		case !errors.Is(findErr, pgx.ErrNoRows):
			return findErr
		}

		switch {
		case existingQuantity == 0 || quantity >= existingQuantity:
			// In grace the period is over, so an increase would prorate to nothing and
			// apply for free until the renewal is paid. Keeping the quantity (an undo of a
			// scheduled decrease) adds nothing.
			if sub.Status == statusGrace && quantity > existingQuantity {
				return errGracePaymentRequired()
			}
			hadSchedule := rowExists && existing.ScheduledQuantity != nil
			if hadSchedule && scheduleLocked(sub) {
				return errAmendmentAlreadyPaid()
			}
			if err := s.repo.clearScheduledAddonQuantityChange(txCtx, tx, sub.ID, addonID); err != nil {
				return err
			}
			if hadSchedule && sub.Status != statusTrialing {
				if err := s.afterScheduleChange(txCtx, sub); err != nil {
					return err
				}
			}
			if quantity == existingQuantity {
				return nil // no-op: nothing changed, nothing to bill (trialing or not)
			}
			if sub.Status == statusTrialing {
				return s.applyTrialAddonChange(txCtx, tx, sub, addonID, existingQuantity, quantity, changedBy)
			}
			// While the first invoice is unpaid there is no paid period to prorate
			// against, and a plan change reissuing that invoice would charge the addon
			// a second time. An ended subscription's period is over, so an increase
			// prorates to nothing and applies at once, while the invoice that will
			// bring it back was priced without it: paying that invoice would get the
			// addon free for a whole cycle. With no such invoice yet, Resume prices
			// the addon in.
			pendingKinds, err := s.repo.pendingInvoiceKinds(txCtx, tx, sub.ID)
			if err != nil {
				return err
			}
			ended := sub.Status == statusExpired || sub.Status == statusCancelled
			if pendingKinds[invoiceKindActivation] || (ended && pendingKinds[invoiceKindSubscription]) {
				return apperr.Validation(addonInvoicePendingCode, addonInvoicePendingMsg)
			}
			// No ScheduledCancelAt guard here: an increase request has
			// always been allowed through regardless of a scheduled
			// cancellation — only the decrease branch below rejects it.
			if !rowExists {
				if err := s.repo.upsertSubscriptionAddon(txCtx, tx, sub.ID, addonID, 0); err != nil {
					return err
				}
			} else if existing.PendingInvoiceID != nil {
				// Void-and-reissue: a newer request supersedes whatever
				// invoice an earlier increase request left pending.
				if err := s.dropPendingIncrease(txCtx, tx, sub, existing); err != nil {
					return err
				}
			}
			inv, err := s.requestAddonIncrease(txCtx, tx, sub, addonID, addonInfo, existingQuantity, quantity, changedBy)
			if err != nil {
				return err
			}
			pendingInvoice = inv
			if inv == nil {
				return nil // prorated to zero — requestAddonIncrease applied the increase directly, nothing to enqueue
			}
			// Enqueued inside this transaction — commits before the
			// payment-link HTTP call below starts, same billingPay-group
			// pattern as extendSubscription/activateTrialNow.
			return events.Enqueue(txCtx, tx, events.ExchangeBilling, events.RoutingKeyInvoiceCreated, "billing", organizationID,
				events.InvoiceCreated{
					OrgID: organizationID, InvoiceID: inv.ID,
					Plan: sub.Plan, AmountCents: inv.AmountCents, Currency: sub.Currency,
					DueAt: *inv.DueAt,
				})
		case sub.ScheduledCancelAt != nil:
			// A decrease while a cancellation is scheduled — on every
			// status, trialing included — is refused: the cancellation
			// already removes everything at the end of the period.
			return apperr.Validation(cancellationScheduledCode, cancellationScheduledMsg)
		case sub.Status == statusTrialing:
			return s.applyTrialAddonChange(txCtx, tx, sub, addonID, existingQuantity, quantity, changedBy)
		default:
			if scheduleLocked(sub) {
				return errAmendmentAlreadyPaid()
			}
			if err := s.dropPendingIncrease(txCtx, tx, sub, existing); err != nil {
				return err
			}
			if err := s.repo.scheduleAddonQuantityChange(txCtx, tx, sub.ID, addonID, quantity); err != nil {
				return err
			}
			phase := historyPhaseScheduled
			if err := s.insertAddonChangeHistory(txCtx, tx, sub, addonID, existingQuantity, quantity, changedBy, &phase, sub.PeriodEnd, false); err != nil {
				return err
			}
			return s.afterScheduleChange(txCtx, sub)
		}
	})
	if err != nil {
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return nil, err
		}
		return nil, apperr.Internal(addonAttachFailedCode, addonAttachFailedMsg, err)
	}

	if pendingInvoice != nil {
		// Payment link is a convenience, not load-bearing — a missing/
		// unconfigured provider shouldn't block the attach/increase itself;
		// the invoice is already committed and payable via the regular
		// POST .../invoices/:id/pay flow, same fail-open convention as
		// extendSubscription/activateTrialNow.
		_, _ = s.createPaymentLink(ctx, subjectTypeOrganization, organizationID, pendingInvoice.ID)
	}

	addon, err := s.repo.findAttachedAddon(ctx, s.querier(ctx), sub.ID, addonID)
	if err != nil {
		return nil, apperr.Internal(addonAttachFailedCode, addonAttachFailedMsg, err)
	}
	return scopeAddonPrice(addon, sub.Currency), nil
}

// applyTrialAddonChange applies a quantity change on a trial, which takes effect at
// once with no payment in between, so the invoice converting the trial must follow it.
func (s *service) applyTrialAddonChange(
	ctx context.Context, tx db.Querier, sub *subscriptionRecord, addonID string,
	existingQuantity, quantity int, changedBy string,
) error {
	if err := s.repo.upsertSubscriptionAddon(ctx, tx, sub.ID, addonID, quantity); err != nil {
		return err
	}
	if err := s.insertAddonChangeHistory(ctx, tx, sub, addonID, existingQuantity, quantity, changedBy, nil, nil, false); err != nil {
		return err
	}
	return s.repriceAfterAddonChange(ctx, sub)
}

// dropPendingIncrease voids the invoice an addon row is waiting on, if any, here and at
// the provider, and the row stops waiting. A newer request replaces it. A decrease or a
// removal means the owner no longer wants it: the renewal applying a removal deletes the
// row, and a payment landing after that would have nothing to apply to.
func (s *service) dropPendingIncrease(ctx context.Context, q db.Querier, sub *subscriptionRecord, addon *attachedAddonRecord) error {
	if addon == nil || addon.PendingInvoiceID == nil {
		return nil
	}
	links, err := s.repo.voidInvoiceAndLinks(ctx, q, *addon.PendingInvoiceID)
	if err != nil {
		return fmt.Errorf("billing.dropPendingIncrease: %w", err)
	}
	if err := enqueueCheckoutExpiry(ctx, q, sub.SubjectID, links); err != nil {
		return fmt.Errorf("billing.dropPendingIncrease: %w", err)
	}
	if err := s.repo.clearPendingAddonIncrease(ctx, q, sub.ID, addon.AddonID); err != nil {
		return fmt.Errorf("billing.dropPendingIncrease: %w", err)
	}
	return nil
}

// voidSuperseded closes sub's pending invoices of kinds because something they were
// priced from has changed, here and at the provider. An addon row waiting on one of
// them stops waiting. The owner requests a voided extension or increase again, at the
// right price.
func (s *service) voidSuperseded(ctx context.Context, sub *subscriptionRecord, kinds ...string) error {
	q := s.querier(ctx)
	links, err := s.repo.voidPendingInvoicesOfKinds(ctx, q, sub.ID, kinds)
	if err != nil {
		return fmt.Errorf("billing.voidSuperseded: %w", err)
	}
	if err := enqueueCheckoutExpiry(ctx, q, sub.SubjectID, links); err != nil {
		return fmt.Errorf("billing.voidSuperseded: %w", err)
	}
	if slices.Contains(kinds, invoiceKindAddonIncrease) {
		if err := s.repo.clearPendingAddonIncreases(ctx, q, sub.ID); err != nil {
			return fmt.Errorf("billing.voidSuperseded: %w", err)
		}
	}
	return nil
}

// repriceAfterAddonChange brings pending invoices in line after a live addon quantity
// changes. A renewal was priced from the old quantity, and paying it would carry the
// new one through a whole cycle at the old price, so it is reissued with its kind kept.
// An extension's addon lines are stale the same way, but the owner chose its length, so
// it is dropped. An activation cannot be pending here: attachAddon refuses an increase
// until it is paid. A pending increase of another addon is priced from its own quantity
// and stays. The amount changed and the old pay link is dead, so the owner is told.
func (s *service) repriceAfterAddonChange(ctx context.Context, sub *subscriptionRecord) error {
	q := s.querier(ctx)
	pending, err := s.repo.pendingInvoiceKinds(ctx, q, sub.ID)
	if err != nil {
		return fmt.Errorf("billing.repriceAfterAddonChange: %w", err)
	}
	if !pending[invoiceKindSubscription] && !pending[invoiceKindExtension] {
		return nil
	}
	if err := s.voidSuperseded(ctx, sub, invoiceKindSubscription, invoiceKindExtension); err != nil {
		return err
	}
	if !pending[invoiceKindSubscription] {
		return nil
	}
	planInfo, err := s.subscribedPlanCatalog(ctx, sub.Plan)
	if err != nil {
		return fmt.Errorf("billing.repriceAfterAddonChange: %w", err)
	}
	inv, err := s.issuePeriodInvoice(ctx, sub, planInfo, invoiceKindSubscription)
	if err != nil || inv == nil {
		return err
	}
	return events.Enqueue(ctx, q, events.ExchangeBilling, events.RoutingKeyInvoiceCreated, "billing", sub.SubjectID,
		events.InvoiceCreated{
			OrgID: sub.SubjectID, InvoiceID: inv.ID,
			Plan: sub.Plan, AmountCents: inv.AmountCents, Currency: inv.Currency, DueAt: *inv.DueAt,
			FromTrial: sub.Status == statusTrialing,
		})
}

// requestAddonIncrease prices a quantity increase (delta = quantity -
// existingQuantity, existingQuantity 0 for a brand-new attach) for the days
// remaining in the subscription's current period, applies the subscription's
// active coupon redemption exactly like any other invoice
// (computeCouponDiscount/applyInvoiceCharges), and creates the gating
// invoice + line item — all inside the caller's transaction. The addon's
// live quantity is deliberately not touched here; it only moves once
// handleWebhook confirms this invoice paid (service_webhook.go).
func (s *service) requestAddonIncrease(
	ctx context.Context, tx db.Querier,
	sub *subscriptionRecord, addonID string, addonInfo *contracts.AddonInfo,
	existingQuantity, quantity int, changedBy string,
) (*invoiceRecord, error) {
	delta := quantity - existingQuantity

	// unitPrice must cover the addon's full current period, not one flat
	// cycle price — a subscription extended past one cycle (extendSubscription,
	// up to maxRunwayMonths) still has sub.Cycle == "monthly"/"yearly", but its
	// period can span many cycles' worth of time. Tiered the same way
	// computeExtensionSubtotal prices an extension itself (12-month blocks at
	// the yearly rate, remainder at the monthly rate) so a same-day increase
	// on a multi-cycle period isn't undercharged for the months the addon will
	// actually occupy before this period's own renewal bills it again. A period
	// under half a month, which a plan change can leave, rounds to zero months and
	// would make the increase free, so it prices as one.
	unitPrice := int64(0)
	if prices, ok := addonInfo.Prices[sub.Currency]; ok {
		months := max(periodMonths(*sub.PeriodStart, *sub.PeriodEnd), 1)
		blocks, remainder := months/12, months%12
		unitPrice = int64(blocks)*int64(prices.Yearly) + int64(remainder)*int64(prices.Monthly)
	}

	preDiscount := computeAddonIncreaseProration(*sub.PeriodStart, time.Now(), *sub.PeriodEnd, delta, unitPrice)

	// A fixed amount is off an invoice, and an increase can be split into as many small
	// invoices as the owner likes, each one absorbed in full. Only a percentage holds up
	// against that, so a fixed coupon waits for the invoice that bills the period.
	var couponCode string
	var discountCents int64
	redemption, err := s.findActiveCouponRedemption(ctx, tx, sub.ID)
	switch {
	case err == nil:
		if redemption.DiscountType == discountTypePercent {
			discountCents = computeCouponDiscount(redemption.DiscountType,
				redemption.AmountCents, redemption.PercentOff, preDiscount)
		}
		if discountCents > 0 {
			couponCode = redemption.CouponCode
		}
	case errors.Is(err, pgx.ErrNoRows):
		// No active coupon — expected steady state, nothing to apply.
	default:
		return nil, fmt.Errorf("billing.requestAddonIncrease: find active coupon redemption: %w", err)
	}
	subtotal := preDiscount - discountCents

	taxRate := 0
	if s.taxReader != nil {
		taxRate, _ = s.taxReader.GetCountryTaxRate(ctx, countryFromCurrency(sub.Currency))
	}
	tax := calculateTax(subtotal, taxRate)

	if subtotal+tax <= 0 {
		// Nothing left to actually charge — a request landing in the final
		// moments of the period (or fully absorbed by a coupon) prorates to
		// zero. billing.invoices requires amount_cents > 0, and there's
		// nothing to gate on payment for a $0 charge anyway: apply the
		// increase directly instead of creating a zero-amount invoice. A coupon that
		// absorbed it is used by it, as it would be on an invoice.
		if err := s.repo.upsertSubscriptionAddon(ctx, tx, sub.ID, addonID, quantity); err != nil {
			return nil, fmt.Errorf("billing.requestAddonIncrease: %w", err)
		}
		if couponCode != "" {
			if err := s.repo.incrementCouponRedemptionApplied(ctx, tx, sub.ID, couponCode); err != nil {
				return nil, fmt.Errorf("billing.requestAddonIncrease: %w", err)
			}
		}
		if err := s.insertAddonChangeHistory(ctx, tx, sub, addonID, existingQuantity, quantity, changedBy, nil, nil, false); err != nil {
			return nil, err
		}
		return nil, s.repriceAfterAddonChange(ctx, sub)
	}

	inv, err := s.repo.insertInvoice(ctx, tx, sub.SubjectID, sub.ID, subtotal,
		taxRate, tax, sub.Currency, invoiceKindAddonIncrease, false, nil)
	if err != nil {
		return nil, fmt.Errorf("billing.requestAddonIncrease: %w", err)
	}

	// unit_price_cents is a per-unit display rate derived from the prorated
	// total (floor-rounded) — total_cents stays the exact preDiscount amount
	// regardless, matching insertExtensionLineItems' "rounding only affects
	// the displayed rate, never the actual charge" convention.
	addonLines := []lineItemSpec{{
		Description:    addonInfo.Name + " (prorated increase)",
		Quantity:       delta,
		UnitPriceCents: preDiscount / int64(delta),
		TotalCents:     preDiscount,
	}}
	if err := s.applyInvoiceCharges(ctx, tx, sub.ID, inv.ID, sub.Currency, addonLines, couponCode, discountCents); err != nil {
		return nil, fmt.Errorf("billing.requestAddonIncrease: %w", err)
	}

	if err := s.repo.setPendingAddonIncrease(ctx, tx, sub.ID, addonID, quantity, inv.ID); err != nil {
		return nil, fmt.Errorf("billing.requestAddonIncrease: %w", err)
	}
	if err := s.insertAddonChangeHistory(ctx, tx, sub, addonID, existingQuantity, quantity, changedBy, nil, nil, true); err != nil {
		return nil, err
	}

	return inv, nil
}

// detachAddon removes an addon. Trialing subscriptions delete the row
// immediately, matching today's behavior. Active subscriptions schedule the
// removal (quantity 0 at renewal) instead, so the live quantity keeps being
// read by checkUsageLimit until the renewal worker applies it.
func (s *service) detachAddon(ctx context.Context, organizationID, addonID, changedBy string) error {
	sub, err := s.repo.findSubscriptionBySubject(ctx, s.querier(ctx), subjectTypeOrganization, organizationID)
	if err != nil {
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	if err := s.repo.lockSubscriptionForUpdate(ctx, s.querier(ctx), sub.ID); err != nil {
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	if sub, err = s.repo.findSubscriptionByID(ctx, s.querier(ctx), sub.ID); err != nil {
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	if err := s.refuseWhileProcessing(ctx, sub); err != nil {
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return err
		}
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	existing, err := s.repo.findAttachedAddon(ctx, s.querier(ctx), sub.ID, addonID)
	if err != nil {
		return apperr.NotFound("ADDON_NOT_FOUND", "addon not found", ErrAddonNotFound)
	}

	if sub.ScheduledCancelAt != nil {
		return apperr.Validation(cancellationScheduledCode, cancellationScheduledMsg)
	}
	if sub.Status == statusTrialing {
		if err := s.repo.deleteSubscriptionAddon(ctx, s.querier(ctx), sub.ID, addonID); err != nil {
			return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
		}
		if err := s.insertAddonChangeHistory(ctx, s.querier(ctx), sub, addonID, existing.Quantity, 0, changedBy, nil, nil, false); err != nil {
			return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
		}
		if err := s.repriceAfterAddonChange(ctx, sub); err != nil {
			return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
		}
		return nil
	}
	if scheduleLocked(sub) {
		return errAmendmentAlreadyPaid()
	}
	if err := s.dropPendingIncrease(ctx, s.querier(ctx), sub, existing); err != nil {
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	if err := s.repo.scheduleAddonQuantityChange(ctx, s.querier(ctx), sub.ID, addonID, 0); err != nil {
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	phase := historyPhaseScheduled
	if err := s.insertAddonChangeHistory(ctx, s.querier(ctx), sub, addonID, existing.Quantity, 0, changedBy, &phase, sub.PeriodEnd, false); err != nil {
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	if err := s.afterScheduleChange(ctx, sub); err != nil {
		return apperr.Internal(addonDetachFailedCode, addonDetachFailedMsg, err)
	}
	return nil
}

// undoScheduledAddonQuantityChange clears a scheduled addon quantity change
// (a scheduled decrease or removal) before it ever takes effect. The live
// quantity is untouched — it was never applied. Writes a phase='undone'
// history row mirroring the original 'scheduled' row's from/to quantity —
// what was undone, not the addon's current live quantity.
func (s *service) undoScheduledAddonQuantityChange(
	ctx context.Context, organizationID, addonID, changedBy string,
) (*attachedAddonRecord, error) {
	sub, err := s.getSubscription(ctx, subjectTypeOrganization, organizationID)
	if err != nil {
		return nil, err
	}
	if err := s.repo.lockSubscriptionForUpdate(ctx, s.querier(ctx), sub.ID); err != nil {
		return nil, apperr.Internal("ADDON_UNDO_FAILED", "failed to undo scheduled addon change", err)
	}
	if sub, err = s.repo.findSubscriptionByID(ctx, s.querier(ctx), sub.ID); err != nil {
		return nil, apperr.Internal("ADDON_UNDO_FAILED", "failed to undo scheduled addon change", err)
	}
	if err := s.refuseWhileProcessing(ctx, sub); err != nil {
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return nil, err
		}
		return nil, apperr.Internal("ADDON_UNDO_FAILED", "failed to undo scheduled addon change", err)
	}
	if scheduleLocked(sub) {
		return nil, errAmendmentAlreadyPaid()
	}
	addon, err := s.repo.findAttachedAddon(ctx, s.querier(ctx), sub.ID, addonID)
	if err != nil {
		return nil, apperr.NotFound("ADDON_NOT_FOUND", "addon not found", ErrAddonNotFound)
	}
	if addon.ScheduledQuantity == nil {
		return nil, apperr.Validation("NO_SCHEDULED_ADDON_CHANGE", "no scheduled addon quantity change to undo")
	}
	if err := s.repo.clearScheduledAddonQuantityChange(ctx, s.querier(ctx), sub.ID, addonID); err != nil {
		return nil, apperr.Internal("ADDON_UNDO_FAILED", "failed to undo scheduled addon change", err)
	}
	phase := historyPhaseUndone
	now := time.Now()
	if err := s.insertAddonChangeHistory(ctx, s.querier(ctx), sub, addonID,
		addon.Quantity, *addon.ScheduledQuantity, changedBy, &phase, &now, false); err != nil {
		return nil, apperr.Internal("ADDON_UNDO_FAILED", "failed to undo scheduled addon change", err)
	}
	if err := s.afterScheduleChange(ctx, sub); err != nil {
		return nil, apperr.Internal("ADDON_UNDO_FAILED", "failed to undo scheduled addon change", err)
	}
	updated, err := s.repo.findAttachedAddon(ctx, s.querier(ctx), sub.ID, addonID)
	if err != nil {
		return nil, apperr.Internal("ADDON_UNDO_FAILED", "failed to undo scheduled addon change", err)
	}
	return scopeAddonPrice(updated, sub.Currency), nil
}

func (s *service) listAddons(ctx context.Context, organizationID string) ([]attachedAddonRecord, error) {
	sub, err := s.repo.findSubscriptionBySubject(ctx, s.querier(ctx), subjectTypeOrganization, organizationID)
	if err != nil {
		// The worker provisions the subscription after organization.created,
		// so a new organization has none for a while: nothing is attached yet.
		if errors.Is(err, pgx.ErrNoRows) {
			return []attachedAddonRecord{}, nil
		}
		return nil, apperr.Internal("ADDONS_FETCH_FAILED", "failed to list addons", err)
	}
	addons, err := s.repo.listAttachedAddonsWithPricing(ctx, s.querier(ctx), sub.ID)
	if err != nil {
		return nil, apperr.Internal("ADDONS_FETCH_FAILED", "failed to list addons", err)
	}
	for i := range addons {
		scopeAddonPrice(&addons[i], sub.Currency)
	}
	return addons, nil
}

// listAddonsCatalog is the existing-subscription counterpart to
// reference.listAddons (unattached catalog options, not what's already on
// the subscription) — see listPlansCatalog (service_subscription.go) for the
// same rationale applied to plans.
func (s *service) listAddonsCatalog(ctx context.Context, organizationID string) ([]contracts.AddonInfo, error) {
	sub, err := s.getSubscription(ctx, subjectTypeOrganization, organizationID)
	if err != nil {
		return nil, err
	}
	addons, err := s.addonsCatalog(ctx)
	if err != nil {
		return nil, apperr.Internal("ADDONS_CATALOG_FETCH_FAILED", "failed to list addons catalog", err)
	}
	for i := range addons {
		addons[i].Prices = scopeCatalogPrices(addons[i].Prices, sub.Currency)
	}
	return addons, nil
}
