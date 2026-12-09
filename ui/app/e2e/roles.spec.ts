import fs from "node:fs"
import { test, expect, type Page, type Route } from "@playwright/test"
import { loginAsTestAccount } from "./helpers/login"

const NOW = "2026-12-01T00:00:00Z"
// The owner holds every feature/action pair of the matrix.
const MATRIX: Record<string, Record<string, string>> = JSON.parse(
  fs.readFileSync(
    new URL("../src/lib/permissions-matrix.json", import.meta.url),
    "utf-8"
  )
)
const OWNER_ACCESS = {
  role: "owner",
  capabilities: Object.entries(MATRIX).flatMap(([feature, actions]) =>
    Object.keys(actions).map((action) => `${feature}.${action}`)
  ),
  resources: {},
}
const ENDPOINTS = [
  { id: "wh-1", url: "https://example.com/one" },
  { id: "wh-2", url: "https://example.com/two" },
].map((e) => ({ ...e, enabled: true, created_at: NOW, updated_at: NOW }))

function reply(route: Route, data: unknown, status = 200) {
  return route.fulfill({
    status,
    contentType: "application/json",
    body: JSON.stringify({ data, status: { error: false }, pagination: null }),
  })
}

// Answers every GET the Settings page makes for org-1, for a caller with the
// given access.
async function mockOrganization(
  page: Page,
  access: { role: string; capabilities: string[]; resources: object }
) {
  const get = (url: string, data: () => unknown) =>
    page.route(url, (route) =>
      route.request().method() === "GET"
        ? reply(route, data())
        : route.fallback()
    )

  await get("**/v1/**", () => [])
  await get("**/v1/me", () => ({
    id: "e2e-user",
    auth_sub: "e2e-auth-sub",
    email: "e2e@example.com",
    full_name: "E2E User",
    avatar_url: "",
    preferences: { onboarding_completed: true },
  }))
  await get("**/v1/organizations", () => [
    { id: "org-1", name: "E2E Org", slug: "e2e-org", role: access.role },
  ])
  await get("**/v1/organizations/org-1", () => ({
    id: "org-1",
    slug: "e2e-org",
    name: "E2E Org",
    status: "active",
    owner_id: "e2e-user",
    invite_code_enabled: false,
    timezone: "UTC",
    locale: "en",
    country_code: "ID",
    created_at: NOW,
    updated_at: NOW,
    access,
  }))
  await get("**/v1/organizations/org-1/billing/features", () => [
    { feature_id: "webhooks" },
  ])
  await get("**/v1/organizations/org-1/webhooks", () => ENDPOINTS)
  await get("**/v1/organizations/org-1/members", () => [
    {
      id: "m-owner",
      organization_id: "org-1",
      auth_sub: "e2e-auth-sub",
      role: "owner",
      status: "active",
      joined_at: NOW,
      full_name: "E2E User",
    },
    {
      id: "m-ana",
      organization_id: "org-1",
      auth_sub: "u-ana",
      role: "member",
      status: "active",
      joined_at: NOW,
      full_name: "Ana",
    },
  ])
}

test("the owner creates a role and grants it on one endpoint", async ({
  page,
}) => {
  test.skip(
    !process.env.TEST_ACCOUNT_OWNER_EMAIL,
    "TEST_ACCOUNT_OWNER_EMAIL not set"
  )
  await mockOrganization(page, OWNER_ACCESS)

  const roles: Record<string, unknown>[] = []
  const sent: { role?: unknown; grant?: unknown } = {}
  await page.route("**/v1/organizations/org-1/roles", (route) => {
    if (route.request().method() !== "POST")
      return reply(route, {
        roles,
        grantable: [
          "auditLog.view",
          "billing.view",
          "webhooks.manage",
          "webhooks.view",
        ],
        webhook_capabilities: ["webhooks.manage", "webhooks.view"],
        limit: 10,
      })
    sent.role = route.request().postDataJSON()
    roles.push({
      id: "role-1",
      ...(sent.role as object),
      created_at: NOW,
      grants: [],
    })
    return reply(route, roles[0], 201)
  })
  await page.route("**/v1/organizations/org-1/roles/role-1/grants", (route) => {
    sent.grant = route.request().postDataJSON()
    const grant = {
      id: "grant-1",
      role_id: "role-1",
      ...(sent.grant as object),
      created_at: NOW,
    }
    ;(roles[0].grants as unknown[]).push(grant)
    return reply(route, grant, 201)
  })

  await loginAsTestAccount(page)
  await page.goto("/organization/org-1/settings")
  const section = page.locator("section#roles")

  await section.getByRole("button", { name: "Create role" }).first().click()
  const form = page.getByRole("dialog", { name: "Create role" })
  await form.getByLabel("Name").fill("Integrations")
  await form.getByText("Webhooks · Manage").click()
  await form.getByRole("button", { name: "Save" }).click()
  await expect(form).toBeHidden()
  expect(sent.role).toEqual({
    name: "Integrations",
    capabilities: ["webhooks.manage", "webhooks.view"],
  })

  await section.getByRole("button", { name: "Grant" }).click()
  const grant = page.getByRole("dialog", { name: "Grant Integrations" })
  await grant.getByText("Select a member").click()
  await page.getByRole("option", { name: "Ana" }).click()
  await grant.getByText("One webhook endpoint").click()
  await grant.getByText("Select an endpoint").click()
  await page.getByRole("option", { name: "https://example.com/one" }).click()
  await grant.getByRole("button", { name: "Grant" }).click()
  await expect(grant).toBeHidden()
  expect(sent.grant).toEqual({
    auth_sub: "u-ana",
    webhook_endpoint_id: "wh-1",
  })
  await expect(section.getByText("Ana", { exact: true })).toBeVisible()
  await expect(section.getByText("https://example.com/one")).toBeVisible()
})

test("an endpoint grant opens that endpoint and nothing else", async ({
  page,
}) => {
  test.skip(
    !process.env.TEST_ACCOUNT_OWNER_EMAIL,
    "TEST_ACCOUNT_OWNER_EMAIL not set"
  )
  await mockOrganization(page, {
    role: "member",
    capabilities: ["members.view", "settingsGeneral.view"],
    resources: {
      "wh-1": ["webhooks.manage", "webhooks.view"],
      "wh-2": ["webhooks.view"],
    },
  })
  await loginAsTestAccount(page)

  await page.goto("/organization/org-1/settings")
  const heading = (name: string) =>
    page.getByRole("heading", { name, exact: true })
  await expect(heading("Webhooks")).toBeVisible()
  await expect(heading("Roles")).toHaveCount(0)
  await expect(heading("Audit log")).toHaveCount(0)

  await page.goto("/organization/org-1/settings?panel=webhooks")
  const panel = page.getByRole("dialog")
  await expect(panel.getByText("https://example.com/two")).toBeVisible()
  await expect(panel.getByText("Add Endpoint")).toHaveCount(0)

  await page.goto("/organization/org-1/settings?panel=webhooks&webhookId=wh-1")
  await expect(panel.getByRole("button", { name: "Edit" })).toBeVisible()

  await page.goto("/organization/org-1/settings?panel=webhooks&webhookId=wh-2")
  await expect(panel.getByRole("button", { name: /Back/ })).toBeVisible()
  await expect(panel.getByText("https://example.com/two")).toBeVisible()
  await expect(panel.getByRole("button", { name: "Edit" })).toHaveCount(0)
})
