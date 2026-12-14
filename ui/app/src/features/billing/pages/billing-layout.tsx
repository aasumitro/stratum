import { useState } from "react"
import { Outlet, useParams } from "@tanstack/react-router"
import { useTranslation } from "react-i18next"
import { IconLoader2 } from "@tabler/icons-react"
import { Banner } from "@/components/shared/banner"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { usePermissions } from "@/hooks/use-permissions"
import {
  useBillingSubscription,
  useInvoices,
  useOrgPlansCatalog,
  usePaymentLinks,
  useResumeSubscription,
} from "@/features/billing/hooks"
import { processingInvoiceIds } from "@/features/billing/utils"
import { PendingChangesBar } from "@/features/billing/components/pending-changes-bar"
import { ResumePlanDialog } from "@/features/billing/components/resume-plan-dialog"
import { computeDunningBanners } from "@/features/billing/dunning-banners"

// Billing is a single page (Plan, Usage, Invoices, add-ons) — viewable with
// billing.view: admin+, or a member holding it through a custom role (a plain
// member shouldn't know billing exists at all, see PERMISSION_MATRIX);
// mutations are further narrowed to owner-only (the API's own RBAC is what
// actually enforces this). A caller without it who hits this route directly
// by URL is redirected by organization-layout.tsx's effect. Until the role
// and any grants are known this shows a placeholder, never the page.
export function BillingLayout() {
  const { t } = useTranslation()
  const { organizationId } = useParams({ strict: false }) as {
    organizationId: string
  }
  const { role, accessPending, isOwner, canViewBilling, hasPendingInvoice } =
    usePermissions()

  const { data: subData } = useBillingSubscription(organizationId)
  // Every role that can view Billing gets the same state banner, so the
  // invoices behind it load for every role (the API lets any member read them).
  const { data: invoicesData, isLoading: invoicesLoading } =
    useInvoices(organizationId)
  const { data: linksData, isLoading: linksLoading } =
    usePaymentLinks(organizationId)
  const sub = subData?.data
  const { mutate: resume, isPending: resuming } =
    useResumeSubscription(organizationId)
  // Resume prices the scheduled plan, else the current one. When that plan is
  // retired from sale (listed inactive, or not listed at all), the owner picks
  // a plan on sale to resume on instead.
  const ended = sub?.status === "expired" || sub?.status === "cancelled"
  const plansQuery = useOrgPlansCatalog(organizationId, isOwner && ended)
  const resumePlanId = sub?.scheduled_plan ?? sub?.plan
  const resumePlan = plansQuery.data?.data?.find((p) => p.id === resumePlanId)
  const resumePlanRetired = plansQuery.isSuccess && !resumePlan?.active
  const [pickPlan, setPickPlan] = useState(false)

  if (!canViewBilling) {
    return role === undefined || accessPending ? (
      <Skeleton className="h-64 w-full rounded-xl" />
    ) : null
  }

  // The banner depends on whether a payment is on its way, so it waits for the
  // invoices and payment links rather than first showing an action that would
  // be refused.
  const dunningBanners = computeDunningBanners(
    invoicesLoading || linksLoading ? undefined : (sub ?? undefined),
    invoicesData?.data ?? [],
    t,
    processingInvoiceIds(linksData?.data ?? [])
  ).map((b) => ({
    ...b,
    action:
      b.id === "dunning-past-due" ||
      b.id === "dunning-expired" ||
      b.id === "dunning-grace" ? (
        // Invoices live inline on this same page — a plain in-page
        // anchor to the Invoices card instead of a route Link, which
        // would just navigate to the page it's already rendered on.
        <a href="#billing-invoices" className="text-sm font-medium underline">
          {t("billing.dunning.payAction")}
        </a>
      ) : b.id === "dunning-expired-resume" && isOwner ? (
        <Button
          size="sm"
          variant="outline"
          disabled={resuming || plansQuery.isPending}
          onClick={() => (resumePlanRetired ? setPickPlan(true) : resume())}
        >
          {resuming && (
            <IconLoader2 data-icon="inline-start" className="animate-spin" />
          )}
          {t("billing.states.resumeGetLink")}
        </Button>
      ) : undefined,
  }))

  return (
    <div className="flex flex-col gap-6">
      {/* The one banner for the subscription's state on this page —
          organization-layout.tsx steps its billing banners aside here.
          Non-owner note is shown once, in context, where the mutation
          button it explains the absence of would be — see
          SubscriptionCard's header — not repeated page-wide here. */}
      <Banner banners={dunningBanners} />
      {/* Kept mounted while open: a downgrade inside it puts the subscription
          on a plan on sale, and its wizard still has a step to show. */}
      {sub && (resumePlanRetired || pickPlan) && (
        <ResumePlanDialog
          organizationId={organizationId}
          subscription={sub}
          open={pickPlan}
          onOpenChange={setPickPlan}
        />
      )}
      {/* expired/cancelled/past_due/grace already have a dunning banner
          above with the action that resolves them; a second bar would repeat
          the same state. */}
      {sub?.status !== "expired" &&
        sub?.status !== "cancelled" &&
        sub?.status !== "past_due" &&
        sub?.status !== "grace" && (
          <PendingChangesBar
            organizationId={organizationId}
            nextInvoiceDate={sub?.period_end ?? sub?.trial_end}
            isOwner={isOwner}
            hasPendingInvoice={hasPendingInvoice}
          />
        )}
      <Outlet />
    </div>
  )
}
