// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest"
import {
  computeAmendmentDiff,
  applyAmendmentDiff,
  processingInvoiceIds,
  paymentInProgress,
  latePaymentOnItsWay,
  isQueryUnavailable,
  type AmendmentDiff,
} from "./utils"
import { ApiError, SERVER_ERROR } from "@/lib/api/error"
import type { AttachedAddon } from "@/types/billing"

function makeAttached(overrides: Partial<AttachedAddon> = {}): AttachedAddon {
  return {
    addon_id: "extra-seat",
    name: "Extra Seat",
    quantity: 3,
    prices: {},
    ...overrides,
  }
}

describe("computeAmendmentDiff", () => {
  it("buckets a brand-new attach as immediate", () => {
    const diff = computeAmendmentDiff({ "extra-seat": 2 }, [])
    expect(diff).toEqual({
      immediate: [{ addonId: "extra-seat", fromQty: 0, toQty: 2 }],
      scheduled: [],
    })
  })

  it("buckets a quantity increase as immediate", () => {
    const diff = computeAmendmentDiff({ "extra-seat": 5 }, [
      makeAttached({ quantity: 3 }),
    ])
    expect(diff).toEqual({
      immediate: [{ addonId: "extra-seat", fromQty: 3, toQty: 5 }],
      scheduled: [],
    })
  })

  it("buckets a quantity decrease as scheduled", () => {
    const diff = computeAmendmentDiff({ "extra-seat": 1 }, [
      makeAttached({ quantity: 3 }),
    ])
    expect(diff).toEqual({
      immediate: [],
      scheduled: [{ addonId: "extra-seat", fromQty: 3, toQty: 1 }],
    })
  })

  it("treats an addon dropped from staged as a scheduled removal to 0", () => {
    const diff = computeAmendmentDiff({}, [makeAttached({ quantity: 3 })])
    expect(diff).toEqual({
      immediate: [],
      scheduled: [{ addonId: "extra-seat", fromQty: 3, toQty: 0 }],
    })
  })

  it("excludes addons whose staged quantity is unchanged", () => {
    const diff = computeAmendmentDiff({ "extra-seat": 3 }, [
      makeAttached({ quantity: 3 }),
    ])
    expect(diff).toEqual({ immediate: [], scheduled: [] })
  })

  it("splits a mixed selection into both buckets", () => {
    const diff = computeAmendmentDiff(
      { "extra-seat": 5, "extra-workspace": 1 },
      [
        makeAttached({ addon_id: "extra-seat", quantity: 3 }),
        makeAttached({
          addon_id: "extra-workspace",
          name: "Extra Workspace",
          quantity: 4,
        }),
      ]
    )
    expect(diff.immediate).toEqual([
      { addonId: "extra-seat", fromQty: 3, toQty: 5 },
    ])
    expect(diff.scheduled).toEqual([
      { addonId: "extra-workspace", fromQty: 4, toQty: 1 },
    ])
  })
})

describe("applyAmendmentDiff", () => {
  it("calls attach for every immediate change", () => {
    const attach = vi.fn()
    const detach = vi.fn()
    const diff: AmendmentDiff = {
      immediate: [{ addonId: "extra-seat", fromQty: 0, toQty: 2 }],
      scheduled: [],
    }
    applyAmendmentDiff(diff, attach, detach)
    expect(attach).toHaveBeenCalledWith({ addon_id: "extra-seat", quantity: 2 })
    expect(detach).not.toHaveBeenCalled()
  })

  it("calls detach for a scheduled change down to 0", () => {
    const attach = vi.fn()
    const detach = vi.fn()
    const diff: AmendmentDiff = {
      immediate: [],
      scheduled: [{ addonId: "extra-seat", fromQty: 3, toQty: 0 }],
    }
    applyAmendmentDiff(diff, attach, detach)
    expect(detach).toHaveBeenCalledWith("extra-seat")
    expect(attach).not.toHaveBeenCalled()
  })

  it("calls attach (not detach) for a scheduled non-zero decrease", () => {
    const attach = vi.fn()
    const detach = vi.fn()
    const diff: AmendmentDiff = {
      immediate: [],
      scheduled: [{ addonId: "extra-seat", fromQty: 3, toQty: 1 }],
    }
    applyAmendmentDiff(diff, attach, detach)
    expect(attach).toHaveBeenCalledWith({ addon_id: "extra-seat", quantity: 1 })
    expect(detach).not.toHaveBeenCalled()
  })
})

describe("processingInvoiceIds", () => {
  it("names only the invoices a payment is processing for", () => {
    const ids = processingInvoiceIds([
      { invoice_id: "inv-1", status: "processing" },
      { invoice_id: "inv-2", status: "pending" },
      { invoice_id: "inv-3", status: "expired" },
    ])
    expect([...ids]).toEqual(["inv-1"])
  })
})

describe("paymentInProgress", () => {
  it("is true only while a pending invoice has a payment processing", () => {
    const processing = new Set(["inv-1"])
    expect(
      paymentInProgress([{ id: "inv-1", status: "pending" }], processing)
    ).toBe(true)
    expect(
      paymentInProgress([{ id: "inv-1", status: "failed" }], processing)
    ).toBe(false)
    expect(
      paymentInProgress([{ id: "inv-2", status: "pending" }], processing)
    ).toBe(false)
  })
})

describe("latePaymentOnItsWay", () => {
  it("counts only a renewal or activation payment, whatever its invoice status", () => {
    const processing = new Set(["renewal", "ext"])
    expect(
      latePaymentOnItsWay([{ id: "renewal", kind: "subscription" }], processing)
    ).toBe(true)
    expect(
      latePaymentOnItsWay([{ id: "ext", kind: "extension" }], processing)
    ).toBe(false)
  })
})

describe("isQueryUnavailable", () => {
  const failed = (error: unknown, data?: unknown) => ({
    isError: true,
    error,
    data,
  })
  const httpError = (status: number) => new ApiError({}, status)

  it("is false for a query not in error", () => {
    expect(
      isQueryUnavailable({ isError: false, error: null, data: undefined })
    ).toBe(false)
  })

  it("is true for a server error with nothing loaded", () => {
    expect(isQueryUnavailable(failed(httpError(500)))).toBe(true)
  })

  it("is false for a server error with cached data", () => {
    expect(isQueryUnavailable(failed(httpError(500), { data: [] }))).toBe(false)
  })

  it("is false for a refusal", () => {
    expect(isQueryUnavailable(failed(httpError(404)))).toBe(false)
    expect(isQueryUnavailable(failed(httpError(403)))).toBe(false)
  })

  it("is true for a connection error", () => {
    expect(isQueryUnavailable(failed(new Error(SERVER_ERROR.CONNECTION)))).toBe(
      true
    )
  })
})
