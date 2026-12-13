import { Suspense, lazy, useState } from "react"
import { useTranslation } from "react-i18next"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { ErrorState } from "@/components/shared/error-state"
import { parseApiError } from "@/lib/api/error"
import { useOrgPlansCatalog, useInvoicePreview } from "@/features/billing/hooks"
import { usePermissions } from "@/hooks/use-permissions"
import { formatPrice, isQueryUnavailable } from "@/features/billing/utils"
import type { BillingCycle, SubscriptionStatus } from "@/types/billing"
import { cn } from "@/lib/ui"
import { InvoicePreviewNote } from "./invoice-preview-note"
import { downgradeAppliesNow } from "@/features/billing/scheduled-change"

function formatDate(s?: string) {
  if (!s) return "—"
  return new Date(s).toLocaleDateString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
  })
}

// Only entered once the user picks a downgrade/upgrade target and hits
// Continue — kept out of this dialog's chunk so opening the plan picker
// itself doesn't pull either wizard in.
const DowngradeWizard = lazy(() =>
  import("./downgrade-wizard").then((m) => ({ default: m.DowngradeWizard }))
)
const UpgradeWizard = lazy(() =>
  import("./upgrade-wizard").then((m) => ({ default: m.UpgradeWizard }))
)

interface Props {
  organizationId: string
  currentPlan: string
  currentCycle: BillingCycle
  currentPeriodEnd?: string
  currency: string
  subscriptionStatus: SubscriptionStatus
  open: boolean
  onOpenChange: (open: boolean) => void
}

// Change plan is PATCH plan; proration converts remaining value to
// TIME (period end moves, no charge/refund today), never the other way
// around. The dialog states that explicitly so users don't expect a
// refund/charge, backed by a real preview (GET .../billing/preview) instead
// of recomputing the proration math client-side — this is the same
// prorate() the backend actually charges with, so it can't drift.
export function PlanSelector({
  organizationId,
  currentPlan,
  currentCycle,
  currentPeriodEnd,
  currency,
  subscriptionStatus,
  open,
  onOpenChange,
}: Props) {
  const { t } = useTranslation()
  const [cycle, setCycle] = useState<BillingCycle>(currentCycle)
  const [selectedPlan, setSelectedPlan] = useState(currentPlan)

  const { hasPendingInvoice, hasBlockingInvoice } = usePermissions()
  const plansQuery = useOrgPlansCatalog(organizationId)
  const { data, isPending: isLoading } = plansQuery

  const plans = (data?.data ?? [])
    .filter((p) => p.active)
    .sort((a, b) => a.sort_order - b.sort_order)
  const selected = plans.find((p) => p.id === selectedPlan)
  // The current plan may be retired from sale: it is not offered, but a move
  // off it still compares against it (a lower plan is a downgrade).
  const current = (data?.data ?? []).find((p) => p.id === currentPlan)
  // The API always scopes prices down to one, server-resolved currency —
  // read it back from the data itself for display, rather than the
  // `currency` prop, so this never depends on the two staying in sync.
  const displayCurrency = Object.keys(plans[0]?.prices ?? {})[0] ?? currency

  const isChanging = selectedPlan !== currentPlan || cycle !== currentCycle
  const isDowngrade =
    selected && current && selected.sort_order < current.sort_order
  // In grace the renewal is overdue: a higher plan or another cycle waits
  // until it is paid. A downgrade still works and reprices the renewal.
  const graceLocked =
    subscriptionStatus === "grace" && isChanging && !isDowngrade

  const [showDowngradeWizard, setShowDowngradeWizard] = useState(false)
  const [showUpgradeWizard, setShowUpgradeWizard] = useState(false)
  const previewQuery = useInvoicePreview(
    organizationId,
    selectedPlan,
    cycle,
    open && isChanging && selectedPlan !== "custom"
  )
  const { data: previewData, isFetching: previewLoading } = previewQuery
  const preview = previewData?.data

  function reset() {
    setSelectedPlan(currentPlan)
    setCycle(currentCycle)
    setShowDowngradeWizard(false)
    setShowUpgradeWizard(false)
  }

  // Every close path (X/escape, footer Cancel, a wizard's own Done/close)
  // must go through this so PlanSelector's own state — which wizard step
  // to show, the in-progress plan/cycle selection — never survives into
  // the next time the modal is opened.
  function handleOpenChange(v: boolean) {
    if (!v) reset()
    onOpenChange(v)
  }

  // Deliberately not re-checking isDowngrade/isChanging here: they're only
  // meant to gate *entry* into a wizard (see where setShowDowngradeWizard/
  // setShowUpgradeWizard(true) are called below). Once a wizard is open, a
  // successful change updates currentPlan/currentCycle via query
  // invalidation, which flips these on the very next render — re-checking
  // them here would unmount the wizard out from under itself before its own
  // success step ever gets a chance to render.
  if (showDowngradeWizard) {
    return (
      <Suspense fallback={null}>
        <DowngradeWizard
          organizationId={organizationId}
          open={open}
          onOpenChange={handleOpenChange}
          targetPlan={selectedPlan}
          targetCycle={cycle}
          currentPlan={currentPlan}
          currentCycle={currentCycle}
          currentPeriodEnd={currentPeriodEnd}
          currency={currency}
          subscriptionStatus={subscriptionStatus}
          onBackToPlans={() => setShowDowngradeWizard(false)}
        />
      </Suspense>
    )
  }

  if (showUpgradeWizard) {
    return (
      <Suspense fallback={null}>
        <UpgradeWizard
          organizationId={organizationId}
          open={open}
          onOpenChange={handleOpenChange}
          targetPlan={selectedPlan}
          targetCycle={cycle}
          currentPlan={currentPlan}
          currentCycle={currentCycle}
          currentPeriodEnd={currentPeriodEnd}
          currency={currency}
          onBackToPlans={() => setShowUpgradeWizard(false)}
        />
      </Suspense>
    )
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("billing.plans.changePlanTitle")}</DialogTitle>
          <DialogDescription>
            {/* With the current period still unpaid there is no paid time
                to convert: the change restarts the period on the new plan
                and reissues the unpaid invoice at its price. */}
            {hasBlockingInvoice
              ? t("billing.plans.changePlanDescriptionUnpaid")
              : t("billing.plans.changePlanDescription")}
          </DialogDescription>
        </DialogHeader>

        <div className="flex items-center justify-end">
          <div className="flex rounded-lg border p-0.5 text-xs">
            {(["monthly", "yearly"] as BillingCycle[]).map((c) => (
              <button
                key={c}
                onClick={() => setCycle(c)}
                className={cn(
                  "rounded-md px-3 py-1 font-medium capitalize transition-colors",
                  cycle === c
                    ? "bg-primary text-primary-foreground"
                    : "text-muted-foreground hover:text-foreground"
                )}
              >
                {t(`billing.plans.${c}`)}
              </button>
            ))}
          </div>
        </div>

        {isLoading ? (
          <div className="flex flex-col gap-2">
            {[1, 2, 3].map((i) => (
              <Skeleton key={i} className="h-10 w-full" />
            ))}
          </div>
        ) : isQueryUnavailable(plansQuery) ? (
          <ErrorState
            message={parseApiError(
              plansQuery.error,
              t("errors.stateDefaultMessage")
            )}
            onRetry={() => void plansQuery.refetch()}
            retrying={plansQuery.isFetching}
          />
        ) : (
          <div className="flex flex-col gap-1.5">
            {plans.map((plan) => {
              const isCustom = plan.id === "custom"
              const isCurrent = plan.id === currentPlan
              const prices = plan.prices[displayCurrency]
              const amount = prices
                ? cycle === "monthly"
                  ? prices.monthly
                  : prices.yearly
                : 0
              return (
                <label
                  key={plan.id}
                  className={cn(
                    "flex cursor-pointer items-center gap-3 rounded-lg border p-3 text-sm transition-colors",
                    selectedPlan === plan.id
                      ? "border-primary bg-primary/5"
                      : "hover:bg-accent/50",
                    isCustom && "cursor-default"
                  )}
                >
                  <input
                    type="radio"
                    name="plan"
                    className="accent-primary"
                    checked={selectedPlan === plan.id}
                    disabled={isCustom}
                    onChange={() => setSelectedPlan(plan.id)}
                  />
                  <div className="flex flex-1 items-center justify-between gap-2">
                    <span className="font-medium">{plan.name}</span>
                    {isCustom ? (
                      <span className="text-muted-foreground">
                        {t("billing.plans.contactUs")}
                      </span>
                    ) : (
                      <span className="text-muted-foreground">
                        {formatPrice(amount, displayCurrency, cycle, t)}
                      </span>
                    )}
                  </div>
                  {isCurrent && (
                    <span className="rounded-full bg-muted px-2 py-0.5 text-xs font-medium text-muted-foreground">
                      {t("billing.plans.currentPlan")}
                    </span>
                  )}
                </label>
              )
            })}
          </div>
        )}

        {graceLocked && (
          <p className="rounded-lg bg-muted p-3 text-sm text-muted-foreground">
            {t("billing.plans.graceLocked")}
          </p>
        )}
        {isChanging &&
          !graceLocked &&
          selectedPlan !== "custom" &&
          (isDowngrade && !downgradeAppliesNow(subscriptionStatus) ? (
            <p className="rounded-lg bg-muted p-3 text-sm text-muted-foreground">
              <b className="text-foreground">
                {t("billing.plans.noChargeToday")}
              </b>{" "}
              {subscriptionStatus === "grace"
                ? t("billing.downgrade.graceReviewNote")
                : t("billing.downgrade.scheduledReviewNote", {
                    date: formatDate(currentPeriodEnd),
                  })}
            </p>
          ) : (
            <InvoicePreviewNote
              preview={preview}
              loading={previewLoading}
              currentPeriodEnd={currentPeriodEnd}
              planName={selected?.name ?? selectedPlan}
              hasPendingInvoice={hasPendingInvoice}
              unavailable={isQueryUnavailable(previewQuery)}
              onRetry={() => void previewQuery.refetch()}
            />
          ))}

        <DialogFooter>
          <Button variant="outline" onClick={() => handleOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          <Button
            disabled={
              !isChanging ||
              graceLocked ||
              selectedPlan === "custom" ||
              !selected
            }
            onClick={() => {
              if (isDowngrade) {
                setShowDowngradeWizard(true)
              } else {
                setShowUpgradeWizard(true)
              }
            }}
          >
            {t("common.continue")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
