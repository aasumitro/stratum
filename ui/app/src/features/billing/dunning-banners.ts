import type { BannerItem, BannerSeverity } from "@/components/shared/banner"
import type { Invoice, Subscription } from "@/types/billing"
import {
  isPeriodBackingInvoice,
  latePaymentOnItsWay,
  paymentInProgress,
} from "@/features/billing/utils"
import type { Translate } from "@/lib/i18n"

// In-app twin of the backend's day-3/day-7 dunning email schedule.
// The exact T-7d/T-3d/T+3d/T+7d cadence is only observable server-side (it's
// driven by delayed outbox events, not a queryable field), so this is a
// best-effort derivation from what the frontend CAN see: subscription
// status, trial_end, and the oldest pending invoice's due_at — close enough
// to give the right banner at the right severity, not a literal mirror of
// the backend's exact timing.
//
// The open invoice is read from invoices itself, not from a role-scoped flag:
// every role that can see Billing gets the same banner for the same state.
// processing names the invoices a payment is on its way for
// (processingInvoiceIds): a grace held by one asks for nothing.
export function computeDunningBanners(
  sub: Subscription | undefined,
  invoices: Invoice[],
  t: Translate,
  processing: Set<string> = new Set()
): BannerItem[] {
  if (!sub) return []
  const banners: BannerItem[] = []
  const now = Date.now()
  const openPeriodInvoices = invoices.filter(
    (i) => i.status === "pending" && isPeriodBackingInvoice(i)
  )
  const hasOpenPeriodInvoice = openPeriodInvoices.length > 0

  if (
    (sub.status === "expired" || sub.status === "cancelled") &&
    latePaymentOnItsWay(invoices, processing)
  ) {
    banners.push({
      id: "dunning-expired-processing",
      severity: "info",
      message: t("billing.dunning.expiredProcessing"),
    })
  } else if (sub.status === "expired" || sub.status === "cancelled") {
    // An ended subscription — expired unpaid, or cancelled once its
    // cancellation took effect — comes back the same way: paying the open
    // invoice Resume issued reactivates it. Without one there's nothing to
    // pay yet — the owner has to resume first, which issues it — so the copy
    // (and the action billing-layout.tsx attaches by id) says that instead.
    banners.push(
      hasOpenPeriodInvoice
        ? {
            id: "dunning-expired",
            severity: "critical",
            message: t("billing.dunning.expired"),
          }
        : {
            id: "dunning-expired-resume",
            severity: "critical",
            message: t("billing.dunning.expiredResume"),
          }
    )
  } else if (sub.status === "grace" && !sub.scheduled_cancel_at) {
    // The period ended with its renewal unpaid; access continues until
    // grace_until. A payment already on its way (of the renewal, or of an
    // extension, which ends grace too) holds it while it settles, and no other
    // payment is taken meanwhile. An add-on increase cannot be pending in
    // grace: entering it voids one, and grace refuses a new one. A cancellation
    // in grace applies at once; the scheduled-cancel banner covers the moment
    // before it does.
    if (paymentInProgress(invoices, processing)) {
      banners.push({
        id: "dunning-grace-processing",
        severity: "info",
        message: t("billing.dunning.graceProcessing"),
      })
    } else {
      const until = sub.grace_until ? new Date(sub.grace_until) : null
      const daysLeft = until ? Math.ceil((until.getTime() - now) / 86400000) : 0
      banners.push({
        id: "dunning-grace",
        severity: daysLeft <= 1 ? "critical" : "warning",
        message: t("billing.dunning.grace", {
          date: until
            ? until.toLocaleDateString(undefined, {
                year: "numeric",
                month: "short",
                day: "numeric",
              })
            : "—",
        }),
      })
    }
  } else if (
    sub.status === "past_due" &&
    paymentInProgress(invoices, processing)
  ) {
    // A payment of the subscription is on its way (a failed attempt, then the
    // same checkout finished with a slower method, or an extension paid that
    // way), and no other is taken until it settles.
    banners.push({
      id: "dunning-past-due-processing",
      severity: "info",
      message: t("billing.dunning.pastDueProcessing"),
    })
  } else if (sub.status === "past_due" && hasOpenPeriodInvoice) {
    // A past_due subscription whose renewal invoice was voided by a
    // scheduled cancellation has nothing left to pay; the scheduled-cancel
    // banner covers its state instead.
    const pending = openPeriodInvoices
      .filter((i) => i.due_at)
      .sort(
        (a, b) => new Date(a.due_at!).getTime() - new Date(b.due_at!).getTime()
      )[0]
    const daysOverdue = pending?.due_at
      ? Math.floor((now - new Date(pending.due_at).getTime()) / 86400000)
      : 0
    let severity: BannerSeverity = "warning"
    let key = "billing.dunning.pastDue"
    if (daysOverdue >= 7) {
      severity = "critical"
      key = "billing.dunning.finalNotice"
    } else if (daysOverdue >= 3) {
      key = "billing.dunning.overdue"
    }
    banners.push({
      id: "dunning-past-due",
      severity,
      message: t(key, { days: daysOverdue }),
    })
  } else if (sub.status === "trialing" && sub.trial_end) {
    const daysLeft = Math.ceil(
      (new Date(sub.trial_end).getTime() - now) / 86400000
    )
    if (daysLeft <= 2 && daysLeft >= 0) {
      banners.push({
        id: "dunning-trial-ending",
        severity: "info",
        message: t("billing.dunning.trialEndingSoon", { days: daysLeft }),
      })
    }
  }

  return banners
}
