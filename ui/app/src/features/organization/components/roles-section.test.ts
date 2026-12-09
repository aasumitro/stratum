// @vitest-environment jsdom
//
// Render-level tests for the Roles section and its two dialogs: the section
// lists each role with its capabilities and grants, and revokes only after a
// confirmation; the role form keeps webhooks.view checked and locked while
// webhooks.manage is; the grant dialog offers one endpoint only for a role
// with a webhook capability in an organization with endpoints, sends the
// endpoint only for that scope, and never widens it. Mocks the roles, members
// and webhooks hook modules, the components' data and mutation boundary.
import { createElement } from "react"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import i18n from "@/lib/i18n"
import type { CustomRole, Member, WebhookEndpoint } from "@/types/organization"
import { RolesSection } from "./roles-section"
import { RoleFormDialog } from "./role-form-dialog"
import { RoleGrantDialog } from "./role-grant-dialog"

const { createMock, grantMock, revokeMock } = vi.hoisted(() => ({
  createMock: vi.fn(),
  grantMock: vi.fn(),
  revokeMock: vi.fn(),
}))

const integrations: CustomRole = {
  id: "role-1",
  name: "Integrations",
  capabilities: ["webhooks.manage", "webhooks.view"],
  created_at: "2026-12-01T00:00:00Z",
  grants: [
    {
      id: "grant-1",
      role_id: "role-1",
      auth_sub: "u-ana",
      webhook_endpoint_id: "wh-1",
      created_at: "2026-12-01T00:00:00Z",
    },
  ],
}
const auditors: CustomRole = {
  id: "role-2",
  name: "Auditors",
  capabilities: ["auditLog.view"],
  created_at: "2026-12-02T00:00:00Z",
  grants: [],
}
const ana = { auth_sub: "u-ana", full_name: "Ana", role: "member" } as Member
const endpoint = {
  id: "wh-1",
  url: "https://example.com/hook",
} as WebhookEndpoint

vi.mock("@/features/organization/hooks/use-roles", () => ({
  useRoles: () => ({
    data: {
      data: {
        roles: [integrations, auditors],
        grantable: [
          "auditLog.view",
          "billing.view",
          "webhooks.manage",
          "webhooks.view",
        ],
        webhook_capabilities: ["webhooks.manage", "webhooks.view"],
        limit: 10,
      },
    },
    isLoading: false,
    isError: false,
  }),
  useCreateRole: () => ({ mutate: createMock, isPending: false }),
  useUpdateRole: () => ({ mutate: vi.fn(), isPending: false }),
  useDeleteRole: () => ({ mutate: vi.fn(), isPending: false }),
  useGrantRole: () => ({ mutate: grantMock, isPending: false }),
  useRevokeGrant: () => ({ mutate: revokeMock, isPending: false }),
}))

vi.mock("@/features/organization/hooks/use-members", () => ({
  useOrganizationMembers: () => ({ data: { data: [ana] }, isSuccess: true }),
}))

vi.mock("@/features/organization/hooks/use-webhooks", () => ({
  useWebhooks: () => ({ data: { data: [endpoint] } }),
}))

beforeEach(async () => {
  await i18n.changeLanguage("en")
  createMock.mockReset()
  grantMock.mockReset()
  revokeMock.mockReset()
})

afterEach(cleanup)

function checkbox(label: string): HTMLElement {
  const row = screen.getByText(label).closest("label")
  const box = row?.querySelector<HTMLElement>('[role="checkbox"]')
  if (!box) throw new Error(`no checkbox labelled ${label}`)
  return box
}

describe("RolesSection", () => {
  it("lists each role with its capabilities and grants", () => {
    render(createElement(RolesSection, { organizationId: "org-1" }))
    expect(screen.getByText("Integrations")).toBeTruthy()
    expect(screen.getByText("Webhooks · Manage")).toBeTruthy()
    expect(screen.getByText("Ana")).toBeTruthy()
    expect(screen.getByText("https://example.com/hook")).toBeTruthy()
    expect(screen.getByText("Not granted to anyone yet.")).toBeTruthy()
    expect(screen.getByRole("button", { name: "Create role" })).toBeTruthy()
  })

  it("revokes a grant only after the confirmation", () => {
    render(createElement(RolesSection, { organizationId: "org-1" }))
    fireEvent.click(
      screen.getByRole("button", {
        name: "Revoke Integrations from Ana, https://example.com/hook",
      })
    )
    expect(revokeMock).not.toHaveBeenCalled()
    expect(screen.getByText("Revoke Integrations from Ana?")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Revoke" }))
    expect(revokeMock).toHaveBeenCalledWith(
      { roleId: "role-1", grantId: "grant-1" },
      expect.anything()
    )
  })
})

describe("RoleFormDialog", () => {
  it("keeps webhooks.view checked and locked while webhooks.manage is", () => {
    render(
      createElement(RoleFormDialog, {
        organizationId: "org-1",
        open: true,
        onOpenChange: vi.fn(),
        grantable: [
          "auditLog.view",
          "billing.view",
          "webhooks.manage",
          "webhooks.view",
        ],
      })
    )
    fireEvent.click(checkbox("Webhooks · Manage"))
    const view = checkbox("Webhooks · View")
    expect(view.getAttribute("aria-checked")).toBe("true")
    expect(view.hasAttribute("data-disabled")).toBe(true)
    expect(
      screen.getByText("Managing webhooks includes viewing them.")
    ).toBeTruthy()

    fireEvent.change(screen.getByLabelText("Name"), {
      target: { value: "  Integrations  " },
    })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    expect(createMock).toHaveBeenCalledWith(
      {
        name: "Integrations",
        capabilities: ["webhooks.manage", "webhooks.view"],
      },
      expect.anything()
    )
  })
})

describe("RoleGrantDialog", () => {
  const props = {
    organizationId: "org-1",
    open: true,
    onOpenChange: vi.fn(),
    members: [ana],
    webhookCapabilities: [
      "webhooks.manage",
      "webhooks.view",
    ] as CustomRole["capabilities"],
  }

  it("offers one endpoint for a role with a webhook capability", () => {
    render(
      createElement(RoleGrantDialog, {
        ...props,
        role: integrations,
        endpoints: [endpoint],
      })
    )
    expect(screen.getByText("Whole organization")).toBeTruthy()
    expect(screen.getByText("One webhook endpoint")).toBeTruthy()
  })

  it("offers only the whole organization otherwise", () => {
    render(
      createElement(RoleGrantDialog, {
        ...props,
        role: auditors,
        endpoints: [endpoint],
      })
    )
    expect(screen.getByText("Whole organization")).toBeTruthy()
    expect(screen.queryByText("One webhook endpoint")).toBeNull()
    cleanup()

    render(
      createElement(RoleGrantDialog, {
        ...props,
        role: integrations,
        endpoints: [],
      })
    )
    expect(screen.queryByText("One webhook endpoint")).toBeNull()
  })

  it("sends the endpoint only for that scope and never widens it", () => {
    const grantButton = () =>
      screen.getByRole("button", { name: "Grant" }) as HTMLButtonElement
    const { rerender } = render(
      createElement(RoleGrantDialog, {
        ...props,
        role: integrations,
        endpoints: [endpoint],
      })
    )
    pick("Member", "Ana")
    fireEvent.click(grantButton())
    expect(grantMock).toHaveBeenLastCalledWith(
      { auth_sub: "u-ana" },
      expect.anything()
    )

    fireEvent.click(screen.getByRole("radio", { name: "One webhook endpoint" }))
    expect(grantButton().disabled).toBe(true)
    pick("One webhook endpoint", "https://example.com/hook")
    fireEvent.click(grantButton())
    expect(grantMock).toHaveBeenLastCalledWith(
      { auth_sub: "u-ana", webhook_endpoint_id: "wh-1" },
      expect.anything()
    )

    // The endpoint goes away: Grant waits rather than grant organization-wide.
    rerender(
      createElement(RoleGrantDialog, {
        ...props,
        role: integrations,
        endpoints: [],
      })
    )
    expect(grantButton().disabled).toBe(true)
  })
})

function pick(select: string, option: string) {
  fireEvent.click(screen.getByRole("combobox", { name: select }))
  fireEvent.click(screen.getByRole("option", { name: option }))
}
