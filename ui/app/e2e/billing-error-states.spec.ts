import { test, expect, type Page } from "@playwright/test"
import { loginAsTestAccount } from "./helpers/login"

// A billing query that fails with a server error shows a retry in place of the
// surface's empty state, and the retry restores the surface.

const json = (body: unknown, status = 200) => ({
  status,
  contentType: "application/json",
  body: JSON.stringify(body),
})

const serverError = json(
  {
    status: { error: true, message: "Something went wrong. Please try again." },
  },
  500
)

async function mockBillingAPIs(page: Page) {
  // Wildcard fallback to prevent "Unable to connect"
  await page.route("**/v1/**", async (route) => {
    if (route.request().method() !== "GET") return route.continue()
    return route.fulfill(json({ data: [], status: { error: false } }))
  })

  await page.route("**/v1/me", async (route) => {
    if (route.request().method() !== "GET") return route.continue()
    return route.fulfill(
      json({
        data: {
          id: "e2e-user",
          auth_sub: "e2e-auth-sub",
          email: "e2e@example.com",
          full_name: "E2E User",
          avatar_url: "",
          preferences: { onboarding_completed: true },
        },
        status: { error: false },
        pagination: null,
      })
    )
  })

  await page.route("**/v1/organizations", async (route) => {
    if (route.request().method() !== "GET") return route.continue()
    return route.fulfill(
      json({
        data: [
          { id: "org-1", name: "E2E Org", slug: "e2e-org", role: "owner" },
        ],
        status: { error: false },
        pagination: null,
      })
    )
  })

  await page.route("**/v1/organizations/org-1/billing", async (route) => {
    if (route.request().method() !== "GET") return route.continue()
    return route.fulfill(
      json({
        data: {
          plan: "solo",
          cycle: "monthly",
          status: "active",
          currency: "USD",
          period_end: "2099-01-01T00:00:00Z",
          max_extendable_months: 24,
        },
        status: { error: false },
      })
    )
  })

  // PendingChangesBar reads the preview as an object, not the wildcard's array.
  await page.route(
    "**/v1/organizations/org-1/billing/preview*",
    async (route) => {
      if (route.request().method() !== "GET") return route.continue()
      return route.fulfill(
        json({
          data: {
            plan: "solo",
            cycle: "monthly",
            currency: "USD",
            plan_line_cents: 900,
            total_cents: 900,
          },
          status: { error: false },
        })
      )
    }
  )
}

test.beforeEach(async ({ page }) => {
  test.skip(
    !process.env.TEST_ACCOUNT_OWNER_EMAIL,
    "TEST_ACCOUNT_OWNER_EMAIL not set"
  )
  await mockBillingAPIs(page)
  await loginAsTestAccount(page)
})

test("a failed subscription load shows a retry that restores the card", async ({
  page,
}) => {
  // The subscription fails until the API "recovers", just before the retry.
  let failing = true
  await page.route("**/v1/organizations/org-1/billing", async (route) => {
    if (route.request().method() !== "GET" || !failing) return route.fallback()
    return route.fulfill(serverError)
  })

  await page.goto("/organization/org-1/billing")
  const retry = page.getByRole("button", { name: "Try again" })
  await expect(retry.first()).toBeVisible()
  await expect(page.getByText("No active subscription.")).toHaveCount(0)

  failing = false
  await retry.first().click()
  await expect(page.getByRole("button", { name: /^extend$/i })).toBeVisible()
  await expect(retry).toHaveCount(0)
})

test("the extend dialog cannot continue without the plan catalog", async ({
  page,
}) => {
  await page.route(
    "**/v1/organizations/org-1/billing/plans/catalog",
    async (route) => {
      if (route.request().method() !== "GET") return route.fallback()
      return route.fulfill(serverError)
    }
  )

  await page.goto("/organization/org-1/billing")
  await page.getByRole("button", { name: /^extend$/i }).click()

  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("button", { name: "Try again" })).toBeVisible()
  await expect(dialog.getByRole("button", { name: /continue/i })).toBeDisabled()
  await expect(dialog.getByText(/subtotal/i)).toHaveCount(0)
})
