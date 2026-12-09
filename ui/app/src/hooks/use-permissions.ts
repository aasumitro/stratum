import { useActiveOrganization } from "@/hooks/use-active-organization"
import { useBillingStatus } from "@/hooks/use-billing-status"
import { useOrganization } from "@/features/organization/hooks/use-organization"
import {
  hasPermission,
  type Capability,
  type PermissionAction,
  type PermissionFeature,
} from "@/lib/permissions-matrix"
import type { OrganizationAccess, OrganizationRole } from "@/types/organization"

// What the caller may do in the active organization. The API's RBAC is the
// enforcement; this only decides what to show.
export interface RolePermissions {
  role: OrganizationRole | undefined
  isOwner: boolean
  // Whether the caller holds capability on the whole organization or, with
  // resourceId, on that one resource.
  can: (capability: Capability, resourceId?: string) => boolean
  canManageMembers: boolean
  canViewInvitations: boolean
  canViewBilling: boolean
  canActOnBilling: boolean
  canAccessWebhooks: boolean
  canCreateWebhooks: boolean
  canAccessAuditLog: boolean
  canAccessSecurity: boolean
  canEditSettings: boolean
  canUploadLogo: boolean
  canManageRoles: boolean
}

export interface Permissions extends RolePermissions {
  // True while a non-owner's custom-role grants have not arrived yet. Grants
  // only add, so a guard that would close a page waits on it; nothing else
  // has to.
  accessPending: boolean
  isBillingBlocked: boolean
  isSuspended: boolean
  hasPendingInvoice: boolean
  activationUnpaid: boolean
  hasBlockingInvoice: boolean
}

// permissionsFor folds a built-in role and the custom grants in access into
// the checks. An undefined role grants nothing.
export function permissionsFor(
  role: OrganizationRole | undefined,
  access: OrganizationAccess | undefined
): RolePermissions {
  const can = (capability: Capability, resourceId?: string) => {
    const [feature, action] = capability.split(".") as [
      PermissionFeature,
      PermissionAction,
    ]
    return (
      hasPermission(role, feature, action) ||
      (!!role && !!access?.capabilities.includes(capability)) ||
      (!!role &&
        !!resourceId &&
        !!access?.resources[resourceId]?.includes(capability))
    )
  }
  const viewsAnyEndpoint =
    !!role &&
    Object.values(access?.resources ?? {}).some((caps) =>
      caps.includes("webhooks.view")
    )
  return {
    role,
    isOwner: role === "owner",
    can,
    canManageMembers: can("members.manage"),
    canViewInvitations: can("invitations.view"),
    canViewBilling: can("billing.view"),
    canActOnBilling: can("billing.manage"),
    canAccessWebhooks: can("webhooks.view") || viewsAnyEndpoint,
    canCreateWebhooks: can("webhooks.manage"),
    canAccessAuditLog: can("auditLog.view"),
    canAccessSecurity: can("settingsSecurity.view"),
    canEditSettings: can("settingsGeneral.edit"),
    canUploadLogo: can("settingsGeneral.uploadLogo"),
    canManageRoles: can("roles.manage"),
  }
}

export function usePermissions(): Permissions {
  const { organizationId, role: listRole } = useActiveOrganization()
  const detail = useOrganization(organizationId ?? "", {
    enabled: !!organizationId,
  })
  const billing = useBillingStatus()

  return {
    ...permissionsFor(listRole, detail.data?.data?.access),
    // The owner already holds every capability. A failed detail leaves the
    // built-in role alone.
    accessPending: detail.isLoading && listRole !== "owner",
    isBillingBlocked: billing.isBillingBlocked,
    isSuspended: billing.isSuspended,
    hasPendingInvoice: billing.hasPendingInvoice,
    activationUnpaid: billing.activationUnpaid,
    hasBlockingInvoice: billing.hasBlockingInvoice,
  }
}
