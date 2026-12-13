import { useState } from "react"
import { useTranslation } from "react-i18next"
import { IconChevronDown, IconFileInvoice } from "@tabler/icons-react"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import { ErrorState } from "@/components/shared/error-state"
import { SearchBar } from "@/components/shared/search-bar"
import { PdfButton } from "@/features/billing/components/pdf-button"
import { PreviewButton } from "@/features/billing/components/preview-button"
import { PayButton } from "@/features/billing/components/pay-button"
import {
  useBillingSubscription,
  useInvoices,
  usePaymentLinks,
  usePayments,
} from "@/features/billing/hooks"
import {
  isQueryUnavailable,
  latePaymentOnItsWay,
  paymentInProgress,
  processingInvoiceIds,
} from "@/features/billing/utils"
import { usePermissions } from "@/hooks/use-permissions"
import { parseApiError } from "@/lib/api/error"
import { formatMoney } from "@/lib/format"
import { cn } from "@/lib/ui"

const STATUS_BADGE: Record<string, string> = {
  paid: "bg-emerald-500/10 text-emerald-600",
  pending: "bg-amber-500/10 text-amber-600",
  failed: "bg-destructive/10 text-destructive",
  void: "bg-muted text-muted-foreground",
}

const PAYMENT_STATUS_BADGE: Record<string, string> = {
  paid: "bg-emerald-500/10 text-emerald-600",
  pending: "bg-amber-500/10 text-amber-600",
  failed: "bg-destructive/10 text-destructive",
}

function formatDate(s: string) {
  return new Date(s).toLocaleDateString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
  })
}

interface Props {
  organizationId: string
}

// Owns its own owner-gating (invoices are only visible to the org owner —
// the API's own RBAC is what actually enforces this, this just avoids an
// empty/erroring fetch for members).
export function InvoicesTable({ organizationId }: Props) {
  const { t } = useTranslation()
  const { isOwner } = usePermissions()
  const [statusFilter, setStatusFilter] = useState("all")
  const [search, setSearch] = useState("")
  const [expandedId, setExpandedId] = useState<string | null>(null)
  const invoicesQuery = useInvoices(organizationId, isOwner)
  const linksQuery = usePaymentLinks(organizationId)
  const paymentsQuery = usePayments(organizationId)
  const { data, isPending: isLoading } = invoicesQuery
  const { data: linksData, isPending: linksLoading } = linksQuery
  const { data: paymentsData } = paymentsQuery
  const allPayments = paymentsData?.data ?? []
  const paymentsByInvoice = new Map<string, typeof allPayments>()
  for (const p of allPayments) {
    paymentsByInvoice.set(p.invoice_id, [
      ...(paymentsByInvoice.get(p.invoice_id) ?? []),
      p,
    ])
  }
  const allInvoices = data?.data ?? []
  const query = search.trim().toLowerCase()
  const invoices = allInvoices
    .filter((inv) => statusFilter === "all" || inv.status === statusFilter)
    .filter(
      (inv) =>
        !query || (inv.invoice_number ?? "").toLowerCase().includes(query)
    )

  // A pending invoice with an already-open (unexpired, unpaid) link
  // shows "awaiting payment" instead of a fresh Pay button, until the
  // webhook confirms and flips the invoice to paid.
  const openLinkByInvoice = new Set(
    (linksData?.data ?? [])
      .filter((l) => l.status === "pending")
      .map((l) => l.invoice_id)
  )
  // A payment already on its way blocks paying every pending invoice of the
  // subscription until it settles. On an ended subscription so does the payment
  // of the renewal its end closed (it brings the subscription back itself), which
  // in practice blocks the Resume invoice.
  const subQuery = useBillingSubscription(organizationId)
  const { data: subData, isPending: subLoading } = subQuery
  const unavailable = [
    invoicesQuery,
    linksQuery,
    paymentsQuery,
    subQuery,
  ].filter(isQueryUnavailable)
  const ended =
    subData?.data?.status === "expired" || subData?.data?.status === "cancelled"
  const processing = processingInvoiceIds(linksData?.data ?? [])
  const payBlocked =
    paymentInProgress(allInvoices, processing) ||
    (ended && latePaymentOnItsWay(allInvoices, processing))
  return (
    <Card id="billing-invoices" className="scroll-mt-6">
      <CardHeader className="flex flex-col gap-4 space-y-0 pb-4 sm:flex-row sm:items-center sm:justify-between">
        <CardTitle>{t("billing.invoices.title")}</CardTitle>
        {isOwner && !!allInvoices.length && (
          <div className="flex w-full items-center gap-2 sm:w-auto">
            <SearchBar
              value={search}
              onChange={setSearch}
              placeholder={t("billing.invoices.searchPlaceholder")}
              autoFocusShortcut={false}
              className="flex-1 sm:w-48 sm:flex-none md:w-64 lg:w-80"
            />
            <Select
              value={statusFilter}
              onValueChange={(v) => setStatusFilter(v ?? "all")}
            >
              <SelectTrigger className="h-9 w-[100px] sm:h-9 sm:w-32">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">
                  {t("billing.invoices.statusAll")}
                </SelectItem>
                <SelectItem value="pending">
                  {t("billing.invoices.statusPending")}
                </SelectItem>
                <SelectItem value="paid">
                  {t("billing.invoices.statusPaid")}
                </SelectItem>
                <SelectItem value="failed">
                  {t("billing.invoices.statusFailed")}
                </SelectItem>
                <SelectItem value="void">
                  {t("billing.invoices.statusVoid")}
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
        )}
      </CardHeader>
      <CardContent>
        {!isOwner ? (
          <p className="text-sm text-muted-foreground">
            {t("billing.invoicesOwnerOnlyNote")}
          </p>
        ) : isLoading ? (
          <div className="flex flex-col gap-2">
            {[1, 2, 3].map((i) => (
              <Skeleton key={i} className="h-16 w-full" />
            ))}
          </div>
        ) : unavailable.length ? (
          <ErrorState
            message={parseApiError(
              unavailable[0].error,
              t("errors.stateDefaultMessage")
            )}
            onRetry={() => unavailable.forEach((q) => void q.refetch())}
            retrying={unavailable.some((q) => q.isFetching)}
          />
        ) : !allInvoices.length ? (
          <p className="text-sm text-muted-foreground">
            {t("billing.invoices.noInvoices")}
          </p>
        ) : !invoices.length ? (
          <p className="text-sm text-muted-foreground">
            {t("billing.invoices.noResults")}
          </p>
        ) : (
          <div className="flex flex-col gap-3">
            {invoices.map((inv) => {
              const isActive = inv.status === "pending" || inv.status === "paid"
              const invPayments = paymentsByInvoice.get(inv.id) ?? []
              const isExpanded = expandedId === inv.id
              // Preview/Download only ever apply to an active invoice (a
              // real generated PDF exists) — expanding must stay possible
              // even with zero payment attempts yet, or those actions
              // would be unreachable for a freshly-created pending invoice.
              const expandable = isActive || invPayments.length > 0
              // A compact 2-line row, not a 3-4 line stack: line 1 is
              // invoice number + amount/status together (so amount never
              // has to sit in its own block below), line 2 is metadata that
              // never wraps to a 3rd line — the kind tag folds away below
              // sm: (content-priority: date and due date matter more than
              // the invoice's kind) instead of pushing the row taller.
              const rowMain = (
                <div className="flex min-w-0 flex-1 items-center gap-3">
                  <div
                    className={cn(
                      "flex size-9 shrink-0 items-center justify-center rounded-full",
                      STATUS_BADGE[inv.status] ??
                        "bg-muted text-muted-foreground"
                    )}
                  >
                    <IconFileInvoice className="size-4" />
                  </div>
                  {expandable && (
                    <IconChevronDown
                      className={cn(
                        "size-4 shrink-0 text-muted-foreground transition-transform",
                        isExpanded ? "rotate-180" : ""
                      )}
                    />
                  )}
                  <div className="flex min-w-0 flex-1 items-center justify-between gap-2">
                    <div className="flex min-w-0 flex-col gap-1">
                      <p className="min-w-0 truncate font-mono text-xs text-muted-foreground">
                        {inv.invoice_number ?? "—"}
                      </p>
                      <div className="flex items-center gap-x-2 overflow-hidden text-sm text-nowrap text-muted-foreground">
                        <span className="shrink-0">
                          {formatDate(inv.created_at)}
                        </span>
                        {inv.kind !== "subscription" && (
                          <span className="hidden shrink-0 rounded-full bg-muted px-1.5 py-0.5 text-[10px] font-medium tracking-wide uppercase sm:inline">
                            {t(`billing.invoices.kind.${inv.kind}`)}
                          </span>
                        )}
                        {inv.status === "pending" && inv.due_at && (
                          <span className="hidden truncate sm:inline-block">
                            {t("billing.invoices.dueLabel", {
                              date: formatDate(inv.due_at),
                            })}
                          </span>
                        )}
                      </div>
                    </div>

                    <div className="flex shrink-0 items-center gap-2">
                      <span
                        className={cn(
                          "text-sm font-semibold",
                          inv.status === "pending" && "hidden sm:inline-block"
                        )}
                      >
                        {formatMoney(inv.amount_cents, inv.currency)}
                      </span>
                      <span
                        className={cn(
                          "rounded-full px-2 py-0.5 text-xs font-medium capitalize",
                          STATUS_BADGE[inv.status] ?? ""
                        )}
                      >
                        {inv.status}
                      </span>
                    </div>
                  </div>
                </div>
              )
              return (
                <div
                  key={inv.id}
                  className={cn(
                    "overflow-hidden rounded-lg border border-border transition-colors",
                    !isActive && "opacity-50",
                    expandable && "hover:bg-muted/50"
                  )}
                >
                  <div className="flex flex-col p-1 sm:flex-row sm:items-center sm:justify-between sm:gap-3">
                    {expandable ? (
                      <button
                        type="button"
                        aria-expanded={isExpanded}
                        onClick={() =>
                          setExpandedId(isExpanded ? null : inv.id)
                        }
                        className="min-w-0 rounded-md p-3 text-left focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none sm:flex-1"
                      >
                        {rowMain}
                      </button>
                    ) : (
                      <div className="min-w-0 p-3 sm:flex-1">{rowMain}</div>
                    )}
                    {inv.status === "pending" && (
                      <div className="flex items-center justify-between gap-3 px-3 pb-3 sm:justify-end sm:gap-1 sm:p-3">
                        <span className="shrink-0 text-sm font-semibold sm:hidden">
                          {formatMoney(inv.amount_cents, inv.currency)}
                        </span>
                        <div className="flex items-center justify-end gap-1">
                          {processing.has(inv.id) ? (
                            <span className="rounded-full bg-blue-500/10 px-2 py-0.5 text-xs font-medium text-blue-600 dark:text-blue-400">
                              {t("billing.invoices.paymentProcessing")}
                            </span>
                          ) : payBlocked ? (
                            <span className="text-xs text-muted-foreground">
                              {t("billing.invoices.waitingForPayment")}
                            </span>
                          ) : linksLoading || subLoading ? null : (
                            <PayButton
                              invoiceId={inv.id}
                              organizationId={organizationId}
                              amountCents={inv.amount_cents}
                              currency={inv.currency}
                              awaitingPayment={openLinkByInvoice.has(inv.id)}
                            />
                          )}
                        </div>
                      </div>
                    )}
                  </div>
                  {isExpanded && expandable && (
                    <div className="divide-y divide-border border-t border-border bg-muted/30">
                      {invPayments.map((p, idx) => {
                        const isLast = idx === invPayments.length - 1
                        return (
                          <div
                            key={p.id}
                            className="grid grid-cols-1 gap-4 p-4 sm:grid-cols-2"
                          >
                            <div>
                              <p className="text-xs font-medium text-muted-foreground uppercase">
                                {t("billing.payments.referenceCol")}
                              </p>
                              <p className="mt-1 font-mono text-sm">
                                {p.external_id ?? "—"}
                              </p>
                            </div>
                            <div>
                              <p className="text-xs font-medium text-muted-foreground uppercase">
                                {t("billing.payments.providerCol")}
                              </p>
                              <p className="mt-1 text-sm capitalize">
                                {p.provider}
                              </p>
                            </div>
                            <div>
                              <p className="text-xs font-medium text-muted-foreground uppercase">
                                {t("billing.payments.amountCol")}
                              </p>
                              <p className="mt-1 text-sm font-medium">
                                {formatMoney(p.amount_cents, p.currency)}
                              </p>
                            </div>
                            <div>
                              <p className="text-xs font-medium text-muted-foreground uppercase">
                                {t("billing.payments.statusCol")}
                              </p>
                              <p className="mt-1">
                                <span
                                  className={cn(
                                    "rounded-full px-2 py-0.5 text-xs font-medium capitalize",
                                    PAYMENT_STATUS_BADGE[p.status] ??
                                      "bg-muted text-muted-foreground"
                                  )}
                                >
                                  {p.status}
                                </span>
                              </p>
                            </div>
                            <div>
                              <p className="text-xs font-medium text-muted-foreground uppercase">
                                {t("billing.payments.dateCol")}
                              </p>
                              <p className="mt-1 text-sm">
                                {formatDate(p.paid_at)}
                              </p>
                            </div>
                            {isLast && isActive && (
                              <div className="col-span-full flex items-center justify-end gap-1">
                                <PreviewButton
                                  invoiceId={inv.id}
                                  organizationId={organizationId}
                                />
                                <PdfButton
                                  invoiceId={inv.id}
                                  organizationId={organizationId}
                                />
                              </div>
                            )}
                          </div>
                        )
                      })}
                      {!invPayments.length && isActive && (
                        <div className="flex items-center justify-end gap-1 p-4">
                          <PreviewButton
                            invoiceId={inv.id}
                            organizationId={organizationId}
                          />
                          <PdfButton
                            invoiceId={inv.id}
                            organizationId={organizationId}
                          />
                        </div>
                      )}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        )}
      </CardContent>
    </Card>
  )
}
