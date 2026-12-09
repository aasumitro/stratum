// @vitest-environment jsdom
//
// The hook module loads the API client, whose i18n setup reads localStorage.
import { renderHook } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import { permissionsFor, usePermissions } from "./use-permissions"
import type { OrganizationAccess, OrganizationRole } from "@/types/organization"

const mocked = vi.hoisted(() => ({
  role: "member" as OrganizationRole,
  detailLoading: true,
  access: undefined as OrganizationAccess | undefined,
}))

vi.mock("@/hooks/use-active-organization", () => ({
  useActiveOrganization: () => ({
    organizationId: "org-1",
    role: mocked.role,
  }),
}))
vi.mock("@/features/organization/hooks/use-organization", () => ({
  useOrganization: () => ({
    isLoading: mocked.detailLoading,
    data: mocked.access ? { data: { access: mocked.access } } : undefined,
  }),
}))
vi.mock("@/hooks/use-billing-status", () => ({ useBillingStatus: () => ({}) }))

// The built-in set comes from the role; access carries the grants on top.
const memberWith = (
  capabilities: OrganizationAccess["capabilities"],
  resources: OrganizationAccess["resources"] = {}
): OrganizationAccess => ({ role: "member", capabilities, resources })

describe("permissionsFor", () => {
  it("grants nothing while the role is unknown", () => {
    const p = permissionsFor(undefined, memberWith(["auditLog.view"]))
    expect(p.can("members.view")).toBe(false)
    expect(p.can("auditLog.view")).toBe(false)
    expect(p.canAccessWebhooks).toBe(false)
  })

  it("gives the owner every capability", () => {
    const p = permissionsFor("owner", undefined)
    expect(p.isOwner).toBe(true)
    expect(p.canManageRoles).toBe(true)
    expect(p.canCreateWebhooks).toBe(true)
    expect(p.canActOnBilling).toBe(true)
  })

  it("keeps the admin's built-in set", () => {
    const p = permissionsFor("admin", undefined)
    expect(p.canManageMembers).toBe(true)
    expect(p.canViewInvitations).toBe(true)
    expect(p.canUploadLogo).toBe(true)
    expect(p.canAccessAuditLog).toBe(true)
    expect(p.canViewBilling).toBe(true)
    expect(p.canAccessWebhooks).toBe(false)
    expect(p.canManageRoles).toBe(false)
    expect(p.canEditSettings).toBe(false)
  })

  it("keeps the member's built-in set, with or without the detail", () => {
    for (const access of [memberWith([]), undefined]) {
      const p = permissionsFor("member", access)
      expect(p.can("members.view")).toBe(true)
      expect(p.canManageMembers).toBe(false)
      expect(p.canAccessAuditLog).toBe(false)
      expect(p.canViewBilling).toBe(false)
      expect(p.canAccessWebhooks).toBe(false)
    }
  })

  it("adds an organization-wide grant", () => {
    const p = permissionsFor("member", memberWith(["auditLog.view"]))
    expect(p.canAccessAuditLog).toBe(true)
    expect(p.canManageMembers).toBe(false)
  })

  it("scopes an endpoint grant to that endpoint", () => {
    const p = permissionsFor(
      "member",
      memberWith([], { "wh-1": ["webhooks.manage", "webhooks.view"] })
    )
    expect(p.can("webhooks.manage", "wh-1")).toBe(true)
    expect(p.can("webhooks.manage", "wh-2")).toBe(false)
    expect(p.can("webhooks.manage")).toBe(false)
    expect(p.canAccessWebhooks).toBe(true)
    expect(p.canCreateWebhooks).toBe(false)
  })
})

describe("usePermissions while the detail loads", () => {
  function permissions(role: OrganizationRole, detailLoading: boolean) {
    mocked.role = role
    mocked.detailLoading = detailLoading
    mocked.access = detailLoading ? undefined : memberWith(["auditLog.view"])
    return renderHook(() => usePermissions()).result.current
  }

  it("keeps a member's built-in powers and marks only their grants pending", () => {
    const loading = permissions("member", true)
    expect(loading.can("members.view")).toBe(true)
    expect(loading.canAccessAuditLog).toBe(false)
    expect(loading.accessPending).toBe(true)
    const loaded = permissions("member", false)
    expect(loaded.canAccessAuditLog).toBe(true)
    expect(loaded.accessPending).toBe(false)
  })

  it("never holds the owner back", () => {
    const p = permissions("owner", true)
    expect(p.isOwner).toBe(true)
    expect(p.canViewBilling).toBe(true)
    expect(p.canManageRoles).toBe(true)
    expect(p.accessPending).toBe(false)
  })
})
