// @vitest-environment jsdom
//
// Render-level tests for BillingLayout's guard: while the caller's role or
// grants are still unknown it shows a placeholder and never the page; once
// known, a caller without billing.view gets nothing (the layout redirects
// them) and one with it gets the page. Mocks the router, usePermissions, the
// billing hooks and the pending-changes bar.
import { createElement } from "react"
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import i18n from "@/lib/i18n"
import type { Permissions } from "@/hooks/use-permissions"
import { BillingLayout } from "./billing-layout"

const mocked = vi.hoisted(() => ({
  perms: {} as Partial<Permissions>,
}))

vi.mock("@tanstack/react-router", () => ({
  Outlet: () => createElement("p", null, "billing page"),
  useParams: () => ({ organizationId: "org-1" }),
}))

vi.mock("@/hooks/use-permissions", () => ({
  usePermissions: () => mocked.perms,
}))

vi.mock("@/features/billing/hooks", () => ({
  useBillingSubscription: () => ({ data: undefined }),
  useInvoices: () => ({ data: undefined, isLoading: false }),
  usePaymentLinks: () => ({ data: undefined, isLoading: false }),
  useResumeSubscription: () => ({ mutate: vi.fn(), isPending: false }),
}))

vi.mock("@/features/billing/components/pending-changes-bar", () => ({
  PendingChangesBar: () => null,
}))

beforeEach(async () => {
  await i18n.changeLanguage("en")
})

afterEach(cleanup)

function renderAs(perms: Partial<Permissions>) {
  mocked.perms = { isOwner: false, hasPendingInvoice: false, ...perms }
  return render(createElement(BillingLayout))
}

const placeholder = () => document.querySelector('[data-slot="skeleton"]')

describe("BillingLayout", () => {
  it("shows a placeholder, never the page, while a member's grants are pending", () => {
    renderAs({ role: "member", accessPending: true, canViewBilling: false })
    expect(placeholder()).not.toBeNull()
    expect(screen.queryByText("billing page")).toBeNull()
  })

  it("shows a placeholder while the role is unknown", () => {
    renderAs({ role: undefined, accessPending: false, canViewBilling: false })
    expect(placeholder()).not.toBeNull()
    expect(screen.queryByText("billing page")).toBeNull()
  })

  it("renders nothing for a member without billing.view once known", () => {
    const { container } = renderAs({
      role: "member",
      accessPending: false,
      canViewBilling: false,
    })
    expect(container.innerHTML).toBe("")
  })

  it("never holds back a built-in role that holds billing.view", () => {
    renderAs({ role: "admin", accessPending: true, canViewBilling: true })
    expect(screen.getByText("billing page")).toBeTruthy()
    expect(placeholder()).toBeNull()
  })

  it("renders the page with billing.view", () => {
    renderAs({ role: "member", accessPending: false, canViewBilling: true })
    expect(screen.getByText("billing page")).toBeTruthy()
    expect(placeholder()).toBeNull()
  })
})
