// @vitest-environment jsdom
//
// Render-level tests for what InvoicesTable shows in place of Pay while a payment
// is on its way: the invoice it is for reads "Payment processing", every other
// pending invoice waits, and on an ended subscription the late payment of its
// closed renewal holds the Resume invoice too. Mocks the axios client, like this
// repo's other component tests, behind the smallest router that carries the
// `$organizationId` param.
import { createElement } from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router"
import { cleanup, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import "@/lib/i18n"

vi.mock("@/lib/api/axios", () => ({
  api: { get: vi.fn(), post: vi.fn() },
}))
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }))

import { toast } from "sonner"
import { api } from "@/lib/api/axios"
import { ApiError } from "@/lib/api/error"
import { InvoicesTable } from "./invoices-table"
import type { Invoice, PaymentLink, SubscriptionStatus } from "@/types/billing"

const organizationId = "org-1"

function httpResponse<T>(data: T) {
  return {
    data: {
      data,
      status: { request_id: "req-1", error: false, message: "" },
      pagination: {
        limit: 0,
        offset: 0,
        current_page: 0,
        total_pages: 0,
        total_items: 0,
      },
    },
  }
}

function invoice(overrides: Partial<Invoice>): Invoice {
  return {
    id: "inv",
    subscription_id: "sub-1",
    invoice_number: "INV-1",
    amount_cents: 900,
    tax_rate_bps: 0,
    tax_cents: 0,
    currency: "USD",
    status: "pending",
    kind: "subscription",
    switch_to_annual: false,
    due_at: "2026-09-08T00:00:00Z",
    created_at: "2026-09-01T00:00:00Z",
    updated_at: "2026-09-01T00:00:00Z",
    ...overrides,
  }
}

function processingLink(invoiceId: string): PaymentLink {
  return {
    id: "pl-" + invoiceId,
    invoice_id: invoiceId,
    provider: "stripe",
    currency: "USD",
    amount_cents: 900,
    status: "processing",
    created_at: "2026-09-01T00:00:00Z",
  }
}

function setupApi(
  status: SubscriptionStatus,
  invoices: Invoice[],
  links: PaymentLink[]
) {
  vi.mocked(api.get).mockImplementation((url: string) => {
    const base = `/v1/organizations/${organizationId}`
    if (url === "/v1/organizations")
      return Promise.resolve(
        httpResponse([
          {
            id: organizationId,
            slug: "acme",
            name: "Acme",
            status: "active",
            owner_id: "u1",
            role: "owner",
            joined_at: "2026-01-01T00:00:00Z",
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:00:00Z",
          },
        ])
      )
    if (url === base)
      return Promise.resolve(
        httpResponse({
          id: organizationId,
          slug: "acme",
          name: "Acme",
          status: "active",
          owner_id: "u1",
          invite_code_enabled: false,
          timezone: "UTC",
          locale: "en",
          country_code: "US",
          created_at: "2026-01-01T00:00:00Z",
          updated_at: "2026-01-01T00:00:00Z",
        })
      )
    if (url === `${base}/billing`)
      return Promise.resolve(
        httpResponse({
          id: "sub-1",
          subject_type: "organization",
          subject_id: organizationId,
          plan: "growth",
          status,
          cycle: "monthly",
          currency: "USD",
          max_extendable_months: 24,
          created_at: "2026-01-01T00:00:00Z",
          updated_at: "2026-01-01T00:00:00Z",
        })
      )
    if (url === `${base}/billing/invoices`)
      return Promise.resolve(httpResponse(invoices))
    if (url === `${base}/billing/payment-links`)
      return Promise.resolve(httpResponse(links))
    if (url === `${base}/billing/payments`)
      return Promise.resolve(httpResponse([]))
    if (url === `${base}/billing/coupons`)
      return Promise.resolve(httpResponse([]))
    return Promise.reject(new Error(`unexpected GET ${url}`))
  })
}

let queryClient: QueryClient

beforeEach(() => {
  queryClient = new QueryClient()
  vi.mocked(api.get).mockReset()
  vi.mocked(api.post).mockReset()
  vi.mocked(toast.error).mockReset()
})

afterEach(() => {
  cleanup()
})

function renderTable() {
  const rootRoute = createRootRoute()
  const route = createRoute({
    getParentRoute: () => rootRoute,
    path: "/org/$organizationId",
    component: () => createElement(InvoicesTable, { organizationId }),
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([route]),
    history: createMemoryHistory({
      initialEntries: [`/org/${organizationId}`],
    }),
  })
  render(
    createElement(
      QueryClientProvider,
      { client: queryClient },
      createElement(RouterProvider, { router })
    )
  )
}

// The rows render once the invoices have loaded, before the links and the
// subscription that decide what replaces Pay, so a test checking Pay is absent
// waits for all three first.
async function loaded() {
  await waitFor(() => {
    for (const key of ["invoices", "payment-links", "subscription"])
      expect(
        queryClient.getQueryState(["billing", organizationId, key])?.status
      ).toBe("success")
  })
}

describe("InvoicesTable while a payment is on its way", () => {
  it("offers Pay when nothing is processing", async () => {
    setupApi("active", [invoice({ id: "renewal" })], [])
    renderTable()
    await screen.findByRole("button", { name: "Pay" })
  })

  it("marks the processing invoice and holds every other pending one", async () => {
    setupApi(
      "active",
      [
        invoice({ id: "renewal", invoice_number: "INV-1" }),
        invoice({ id: "ext", kind: "extension", invoice_number: "INV-2" }),
      ],
      [processingLink("renewal")]
    )
    renderTable()
    await screen.findByText("Payment processing")
    await screen.findByText("Waiting for the payment in progress")
    await loaded()
    expect(screen.queryByRole("button", { name: "Pay" })).toBeNull()
  })

  it("says a payment is processing when Pay is refused for it, and reads the links again", async () => {
    setupApi("active", [invoice({ id: "renewal" })], [])
    vi.mocked(api.post).mockRejectedValue(
      new ApiError(
        {
          status: {
            request_id: "req-1",
            error: true,
            code: "PAYMENT_PROCESSING",
            message: "a payment of this subscription is processing",
            details: "",
          },
        },
        409
      )
    )
    const linkReads = () =>
      vi
        .mocked(api.get)
        .mock.calls.filter(
          ([url]) =>
            url === `/v1/organizations/${organizationId}/billing/payment-links`
        ).length
    renderTable()
    ;(await screen.findByRole("button", { name: "Pay" })).click()
    ;(
      await screen.findByRole("button", { name: "Continue to checkout →" })
    ).click()

    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith(
        "A payment is still processing. Try again once it settles."
      )
    )
    await waitFor(() => expect(linkReads()).toBe(2))
  })

  it("keeps the general failure for a refusal without its own copy", async () => {
    setupApi("active", [invoice({ id: "renewal" })], [])
    vi.mocked(api.post).mockRejectedValue(
      new ApiError(
        {
          status: {
            request_id: "req-1",
            error: true,
            code: "UNPROCESSABLE",
            message: "invoice is not in a payable state",
            details: "",
          },
        },
        422
      )
    )
    renderTable()
    ;(await screen.findByRole("button", { name: "Pay" })).click()
    ;(
      await screen.findByRole("button", { name: "Continue to checkout →" })
    ).click()

    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Failed to open payment link")
    )
  })

  it("holds the Resume invoice of an ended subscription while its closed renewal's payment is on its way", async () => {
    setupApi(
      "expired",
      [
        invoice({ id: "closed", status: "failed", invoice_number: "INV-1" }),
        invoice({ id: "resume", invoice_number: "INV-2" }),
      ],
      [processingLink("closed")]
    )
    renderTable()
    await screen.findByText("Waiting for the payment in progress")
    await loaded()
    expect(screen.queryByRole("button", { name: "Pay" })).toBeNull()
  })
})
