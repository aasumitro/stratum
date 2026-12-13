// @vitest-environment jsdom
// Pure tests for computeDunningBanners: an expired or cancelled subscription
// with an open subscription/activation invoice gets the "pay the open
// invoice" banner (billing-layout.tsx attaches the Pay → anchor to its id);
// without one there is nothing to pay yet, so it gets the "resume" banner
// instead (billing-layout.tsx attaches the owner's Resume button). The open
// invoice comes from the invoice list alone, never from the viewer's role.
// `t` echoes the key, so assertions name the i18n keys directly.
import { describe, expect, it } from "vitest"

import { computeDunningBanners } from "./dunning-banners"
import type { Invoice, Subscription } from "@/types/billing"

const t = (key: string) => key

function subscription(overrides: Partial<Subscription> = {}): Subscription {
  return {
    id: "sub-1",
    subject_type: "organization",
    subject_id: "org-1",
    plan: "growth",
    status: "active",
    cycle: "monthly",
    currency: "USD",
    max_extendable_months: 24,
    period_end: "2026-09-01T00:00:00Z",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...overrides,
  }
}

function pendingInvoice(kind: Invoice["kind"]): Invoice {
  return {
    id: `inv-${kind}`,
    subscription_id: "sub-1",
    kind,
    status: "pending",
    amount_cents: 1000,
    tax_rate_bps: 0,
    tax_cents: 0,
    switch_to_annual: false,
    currency: "USD",
    due_at: "2026-08-25T00:00:00Z",
    created_at: "2026-08-20T00:00:00Z",
    updated_at: "2026-08-20T00:00:00Z",
  }
}

const openRenewal = [pendingInvoice("subscription")]

describe("computeDunningBanners", () => {
  it("points an expired subscription with an open invoice at paying it", () => {
    expect(
      computeDunningBanners(subscription({ status: "expired" }), openRenewal, t)
    ).toEqual([
      {
        id: "dunning-expired",
        severity: "critical",
        message: "billing.dunning.expired",
      },
    ])
  })

  it("asks to resume an expired subscription with no open invoice", () => {
    expect(
      computeDunningBanners(subscription({ status: "expired" }), [], t)
    ).toEqual([
      {
        id: "dunning-expired-resume",
        severity: "critical",
        message: "billing.dunning.expiredResume",
      },
    ])
  })

  it.each([
    [true, "dunning-expired", "billing.dunning.expired"],
    [false, "dunning-expired-resume", "billing.dunning.expiredResume"],
  ] as const)(
    "gives a cancelled subscription the expired banners (open invoice: %s)",
    (open, id, message) => {
      expect(
        computeDunningBanners(
          subscription({ status: "cancelled" }),
          open ? openRenewal : [],
          t
        )
      ).toEqual([{ id, severity: "critical", message }])
    }
  )

  it("shows the past-due banner while a period-backing invoice is open", () => {
    const banners = computeDunningBanners(
      subscription({ status: "past_due" }),
      openRenewal,
      t
    )
    expect(banners.map((b) => b.id)).toEqual(["dunning-past-due"])
  })

  it("ignores an open extension or add-on invoice when choosing the banner", () => {
    // Neither backs the period, so an ended subscription still has to be
    // resumed and a past_due one has no renewal left to pay.
    const additive = [
      pendingInvoice("extension"),
      pendingInvoice("addon_increase"),
    ]
    expect(
      computeDunningBanners(subscription({ status: "past_due" }), additive, t)
    ).toEqual([])
    expect(
      computeDunningBanners(
        subscription({ status: "expired" }),
        additive,
        t
      ).map((b) => b.id)
    ).toEqual(["dunning-expired-resume"])
  })

  it("shows no past-due banner once nothing is left to pay", () => {
    // A scheduled cancellation voids the renewal invoice; the
    // scheduled-cancel banner covers that state instead.
    expect(
      computeDunningBanners(
        subscription({
          status: "past_due",
          scheduled_cancel_at: "2026-08-01T00:00:00Z",
        }),
        [],
        t
      )
    ).toEqual([])
  })

  it("tells a subscription in grace until when access lasts, critical on the last day", () => {
    const now = Date.now()
    const inDays = (d: number) => new Date(now + d * 86400000).toISOString()
    const banners = (graceUntil: string) =>
      computeDunningBanners(
        subscription({ status: "grace", grace_until: graceUntil }),
        openRenewal,
        t
      ).map((b) => [b.id, b.severity, b.message])
    expect(banners(inDays(5))).toEqual([
      ["dunning-grace", "warning", "billing.dunning.grace"],
    ])
    expect(banners(inDays(0.5))).toEqual([
      ["dunning-grace", "critical", "billing.dunning.grace"],
    ])
  })

  it("asks for nothing in grace while a payment of the renewal is processing", () => {
    expect(
      computeDunningBanners(
        subscription({ status: "grace", grace_until: "2026-09-08T00:00:00Z" }),
        openRenewal,
        t,
        new Set([openRenewal[0].id])
      ).map((b) => [b.id, b.severity])
    ).toEqual([["dunning-grace-processing", "info"]])
  })

  it("counts a processing extension in grace, which ends grace too", () => {
    const ext = pendingInvoice("extension")
    expect(
      computeDunningBanners(
        subscription({ status: "grace", grace_until: "2026-09-08T00:00:00Z" }),
        [...openRenewal, ext],
        t,
        new Set([ext.id])
      ).map((b) => b.id)
    ).toEqual(["dunning-grace-processing"])
  })

  it("tells an ended subscription its late payment is on its way instead of asking to resume", () => {
    const closed = {
      ...pendingInvoice("subscription"),
      status: "failed" as const,
    }
    expect(
      computeDunningBanners(
        subscription({ status: "expired" }),
        [closed],
        t,
        new Set([closed.id])
      ).map((b) => [b.id, b.message])
    ).toEqual([
      ["dunning-expired-processing", "billing.dunning.expiredProcessing"],
    ])
  })

  it("asks nothing in grace while any payment of the subscription is processing", () => {
    const addon = pendingInvoice("addon_increase")
    expect(
      computeDunningBanners(
        subscription({ status: "grace", grace_until: "2099-09-08T00:00:00Z" }),
        [...openRenewal, addon],
        t,
        new Set([addon.id])
      ).map((b) => b.id)
    ).toEqual(["dunning-grace-processing"])
  })

  it("offers Resume when only a late extension payment is processing", () => {
    const ext = { ...pendingInvoice("extension"), status: "failed" as const }
    expect(
      computeDunningBanners(
        subscription({ status: "expired" }),
        [ext],
        t,
        new Set([ext.id])
      ).map((b) => b.id)
    ).toEqual(["dunning-expired-resume"])
  })

  it("tells a past-due subscription its payment is on its way instead of asking to pay", () => {
    expect(
      computeDunningBanners(
        subscription({ status: "past_due" }),
        openRenewal,
        t,
        new Set([openRenewal[0].id])
      ).map((b) => [b.id, b.severity])
    ).toEqual([["dunning-past-due-processing", "info"]])
  })

  it("tells a past-due subscription to wait while an extension's payment is on its way", () => {
    const ext = pendingInvoice("extension")
    expect(
      computeDunningBanners(
        subscription({ status: "past_due" }),
        [...openRenewal, ext],
        t,
        new Set([ext.id])
      ).map((b) => b.id)
    ).toEqual(["dunning-past-due-processing"])
  })

  it("leaves a cancellation in grace to the scheduled-cancel banner", () => {
    expect(
      computeDunningBanners(
        subscription({
          status: "grace",
          grace_until: "2099-09-08T00:00:00Z",
          scheduled_cancel_at: "2026-09-02T00:00:00Z",
        }),
        [],
        t
      )
    ).toEqual([])
  })

  it("shows nothing for a plain active subscription", () => {
    expect(computeDunningBanners(subscription(), [], t)).toEqual([])
  })
})
