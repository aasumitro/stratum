import { describe, expect, it } from "vitest"

import { suspendedOwnerBillingBannerKey } from "./suspended-owner-banner"

describe("suspendedOwnerBillingBannerKey", () => {
  it("asks for nothing while a late payment is on its way, even with an open invoice", () => {
    expect(suspendedOwnerBillingBannerKey(true, true)).toBe(
      "organization.suspendedOwnerPaymentProcessingBanner"
    )
  })

  it("asks to pay an open invoice, or to resume when there is none", () => {
    expect(suspendedOwnerBillingBannerKey(false, true)).toBe(
      "organization.suspendedOwnerBillingBanner"
    )
    expect(suspendedOwnerBillingBannerKey(false, false)).toBe(
      "organization.suspendedOwnerExpiredBanner"
    )
  })
})
