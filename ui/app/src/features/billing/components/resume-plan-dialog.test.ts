// @vitest-environment jsdom
//
// Render-level tests for ResumePlanDialog: it offers only plans on sale with a
// price in the subscription's own currency on the chosen cycle, Resume posts
// the chosen plan and cycle, and a lower plan goes to the downgrade wizard.
import { createElement } from "react"
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import i18n from "@/lib/i18n"
import type { Subscription } from "@/types/billing"
import { ResumePlanDialog } from "./resume-plan-dialog"

const mocked = vi.hoisted(() => ({
  resume: vi.fn(),
  catalog: [] as unknown[],
}))

const price = (currency: string, monthly: number, yearly: number) => ({
  [currency]: { monthly, yearly },
})

const usdCatalog = [
  {
    id: "legacy",
    name: "Legacy",
    active: false,
    sort_order: 2,
    prices: price("USD", 700, 7000),
  },
  {
    id: "growth",
    name: "Growth",
    active: true,
    sort_order: 3,
    prices: price("USD", 4900, 49000),
  },
  {
    id: "solo",
    name: "Solo",
    active: true,
    sort_order: 1,
    prices: price("USD", 1900, 0),
  },
  {
    id: "custom",
    name: "Custom",
    active: true,
    sort_order: 4,
    prices: price("USD", 0, 0),
  },
]

vi.mock("@/features/billing/hooks", () => ({
  useOrgPlansCatalog: () => ({
    data: { data: mocked.catalog },
    isPending: false,
    isSuccess: true,
  }),
  useResumeSubscription: () => ({ mutate: mocked.resume, isPending: false }),
}))

vi.mock("./downgrade-wizard", () => ({
  DowngradeWizard: ({ targetPlan }: { targetPlan: string }) =>
    createElement("p", null, `downgrade to ${targetPlan}`),
}))

beforeEach(async () => {
  await i18n.changeLanguage("en")
  mocked.catalog = usdCatalog
})

afterEach(() => {
  cleanup()
  mocked.resume.mockReset()
})

function renderDialog(currency = "USD") {
  render(
    createElement(ResumePlanDialog, {
      organizationId: "org-1",
      subscription: {
        id: "sub-1",
        plan: "legacy",
        status: "expired",
        cycle: "monthly",
        currency,
      } as Subscription,
      open: true,
      onOpenChange: () => {},
    })
  )
}

const offered = () =>
  screen.queryAllByRole("radio").map((r) => r.closest("label")?.textContent)

describe("ResumePlanDialog", () => {
  it("offers only plans on sale with a price, never the retired one", () => {
    renderDialog()
    expect(offered()).toEqual([
      expect.stringContaining("Solo"),
      expect.stringContaining("Growth"),
    ])
    fireEvent.click(screen.getByRole("button", { name: "Yearly" }))
    expect(offered()).toEqual([expect.stringContaining("Growth")])
  })

  it("posts the chosen plan and cycle, only once one is chosen", () => {
    renderDialog()
    const confirm = screen.getByRole("button", { name: "Resume on this plan" })
    expect((confirm as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(screen.getByRole("button", { name: "Yearly" }))
    fireEvent.click(screen.getByRole("radio"))
    fireEvent.click(confirm)
    expect(mocked.resume).toHaveBeenCalledWith(
      { plan: "growth", cycle: "yearly" },
      expect.anything()
    )
  })

  it("sends a lower plan to the downgrade wizard instead of resuming", async () => {
    renderDialog()
    fireEvent.click(screen.getAllByRole("radio")[0])
    fireEvent.click(screen.getByRole("button", { name: "Continue" }))
    expect(mocked.resume).not.toHaveBeenCalled()
    await waitFor(() =>
      expect(screen.getByText("downgrade to solo")).toBeTruthy()
    )
  })

  it("offers only plans priced in the subscription's own currency", () => {
    // The catalog falls back to USD for a plan with no IDR price.
    mocked.catalog = [
      { ...usdCatalog[1], prices: price("USD", 4900, 49000) },
      { ...usdCatalog[2], prices: price("IDR", 150000, 1500000) },
    ]
    renderDialog("IDR")
    expect(offered()).toEqual([expect.stringContaining("Solo")])
  })
})
