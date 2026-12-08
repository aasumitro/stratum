// The owner's banner for a billing suspension. A late renewal payment on its way
// brings the subscription back when it lands, so it asks for nothing; an open
// invoice asks to be paid; otherwise the subscription has to be resumed first,
// which issues the invoice to pay.
export function suspendedOwnerBillingBannerKey(
  latePaymentOnItsWay: boolean,
  hasPendingInvoice: boolean
): string {
  if (latePaymentOnItsWay) {
    return "organization.suspendedOwnerPaymentProcessingBanner"
  }
  return hasPendingInvoice
    ? "organization.suspendedOwnerBillingBanner"
    : "organization.suspendedOwnerExpiredBanner"
}
