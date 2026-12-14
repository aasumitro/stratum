import { describe, expect, it } from "vitest"
import { rangeToFrom } from "./audit-log-range"

function midnightDaysAgo(days: number): string {
  const d = new Date()
  d.setDate(d.getDate() - days)
  d.setHours(0, 0, 0, 0)
  return d.toISOString()
}

describe("rangeToFrom", () => {
  it("has no lower bound for all time", () => {
    expect(rangeToFrom("all")).toBeUndefined()
  })

  it("starts at local midnight N days ago", () => {
    expect(rangeToFrom("7d")).toBe(midnightDaysAgo(7))
    expect(rangeToFrom("90d")).toBe(midnightDaysAgo(90))
  })

  it("treats a missing range as the last 7 days", () => {
    expect(rangeToFrom(undefined)).toBe(midnightDaysAgo(7))
  })
})
