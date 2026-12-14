import { useQueryClient } from "@tanstack/react-query"
import { useTranslation } from "react-i18next"
import { toast } from "sonner"
import { useHTTPQuery } from "@/lib/api/query"
import {
  PROVIDER_REQUEST_TIMEOUT_MS,
  useHTTPActionPost,
  useHTTPActionPatch,
  useHTTPActionDelete,
} from "@/lib/api/action"
import { parseApiError } from "@/lib/api/error"
import { queryKeys } from "@/lib/api/keys"
import { API } from "@/lib/api/path"
import { capture } from "@/lib/analytics"
import type {
  Subscription,
  Invoice,
  Payment,
  PaymentLink,
  SubscriptionHistory,
  UsageMetric,
  Entitlement,
  AttachedAddon,
  Coupon,
  InvoicePreview,
  DowngradeResult,
  CancelReason,
  BillingCycle,
} from "@/types/billing"
import type { Plan, Feature, Addon } from "@/types/reference"

// ── Queries ────────────────────────────────────────────────────────────────

export function useBillingSubscription(organizationId: string) {
  return useHTTPQuery<Subscription>({
    queryKey: queryKeys.billing.subscription(organizationId),
    url: API.billing(organizationId),
    // Payment happens on a separate hosted-checkout tab, confirmed async via
    // webhook — refetch on window focus (overriding the app-wide dev-mode
    // suppression) so returning to this tab after paying shows the result
    // without a manual reload.
    options: { refetchOnWindowFocus: true },
  })
}

export function useInvoices(organizationId: string, enabled = true) {
  return useHTTPQuery<Invoice[]>({
    queryKey: queryKeys.billing.invoices(organizationId),
    url: API.billing(organizationId, "invoices"),
    options: { enabled, refetchOnWindowFocus: true },
  })
}

export function usePayments(organizationId: string) {
  return useHTTPQuery<Payment[]>({
    queryKey: queryKeys.billing.payments(organizationId),
    url: API.billing(organizationId, "payments"),
  })
}

export function useBillingHistory(organizationId: string, enabled = true) {
  return useHTTPQuery<SubscriptionHistory[]>({
    queryKey: queryKeys.billing.history(organizationId),
    url: API.billing(organizationId, "history"),
    options: { enabled },
  })
}

export function useUsage(organizationId: string) {
  return useHTTPQuery<UsageMetric[]>({
    queryKey: queryKeys.billing.usage(organizationId),
    url: API.billing(organizationId, "usage"),
  })
}

// The backend always scopes prices to exactly one currency now, resolved
// server-side from the caller's real IP (GeoIP) — never a client-supplied
// value, so there's nothing left for a caller to pass here.
export function usePlans(enabled = true) {
  return useHTTPQuery<Plan[]>({
    queryKey: queryKeys.references.plans(),
    url: API.references("plans"),
    options: { enabled },
  })
}

export function useFeatures() {
  return useHTTPQuery<Feature[]>({
    queryKey: queryKeys.references.features(),
    url: API.references("features"),
  })
}

export function useAddonsCatalog(enabled = true) {
  return useHTTPQuery<Addon[]>({
    queryKey: queryKeys.references.addons(),
    url: API.references("addons"),
    options: { enabled },
  })
}

// useOrgPlansCatalog/useOrgAddonsCatalog are the existing-subscription
// counterparts of usePlans/useAddonsCatalog: same response shape, but prices
// are scoped to the subscription's own already-fixed currency instead of the
// caller's GeoIP-resolved one, which may not match what the org is actually
// billed in (a different real IP, VPN, travel). Use these instead of
// usePlans/useAddonsCatalog wherever an organizationId already exists.
export function useOrgPlansCatalog(organizationId: string, enabled = true) {
  return useHTTPQuery<Plan[]>({
    queryKey: queryKeys.billing.plansCatalog(organizationId),
    url: API.billing(organizationId, "plans", "catalog"),
    options: { enabled },
  })
}

export function useOrgAddonsCatalog(organizationId: string, enabled = true) {
  return useHTTPQuery<Addon[]>({
    queryKey: queryKeys.billing.addonsCatalog(organizationId),
    url: API.billing(organizationId, "addons", "catalog"),
    options: { enabled },
  })
}

export function useAttachedAddons(organizationId: string) {
  return useHTTPQuery<AttachedAddon[]>({
    queryKey: queryKeys.billing.addons(organizationId),
    url: API.billing(organizationId, "addons"),
    // An addon increase is confirmed async via webhook on a separate
    // checkout tab, same as useBillingSubscription/useInvoices — refetch on
    // window focus so returning here after paying shows pending_quantity
    // folded into quantity without a manual reload.
    options: { refetchOnWindowFocus: true },
  })
}

// useInvoicePreview — omit plan/cycle for the pending-changes bar's
// current-state preview; pass both for the change-plan dialog's
// hypothetical proration preview.
export function useInvoicePreview(
  organizationId: string,
  plan?: string,
  cycle?: string,
  enabled = true
) {
  const params = new URLSearchParams()
  if (plan) params.set("plan", plan)
  if (cycle) params.set("cycle", cycle)
  const qs = params.toString()
  return useHTTPQuery<InvoicePreview>({
    queryKey: [...queryKeys.billing.preview(organizationId), plan, cycle],
    url: `${API.billing(organizationId, "preview")}${qs ? `?${qs}` : ""}`,
    options: { enabled },
  })
}

export function useEligibleCoupons(organizationId: string, enabled = true) {
  return useHTTPQuery<Coupon[]>({
    queryKey: [...queryKeys.billing.subscription(organizationId), "coupons"],
    url: API.billing(organizationId, "coupons"),
    options: { enabled },
  })
}

// Same eligibility check as useEligibleCoupons, before an organization (and
// its subscription) exist — backs the create-organization cart.
export function useEligibleCouponsForNewOrg(enabled = true) {
  return useHTTPQuery<Coupon[]>({
    queryKey: queryKeys.billing.eligibleCouponsForNewOrg(),
    url: API.eligibleCouponsForNewOrg(),
    options: { enabled },
  })
}

// ── Mutations ──────────────────────────────────────────────────────────────

export function useCancelSubscription(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<
    Subscription,
    { reason: CancelReason; details?: string }
  >({
    url: API.billing(organizationId, "cancel"),
    options: {
      onSuccess: (res) => {
        // In grace the paid period has already ended: the cancellation applies
        // within moments, through a check the API queues, which also fails what
        // is pending and suspends the organization. Billing and the
        // organization are read again once that has had time to run, twice in
        // case the first read comes too early.
        const inGrace = res.data?.status === "grace"
        toast.success(
          t(
            inGrace
              ? "billing.cancel.graceSuccessTitle"
              : "billing.subscription.cancelled"
          )
        )
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        if (inGrace) {
          for (const delay of [5000, 15000]) {
            setTimeout(() => {
              void queryClient.invalidateQueries({
                queryKey: ["billing", organizationId],
              })
              void queryClient.invalidateQueries({
                queryKey: queryKeys.organizations.detail(organizationId),
              })
              // The organizations list carries the suspension the sidebar reads.
              void queryClient.invalidateQueries({
                queryKey: queryKeys.organizations.list(),
                exact: true,
              })
            }, delay)
          }
        }
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.preview(organizationId),
        })
        // Scheduling a cancellation voids a pending renewal invoice.
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.invoices(organizationId),
        })
      },
      onError: (error) =>
        toast.error(
          parseApiError(error, t("billing.subscription.cancelFailed"))
        ),
    },
  })
}

// Resume takes a plan and cycle only to move off a plan retired from sale.
export function useResumeSubscription(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<
    Subscription,
    { plan: string; cycle: BillingCycle } | void
  >({
    url: API.billing(organizationId, "resume"),
    timeout: PROVIDER_REQUEST_TIMEOUT_MS,
    options: {
      onSuccess: (data) => {
        // Resume normally leaves the status alone until its invoice is paid. A
        // coupon covering the whole charge reactivates at once, with nothing to pay.
        toast.success(
          t(
            data.data?.status === "active"
              ? "billing.subscription.reactivated"
              : "billing.subscription.resumed"
          )
        )
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        // Resume issues the invoice that reactivates the subscription once
        // paid; refetch invoices so the banner switches to paying it.
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.invoices(organizationId),
        })
        // A Resume that moves off a retired plan records the plan change.
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.history(organizationId),
        })
      },
      onError: (error) =>
        toast.error(
          parseApiError(error, t("billing.subscription.resumeFailed"))
        ),
    },
  })
}

export function useExtendSubscription(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<
    Invoice,
    { months?: number; switch_to_annual?: boolean }
  >({
    url: API.billing(organizationId, "extend"),
    timeout: PROVIDER_REQUEST_TIMEOUT_MS,
    options: {
      onSuccess: () => {
        toast.success(t("billing.extend.toastSuccess"))
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.invoices(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.history(organizationId),
        })
      },
      onError: (error) =>
        toast.error(parseApiError(error, t("billing.extend.toastFailed"))),
    },
  })
}

export function useActivateTrialNow(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<Invoice | null>({
    url: API.billing(organizationId, "activate"),
    timeout: PROVIDER_REQUEST_TIMEOUT_MS,
    options: {
      onSuccess: (data) => {
        // No invoice in the answer means a coupon covered the whole charge.
        toast.success(
          t(
            data.data
              ? "billing.trial.activated"
              : "billing.trial.activatedCovered"
          )
        )
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.invoices(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.history(organizationId),
        })
      },
      onError: (error) =>
        toast.error(parseApiError(error, t("billing.trial.activateFailed"))),
    },
  })
}

export function useChangePlan(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPatch<
    void,
    { plan: string; cycle: string; terms_agreed: boolean }
  >({
    url: API.billing(organizationId, "plan"),
    options: {
      onSuccess: (_data, vars) => {
        toast.success(t("billing.subscription.planChanged"))
        capture("plan_changed", {
          organization_id: organizationId,
          plan: vars.plan,
          cycle: vars.cycle,
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.invoices(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.paymentLinks(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.history(organizationId),
        })
      },
      onError: (error) =>
        toast.error(
          parseApiError(error, t("billing.subscription.planChangeFailed"))
        ),
    },
  })
}

export function useDowngradeSubscription(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<
    DowngradeResult,
    {
      plan: string
      cycle: string
      preferred_member_auth_subs?: string[]
    }
  >({
    url: API.billing(organizationId, "downgrade"),
    options: {
      onSuccess: (_data, vars) => {
        toast.success(t("billing.subscription.downgradeSuccess"))
        capture("subscription_downgraded", {
          organization_id: organizationId,
          plan: vars.plan,
          cycle: vars.cycle,
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.invoices(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.paymentLinks(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.history(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.preview(organizationId),
        })
      },
      onError: (error) =>
        toast.error(
          parseApiError(error, t("billing.subscription.downgradeFailed"))
        ),
    },
  })
}

// useUndoScheduledDowngrade clears a scheduled plan downgrade before it
// applies at renewal — the live plan/cycle were never touched, so only the
// subscription (and its preview, which reads scheduled_plan) need refreshing.
export function useUndoScheduledDowngrade(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<Subscription, void>({
    url: API.billing(organizationId, "downgrade", "undo"),
    options: {
      onSuccess: () => {
        toast.success(t("billing.subscription.downgradeUndone"))
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.preview(organizationId),
        })
      },
      onError: (error) =>
        toast.error(
          parseApiError(error, t("billing.subscription.downgradeUndoFailed"))
        ),
    },
  })
}

// useUndoScheduledCancellation clears a scheduled cancellation before it
// applies at renewal — status was never touched by scheduling it, so only
// the subscription (scheduled_cancel_at) and its preview need refreshing.
export function useUndoScheduledCancellation(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<Subscription, void>({
    url: API.billing(organizationId, "cancel", "undo"),
    options: {
      onSuccess: () => {
        toast.success(t("billing.subscription.cancellationUndone"))
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.preview(organizationId),
        })
      },
      onError: (error) =>
        toast.error(
          parseApiError(error, t("billing.subscription.cancellationUndoFailed"))
        ),
    },
  })
}

export function usePaymentLinks(organizationId: string, enabled = true) {
  return useHTTPQuery<PaymentLink[]>({
    queryKey: queryKeys.billing.paymentLinks(organizationId),
    url: API.billing(organizationId, "payment-links"),
    options: { enabled },
  })
}

export function useBillingFeatures(organizationId: string) {
  return useHTTPQuery<Entitlement[]>({
    queryKey: [...queryKeys.billing.subscription(organizationId), "features"],
    url: API.billing(organizationId, "features"),
  })
}

export function useAttachAddon(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<
    AttachedAddon,
    { addon_id: string; quantity: number }
  >({
    url: API.billing(organizationId, "addons"),
    timeout: PROVIDER_REQUEST_TIMEOUT_MS,
    options: {
      onSuccess: () => {
        toast.success(t("billing.addons.attached"))
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.addons(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: [
            ...queryKeys.billing.subscription(organizationId),
            "features",
          ],
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.preview(organizationId),
        })
        // An increase on a non-trialing subscription creates a new pending
        // invoice — refresh the invoices list too, or a freshly attached
        // addon's Pay button has nothing to point at until some other
        // mutation happens to invalidate it first.
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.invoices(organizationId),
        })
      },
      onError: (error) =>
        toast.error(parseApiError(error, t("billing.addons.attachFailed"))),
    },
  })
}

export function useDetachAddon(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionDelete<void, string>({
    url: (addonId) => API.billing(organizationId, "addons", addonId),
    options: {
      onSuccess: () => {
        toast.success(t("billing.addons.detached"))
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.addons(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: [
            ...queryKeys.billing.subscription(organizationId),
            "features",
          ],
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.preview(organizationId),
        })
      },
      onError: (error) =>
        toast.error(parseApiError(error, t("billing.addons.detachFailed"))),
    },
  })
}

// useUndoScheduledAddonChange clears a scheduled addon quantity change (a
// decrease or a scheduled removal) before it applies at renewal — the live
// quantity was never touched, so this never affects the subscription's own
// query, only the addon list, its usage-driven limits, and the preview.
export function useUndoScheduledAddonChange(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<AttachedAddon, string>({
    url: (addonId) => API.billing(organizationId, "addons", addonId, "undo"),
    options: {
      onSuccess: () => {
        toast.success(t("billing.addons.scheduledChangeUndone"))
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.addons(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.usage(organizationId),
        })
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.preview(organizationId),
        })
      },
      onError: (error) =>
        toast.error(
          parseApiError(error, t("billing.addons.scheduledChangeUndoFailed"))
        ),
    },
  })
}

export function useRedeemCoupon(organizationId: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  return useHTTPActionPost<void, { code: string }>({
    url: API.billing(organizationId, "coupons", "redeem"),
    options: {
      onSuccess: () => {
        toast.success(t("billing.coupons.redeemed"))
        void queryClient.invalidateQueries({
          queryKey: queryKeys.billing.subscription(organizationId),
        })
      },
      onError: (error) =>
        toast.error(parseApiError(error, t("billing.coupons.invalidCode"))),
    },
  })
}
