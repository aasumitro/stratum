// @vitest-environment jsdom
//
// Render-level tests for BillingLayout's guard: while the caller's role or
// grants are still unknown it shows a placeholder and never the page; once
// known, a caller without billing.view gets nothing (the layout redirects
// them) and one with it gets the page. Mocks the router, usePermissions, the
// billing hooks and the pending-changes bar.
import { createElement } from "react"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import i18n from "@/lib/i18n"
import type { Permissions } from "@/hooks/use-permissions"
import { BillingLayout } from "./billing-layout"

const mocked = vi.hoisted(() => ({
  perms: {} as Partial<Permissions>,
  sub: undefined as Record<string, unknown> | undefined,
  catalog: [] as { id: string; name: string; active: boolean }[],
  resume: vi.fn(),
}))

vi.mock("@tanstack/react-router", () => ({
  Outlet: () => createElement("p", null, "billing page"),
  useParams: () => ({ organizationId: "org-1" }),
}))

vi.mock("@/hooks/use-permissions", () => ({
  usePermissions: () => mocked.perms,
}))

vi.mock("@/features/billing/hooks", () => ({
  useBillingSubscription: () => ({
    data: mocked.sub ? { data: mocked.sub } : undefined,
  }),
  useInvoices: () => ({ data: { data: [] }, isLoading: false }),
  usePaymentLinks: () => ({ data: { data: [] }, isLoading: false }),
  useResumeSubscription: () => ({ mutate: mocked.resume, isPending: false }),
  useOrgPlansCatalog: () => ({
    data: { data: mocked.catalog },
    isSuccess: true,
    isPending: false,
  }),
}))

vi.mock("@/features/billing/components/resume-plan-dialog", () => ({
  ResumePlanDialog: ({ open }: { open: boolean }) =>
    open ? createElement("p", null, "plan picker") : null,
}))

vi.mock("@/features/billing/components/pending-changes-bar", () => ({
  PendingChangesBar: () => null,
}))

beforeEach(async () => {
  await i18n.changeLanguage("en")
})

afterEach(() => {
  cleanup()
  mocked.sub = undefined
  mocked.catalog = []
  mocked.resume.mockReset()
})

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

  describe("Resume on an ended subscription", () => {
    function renderEnded(planActive: boolean | undefined) {
      mocked.sub = {
        id: "sub-1",
        plan: "legacy",
        status: "expired",
        cycle: "monthly",
        currency: "USD",
      }
      mocked.catalog =
        planActive === undefined
          ? [{ id: "growth", name: "Growth", active: true }]
          : [{ id: "legacy", name: "Legacy", active: planActive }]
      renderAs({
        role: "owner",
        accessPending: false,
        canViewBilling: true,
        isOwner: true,
      })
      fireEvent.click(
        screen.getByRole("button", { name: "Resume — get payment link" })
      )
    }

    it("resumes on its own plan while it is on sale", () => {
      renderEnded(true)
      expect(mocked.resume).toHaveBeenCalledWith()
      expect(screen.queryByText("plan picker")).toBeNull()
    })

    it("asks for a plan on sale when its plan is retired", () => {
      renderEnded(false)
      expect(mocked.resume).not.toHaveBeenCalled()
      expect(screen.getByText("plan picker")).toBeTruthy()
    })

    it("asks for a plan on sale when its plan is not listed at all", () => {
      renderEnded(undefined)
      expect(mocked.resume).not.toHaveBeenCalled()
      expect(screen.getByText("plan picker")).toBeTruthy()
    })
  })
})
