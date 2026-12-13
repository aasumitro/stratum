import { useState } from "react"
import { useTranslation } from "react-i18next"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { ErrorState } from "@/components/shared/error-state"
import {
  useBillingHistory,
  useOrgAddonsCatalog,
} from "@/features/billing/hooks"
import {
  isQueryUnavailable,
  parseAddonChangeMetadata,
} from "@/features/billing/utils"
import { parseApiError } from "@/lib/api/error"
import { capitalize, timeAgo } from "@/lib/format"
import { SubscriptionHistorySheet } from "./subscription-history-sheet"

interface Props {
  organizationId: string
  isOwner: boolean
}

export function SubscriptionHistorySection({ organizationId, isOwner }: Props) {
  const { t } = useTranslation()
  const [showSheet, setShowSheet] = useState(false)
  const historyQuery = useBillingHistory(organizationId, isOwner)
  const addonsQuery = useOrgAddonsCatalog(organizationId, isOwner)
  const { data, isPending: isLoading } = historyQuery
  const { data: addonsData } = addonsQuery
  const unavailable = [historyQuery, addonsQuery].filter(isQueryUnavailable)

  if (!isOwner) return null

  if (isLoading) {
    return (
      <div className="flex-1 space-y-2">
        <Skeleton className="h-4 w-24" />
        <Skeleton className="h-4 w-full" />
      </div>
    )
  }

  if (unavailable.length) {
    return (
      <div className="flex-1 space-y-2">
        <p className="text-sm font-medium text-muted-foreground">
          {t("billing.history.title")}
        </p>
        <ErrorState
          message={parseApiError(
            unavailable[0].error,
            t("errors.stateDefaultMessage")
          )}
          onRetry={() => unavailable.forEach((q) => void q.refetch())}
          retrying={unavailable.some((q) => q.isFetching)}
        />
      </div>
    )
  }

  const history = data?.data ?? []
  const latest = history[0]
  if (!latest) return null

  const name = latest.changed_by_name
  const timeAgoLabel = timeAgo(latest.changed_at)
  let summary: string | null = null
  switch (latest.action) {
    case "upgrade":
    case "downgrade": {
      const cycleChanged =
        latest.from_cycle &&
        latest.to_cycle &&
        latest.from_cycle !== latest.to_cycle
      const planChanged = latest.from_plan !== latest.to_plan
      summary =
        !planChanged && cycleChanged
          ? t("billing.history.summaryCycleChange", {
              name,
              fromCycle: capitalize(latest.from_cycle!),
              toCycle: capitalize(latest.to_cycle!),
              timeAgo: timeAgoLabel,
            })
          : t("billing.history.summaryChange", {
              name,
              fromPlan: latest.from_plan ? capitalize(latest.from_plan) : "—",
              toPlan: latest.to_plan ? capitalize(latest.to_plan) : "—",
              timeAgo: timeAgoLabel,
            })
      break
    }
    case "trial":
    case "activate":
      summary = t("billing.history.summaryStart", {
        name,
        toPlan: latest.to_plan ? capitalize(latest.to_plan) : "—",
        timeAgo: timeAgoLabel,
      })
      break
    case "cancel":
      summary = t("billing.history.summaryCancel", {
        name,
        timeAgo: timeAgoLabel,
      })
      break
    case "resume":
      summary = t("billing.history.summaryResume", {
        name,
        timeAgo: timeAgoLabel,
      })
      break
    case "expire":
      summary = t("billing.history.summaryExpire", {
        name,
        timeAgo: timeAgoLabel,
      })
      break
    case "extend":
      summary = t("billing.history.summaryExtend", {
        name,
        timeAgo: timeAgoLabel,
      })
      break
    case "grace":
      summary = t("billing.history.summaryGrace", { timeAgo: timeAgoLabel })
      break
    case "addon_change": {
      const meta = parseAddonChangeMetadata(latest.metadata)
      if (meta) {
        const addonName =
          addonsData?.data?.find((a) => a.id === meta.addon_id)?.name ??
          meta.addon_id
        summary = t("billing.history.summaryAddonChange", {
          name,
          addonName,
          fromQuantity: meta.from_quantity,
          toQuantity: meta.to_quantity,
          timeAgo: timeAgoLabel,
        })
      }
      break
    }
  }
  if (!summary) return null

  return (
    <div className="flex-1 space-y-2">
      <p className="text-sm font-medium text-muted-foreground">
        {t("billing.history.title")}
      </p>
      <p className="text-sm text-muted-foreground">{summary}</p>
      <Button
        variant="link"
        className="h-auto w-fit p-0 text-sm"
        onClick={() => setShowSheet(true)}
      >
        {t("billing.history.viewFull")}
      </Button>
      <SubscriptionHistorySheet
        organizationId={organizationId}
        open={showSheet}
        onOpenChange={setShowSheet}
      />
    </div>
  )
}
