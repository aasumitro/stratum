// @vitest-environment jsdom
//
// Render-level tests for the Webhooks panel's gating: a member whose custom
// role manages endpoint wh-1 gets that endpoint's controls and retries, gets
// none on wh-2, and cannot add an endpoint; an organization-wide manage grant
// can add one; a viewer with no endpoint is told so. Mocks the webhooks hook
// module, the child panels and usePermissions (fed by the real fold).
import { createElement } from "react"
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import i18n from "@/lib/i18n"
import type { OrganizationAccess, WebhookEndpoint } from "@/types/organization"
import { WebhooksPanel } from "./webhooks-panel"

const endpoints = [
  { id: "wh-1", url: "https://example.com/one", enabled: true },
  { id: "wh-2", url: "https://example.com/two", enabled: true },
] as WebhookEndpoint[]
const manageWh1: OrganizationAccess = {
  role: "member",
  capabilities: [],
  resources: { "wh-1": ["webhooks.manage", "webhooks.view"] },
}

const mocked = vi.hoisted(() => ({
  access: undefined as OrganizationAccess | undefined,
  endpoints: [] as WebhookEndpoint[],
}))

vi.mock("@tanstack/react-router", () => ({ useNavigate: () => vi.fn() }))

vi.mock("@/hooks/use-permissions", async (importOriginal) => {
  const actual =
    await importOriginal<typeof import("@/hooks/use-permissions")>()
  return {
    ...actual,
    usePermissions: () => actual.permissionsFor("member", mocked.access),
  }
})

vi.mock("@/features/organization/hooks/use-webhooks", () => ({
  useWebhooksContentState: () => ({
    state: "available",
    hasWebhooksFeature: true,
    endpoints: mocked.endpoints,
  }),
  useDeleteWebhook: () => ({ mutate: vi.fn(), isPending: false }),
  useSendWebhookTestEvent: () => ({ mutate: vi.fn(), isPending: false }),
}))

vi.mock("./webhook-deliveries-panel", () => ({
  WebhookDeliveriesPanel: ({ canManage }: { canManage: boolean }) =>
    createElement("p", null, canManage ? "retries shown" : "retries hidden"),
}))
vi.mock("./webhook-sparkline", () => ({ WebhookSparkline: () => null }))
vi.mock("./webhook-form-panel", () => ({ WebhookFormPanel: () => null }))
vi.mock("./rotate-secret-panel", () => ({ RotateSecretPanel: () => null }))

beforeEach(async () => {
  await i18n.changeLanguage("en")
  mocked.access = manageWh1
  mocked.endpoints = endpoints
})

afterEach(cleanup)

function renderPanel(webhookId?: string) {
  render(
    createElement(WebhooksPanel, {
      organizationId: "org-1",
      open: true,
      webhookId,
      onOpenChange: vi.fn(),
    })
  )
}

describe("WebhooksPanel with an endpoint grant", () => {
  it("lists the endpoints without the add tile", () => {
    renderPanel()
    expect(screen.getByText("https://example.com/one")).toBeTruthy()
    expect(screen.queryByText("Add Endpoint")).toBeNull()
  })

  it("gives the granted endpoint its controls", () => {
    renderPanel("wh-1")
    expect(screen.getByText("Edit")).toBeTruthy()
    expect(screen.getByText("Rotate secret")).toBeTruthy()
    expect(screen.getByText("retries shown")).toBeTruthy()
  })

  it("gives another endpoint none", () => {
    renderPanel("wh-2")
    expect(screen.queryByText("Edit")).toBeNull()
    expect(screen.queryByText("Rotate secret")).toBeNull()
    expect(screen.getByText("retries hidden")).toBeTruthy()
  })
})

describe("WebhooksPanel with an organization-wide grant", () => {
  it("offers the add tile to webhooks.manage", () => {
    mocked.access = {
      role: "member",
      capabilities: ["webhooks.manage", "webhooks.view"],
      resources: {},
    }
    renderPanel()
    expect(screen.getByText("Add Endpoint")).toBeTruthy()
  })

  it("tells a viewer there is no endpoint, with nothing to add", () => {
    mocked.access = {
      role: "member",
      capabilities: ["webhooks.view"],
      resources: {},
    }
    mocked.endpoints = []
    renderPanel()
    expect(screen.getByText("No webhook endpoints yet.")).toBeTruthy()
    expect(screen.queryByText("Add Endpoint")).toBeNull()
  })
})
