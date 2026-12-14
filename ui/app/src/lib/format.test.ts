import { describe, expect, it } from "vitest"
import { daysLeft, formatDate } from "./format"

const opts = { year: "numeric", month: "short", day: "numeric" } as const

describe("formatDate", () => {
  it("renders a dash for a missing date", () => {
    expect(formatDate(undefined)).toBe("—")
    expect(formatDate("")).toBe("—")
  })

  it("formats an ISO string and a Date the same way", () => {
    const iso = "2026-03-05T10:00:00Z"
    expect(formatDate(iso)).toBe(
      new Date(iso).toLocaleDateString(undefined, opts)
    )
    expect(formatDate(new Date(iso))).toBe(formatDate(iso))
  })
})

describe("daysLeft", () => {
  it("returns null without a date and 0 once it has passed", () => {
    expect(daysLeft(undefined)).toBeNull()
    expect(daysLeft(new Date(Date.now() - 60_000).toISOString())).toBe(0)
  })

  it("rounds a partial day up", () => {
    const in36h = new Date(Date.now() + 36 * 3_600_000).toISOString()
    expect(daysLeft(in36h)).toBe(2)
  })
})
