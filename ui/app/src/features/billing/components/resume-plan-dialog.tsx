import { Suspense, lazy, useState } from "react"
import { useTranslation } from "react-i18next"
import { IconLoader2 } from "@tabler/icons-react"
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
import {
  useOrgPlansCatalog,
  useResumeSubscription,
} from "@/features/billing/hooks"
import { formatPrice, isQueryUnavailable } from "@/features/billing/utils"
import type { BillingCycle, Subscription } from "@/types/billing"
import { cn } from "@/lib/ui"

// Only entered for a lower plan, kept out of this dialog's chunk.
const DowngradeWizard = lazy(() =>
  import("./downgrade-wizard").then((m) => ({ default: m.DowngradeWizard }))
)

interface Props {
  organizationId: string
  subscription: Subscription
  open: boolean
  onOpenChange: (open: boolean) => void
}

// An ended subscription on a plan retired from sale resumes on a plan on sale
// instead: the owner picks one, and Resume invoices it at that plan's price. A
// lower plan goes through the downgrade wizard, which resolves the members over
// its limit; Resume then works as usual, its plan being on sale.
export function ResumePlanDialog({
  organizationId,
  subscription: sub,
  open,
  onOpenChange,
}: Props) {
  const { t } = useTranslation()
  const startCycle = sub.scheduled_cycle ?? sub.cycle
  const [cycle, setCycle] = useState<BillingCycle>(startCycle)
  const [selectedPlan, setSelectedPlan] = useState("")
  const [downgrading, setDowngrading] = useState(false)
  const plansQuery = useOrgPlansCatalog(organizationId, open)
  const { mutate: resume, isPending: resuming } =
    useResumeSubscription(organizationId)

  const catalog = plansQuery.data?.data ?? []
  // The plan Resume would price: the scheduled one, else the current one.
  const leavingId = sub.scheduled_plan ?? sub.plan
  const leaving = catalog.find((p) => p.id === leavingId)
  // The catalog falls back to USD for a plan with no price in the
  // subscription's currency, which Resume would refuse: only its own counts.
  const plans = catalog
    .filter((p) => p.active && (p.prices[sub.currency]?.[cycle] ?? 0) > 0)
    .sort((a, b) => a.sort_order - b.sort_order)
  const selected = plans.find((p) => p.id === selectedPlan)
  const isLower =
    !!selected && !!leaving && selected.sort_order < leaving.sort_order

  function handleOpenChange(v: boolean) {
    if (!v) {
      setSelectedPlan("")
      setCycle(startCycle)
      setDowngrading(false)
    }
    onOpenChange(v)
  }

  if (downgrading) {
    return (
      <Suspense fallback={null}>
        <DowngradeWizard
          organizationId={organizationId}
          open={open}
          onOpenChange={handleOpenChange}
          targetPlan={selectedPlan}
          targetCycle={cycle}
          currentPlan={sub.plan}
          currentCycle={sub.cycle}
          currentPeriodEnd={sub.period_end}
          currency={sub.currency}
          subscriptionStatus={sub.status}
          onBackToPlans={() => setDowngrading(false)}
        />
      </Suspense>
    )
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("billing.resumePlan.title")}</DialogTitle>
          <DialogDescription>
            {t("billing.resumePlan.description", {
              plan: leaving?.name ?? leavingId,
            })}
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

        {plansQuery.isPending ? (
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
        ) : plans.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            {t("billing.resumePlan.noPlans")}
          </p>
        ) : (
          <div className="flex flex-col gap-1.5">
            {plans.map((plan) => (
              <label
                key={plan.id}
                className={cn(
                  "flex cursor-pointer items-center gap-3 rounded-lg border p-3 text-sm transition-colors",
                  selectedPlan === plan.id
                    ? "border-primary bg-primary/5"
                    : "hover:bg-accent/50"
                )}
              >
                <input
                  type="radio"
                  name="resume-plan"
                  className="accent-primary"
                  checked={selectedPlan === plan.id}
                  onChange={() => setSelectedPlan(plan.id)}
                />
                <div className="flex flex-1 items-center justify-between gap-2">
                  <span className="font-medium">{plan.name}</span>
                  <span className="text-muted-foreground">
                    {formatPrice(
                      plan.prices[sub.currency][cycle],
                      sub.currency,
                      cycle,
                      t
                    )}
                  </span>
                </div>
              </label>
            ))}
          </div>
        )}

        {isLower && (
          <p className="rounded-lg bg-muted p-3 text-sm text-muted-foreground">
            {t("billing.resumePlan.lowerNote")}
          </p>
        )}

        <DialogFooter>
          <Button variant="outline" onClick={() => handleOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          <Button
            disabled={!selected || resuming}
            onClick={() =>
              isLower
                ? setDowngrading(true)
                : resume(
                    { plan: selectedPlan, cycle },
                    { onSuccess: () => handleOpenChange(false) }
                  )
            }
          >
            {resuming && (
              <IconLoader2 data-icon="inline-start" className="animate-spin" />
            )}
            {isLower ? t("common.continue") : t("billing.resumePlan.confirm")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
