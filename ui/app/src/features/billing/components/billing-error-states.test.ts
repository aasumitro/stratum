// @vitest-environment jsdom
//
// A billing query that fails with a server error and has nothing cached must
// show a retryable error, never the surface's "nothing here" copy, which would
// be a false statement about the owner's billing. A refusal (404: no
// subscription yet) keeps the empty state. The hooks are mocked so each case
// sets exactly the query state it is about. createElement keeps this a .ts
// file, like the repo's other tests.
import { createElement } from "react"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import i18n from "@/lib/i18n"
import { ApiError } from "@/lib/api/error"

const queries = vi.hoisted(() => ({}) as Record<string, unknown>)

vi.mock("@/features/billing/hooks", () => {
  const query = (name: string) => () => queries[name]
  const mutation = () => ({
    mutate: vi.fn(),
    mutateAsync: vi.fn(),
    isPending: false,
  })
  return {
    useBillingSubscription: query("subscription"),
    useInvoices: query("invoices"),
    usePaymentLinks: query("paymentLinks"),
    usePayments: query("payments"),
    useBillingFeatures: query("billingFeatures"),
    useUsage: query("usage"),
    useOrgAddonsCatalog: query("addonsCatalog"),
    useAttachedAddons: query("attachedAddons"),
    useOrgPlansCatalog: query("plansCatalog"),
    useFeatures: query("features"),
    useBillingHistory: query("history"),
    useInvoicePreview: query("preview"),
    useUndoScheduledCancellation: mutation,
    useAttachAddon: mutation,
    useDetachAddon: mutation,
    useUndoScheduledAddonChange: mutation,
    useActivateTrialNow: mutation,
    useExtendSubscription: mutation,
  }
})
vi.mock("@/hooks/use-permissions", () => ({
  usePermissions: () => ({ isOwner: true, hasPendingInvoice: false }),
}))

import { SubscriptionCard } from "./subscription-card"
import { InvoicesTable } from "./invoices-table"
import { UsageMeters } from "./usage-meters"
import { AddonsSection } from "./addons-section"
import { FeaturesSection } from "./features-section"
import { SubscriptionHistorySheet } from "./subscription-history-sheet"
import { InvoicePreviewNote } from "./invoice-preview-note"
import { ActivateTrialDialog } from "./activate-trial-dialog"
import { SubscriptionExtendDialog } from "./subscription-extend-dialog"

const organizationId = "org-1"

function ok(data: unknown) {
  return {
    data: { data },
    isPending: false,
    isLoading: false,
    isFetching: false,
    isError: false,
    error: null,
    refetch: vi.fn(),
  }
}

function failed(error: unknown, data?: unknown) {
  return {
    data,
    isPending: false,
    isLoading: false,
    isFetching: false,
    isError: true,
    error,
    refetch: vi.fn(),
  }
}

const serverError = () => new ApiError({}, 500)

function expectErrorState(message = i18n.t("errors.stateDefaultMessage")) {
  expect(screen.getByText(message)).toBeTruthy()
  expect(
    screen.getByRole("button", { name: i18n.t("errors.tryAgain") })
  ).toBeTruthy()
}

beforeEach(async () => {
  await i18n.changeLanguage("en")
  for (const name of [
    "invoices",
    "paymentLinks",
    "payments",
    "billingFeatures",
    "usage",
    "addonsCatalog",
    "attachedAddons",
    "plansCatalog",
    "features",
    "history",
  ]) {
    queries[name] = ok([])
  }
  queries.subscription = ok(undefined)
  queries.preview = ok(undefined)
})

afterEach(cleanup)

describe("billing cards on a failed query", () => {
  it("SubscriptionCard shows a retry, and retrying refetches", () => {
    const subscription = failed(serverError())
    queries.subscription = subscription
    render(createElement(SubscriptionCard, { organizationId }))
    expectErrorState()
    expect(
      screen.queryByText(i18n.t("billing.subscription.noSubscription"))
    ).toBeNull()
    fireEvent.click(
      screen.getByRole("button", { name: i18n.t("errors.tryAgain") })
    )
    expect(subscription.refetch).toHaveBeenCalledOnce()
  })

  it("SubscriptionCard keeps the empty state for a missing subscription (404)", () => {
    queries.subscription = failed(
      new ApiError(
        { status: { code: "SUBSCRIPTION_NOT_FOUND", message: "x" } } as never,
        404
      )
    )
    render(createElement(SubscriptionCard, { organizationId }))
    expect(
      screen.getByText(i18n.t("billing.subscription.noSubscription"))
    ).toBeTruthy()
    expect(
      screen.queryByRole("button", { name: i18n.t("errors.tryAgain") })
    ).toBeNull()
  })

  it("InvoicesTable shows a retry instead of 'No invoices yet'", () => {
    queries.invoices = failed(serverError())
    render(createElement(InvoicesTable, { organizationId }))
    expectErrorState()
    expect(screen.queryByText(i18n.t("billing.invoices.noInvoices"))).toBeNull()
  })

  it("UsageMeters shows a retry instead of 'No usage data available'", () => {
    queries.billingFeatures = failed(serverError())
    render(createElement(UsageMeters, { organizationId }))
    expectErrorState()
    expect(screen.queryByText(i18n.t("billing.usage.noUsage"))).toBeNull()
  })

  it("UsageMeters keeps cached data when a refetch fails", () => {
    queries.billingFeatures = failed(serverError(), {
      data: [
        {
          feature_id: "members",
          name: "Members",
          type: "metered",
          current: 2,
          limit: 5,
        },
      ],
    })
    render(createElement(UsageMeters, { organizationId }))
    expect(
      screen.getByText(i18n.t("billing.usage.metric.members", "Members"))
    ).toBeTruthy()
    expect(
      screen.queryByRole("button", { name: i18n.t("errors.tryAgain") })
    ).toBeNull()
  })

  it("AddonsSection shows the API's message and a retry", () => {
    queries.addonsCatalog = failed(
      new ApiError({ status: { message: "Billing is down" } } as never, 500)
    )
    render(createElement(AddonsSection, { organizationId }))
    expectErrorState("Billing is down")
    expect(screen.queryByText(i18n.t("billing.addons.catalogEmpty"))).toBeNull()
  })

  it("FeaturesSection shows a retry instead of disappearing", () => {
    queries.billingFeatures = failed(serverError())
    render(createElement(FeaturesSection, { organizationId }))
    expectErrorState()
  })

  it("SubscriptionHistorySheet shows a retry instead of 'No subscription history yet'", () => {
    queries.history = failed(serverError())
    render(
      createElement(SubscriptionHistorySheet, {
        organizationId,
        open: true,
        onOpenChange: vi.fn(),
      })
    )
    expectErrorState()
    expect(screen.queryByText(i18n.t("billing.history.noHistory"))).toBeNull()
  })
})

describe("billing cards on a query paused offline", () => {
  // A query paused for lack of network, with nothing cached, is still pending
  // but neither loading nor in error.
  const paused = () => ({ ...ok(undefined), data: undefined, isPending: true })

  it("SubscriptionCard waits instead of saying there is no subscription", () => {
    queries.subscription = paused()
    render(createElement(SubscriptionCard, { organizationId }))
    expect(
      screen.queryByText(i18n.t("billing.subscription.noSubscription"))
    ).toBeNull()
  })

  it("InvoicesTable waits instead of saying there are no invoices", () => {
    queries.invoices = paused()
    render(createElement(InvoicesTable, { organizationId }))
    expect(screen.queryByText(i18n.t("billing.invoices.noInvoices"))).toBeNull()
  })
})

describe("price preview on a failed query", () => {
  it("InvoicePreviewNote offers a retry instead of a skeleton", () => {
    const onRetry = vi.fn()
    render(
      createElement(InvoicePreviewNote, {
        loading: false,
        unavailable: true,
        onRetry,
      })
    )
    expect(
      screen.getByText(i18n.t("billing.plans.previewUnavailable"))
    ).toBeTruthy()
    fireEvent.click(
      screen.getByRole("button", { name: i18n.t("errors.tryAgain") })
    )
    expect(onRetry).toHaveBeenCalledOnce()
  })

  it("ActivateTrialDialog cannot confirm without a preview", async () => {
    queries.preview = failed(serverError())
    render(createElement(ActivateTrialDialog, { organizationId }))
    fireEvent.click(
      screen.getByRole("button", { name: i18n.t("billing.trial.activateNow") })
    )
    const dialog = await screen.findByRole("dialog")
    expect(
      screen.getByText(i18n.t("billing.plans.previewUnavailable"))
    ).toBeTruthy()
    const confirm = Array.from(dialog.querySelectorAll("button")).find(
      (b) => b.textContent === i18n.t("billing.trial.activateNow")
    )
    expect(confirm).toHaveProperty("disabled", true)
  })
})

describe("ActivateTrialDialog without a price", () => {
  it("cannot confirm while the preview is paused offline", async () => {
    // A query paused for lack of network is neither loading nor in error.
    queries.preview = { ...ok(undefined), data: undefined }
    render(createElement(ActivateTrialDialog, { organizationId }))
    fireEvent.click(
      screen.getByRole("button", { name: i18n.t("billing.trial.activateNow") })
    )
    const dialog = await screen.findByRole("dialog")
    const confirm = Array.from(dialog.querySelectorAll("button")).find(
      (b) => b.textContent === i18n.t("billing.trial.activateNow")
    )
    expect(confirm).toHaveProperty("disabled", true)
  })
})

describe("SubscriptionExtendDialog", () => {
  const subscription = {
    plan: "solo",
    cycle: "monthly",
    status: "active",
    currency: "USD",
    period_end: "2099-01-01T00:00:00Z",
    max_extendable_months: 24,
  } as never

  async function open() {
    render(
      createElement(SubscriptionExtendDialog, { organizationId, subscription })
    )
    fireEvent.click(
      screen.getByRole("button", { name: i18n.t("billing.extend.trigger") })
    )
    return screen.findByRole("dialog")
  }

  const continueButton = (dialog: HTMLElement) =>
    Array.from(dialog.querySelectorAll("button")).find(
      (b) => b.textContent === i18n.t("common.continue")
    )

  it("cannot continue while the plan catalog is loading", async () => {
    queries.plansCatalog = {
      ...ok(undefined),
      data: undefined,
      isLoading: true,
    }
    expect(continueButton(await open())).toHaveProperty("disabled", true)
  })

  it("shows a retry and cannot continue when the plan catalog failed", async () => {
    queries.plansCatalog = failed(serverError())
    const dialog = await open()
    expectErrorState()
    expect(continueButton(dialog)).toHaveProperty("disabled", true)
  })

  it("cannot continue or switch to annual while the add-ons are paused offline", async () => {
    queries.attachedAddons = { ...ok(undefined), data: undefined }
    const dialog = await open()
    expect(continueButton(dialog)).toHaveProperty("disabled", true)
    const switchToAnnual = Array.from(dialog.querySelectorAll("button")).find(
      (b) => b.textContent === i18n.t("billing.extend.switchToAnnual")
    )
    expect(switchToAnnual).toHaveProperty("disabled", true)
  })
})
