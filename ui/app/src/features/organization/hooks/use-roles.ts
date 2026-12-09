import { useQueryClient } from "@tanstack/react-query"
import { useTranslation } from "react-i18next"
import { toast } from "sonner"
import { useHTTPQuery } from "@/lib/api/query"
import {
  useHTTPActionDelete,
  useHTTPActionPatch,
  useHTTPActionPost,
} from "@/lib/api/action"
import { handleHttpError } from "@/lib/api/error"
import { queryKeys } from "@/lib/api/keys"
import { API } from "@/lib/api/path"
import type { Capability } from "@/lib/permissions-matrix"
import type {
  CustomRole,
  CustomRoleGrant,
  CustomRoles,
} from "@/types/organization"

interface RoleBody {
  name: string
  capabilities: Capability[]
}

export function useRoles(organizationId: string) {
  return useHTTPQuery<CustomRoles>({
    queryKey: queryKeys.organizations.roles(organizationId),
    url: API.organizations(organizationId, "roles"),
  })
}

function useRolesChanged(organizationId: string, message: string) {
  const queryClient = useQueryClient()
  const { t } = useTranslation()
  const refresh = () => {
    void queryClient.invalidateQueries({
      queryKey: queryKeys.organizations.roles(organizationId),
    })
    void queryClient.invalidateQueries({
      queryKey: queryKeys.organizations.detail(organizationId),
      exact: true,
    })
  }
  // A refusal can mean the page is stale: the role, grant, member or endpoint
  // is already gone, or another tab took the name.
  const refreshAll = () => {
    refresh()
    void queryClient.invalidateQueries({
      queryKey: queryKeys.organizations.members(organizationId),
    })
    void queryClient.invalidateQueries({
      queryKey: queryKeys.organizations.webhooks(organizationId),
    })
  }
  return {
    onSuccess: () => {
      toast.success(t(message))
      refresh()
    },
    onError: (err: unknown) => {
      handleHttpError(err)
      refreshAll()
    },
    // For the dialogs, which show the error inline.
    onRefused: refreshAll,
  }
}

export function useCreateRole(organizationId: string) {
  const { onSuccess, onRefused } = useRolesChanged(
    organizationId,
    "organization.customRoles.created"
  )
  return useHTTPActionPost<CustomRole, RoleBody>({
    url: API.organizations(organizationId, "roles"),
    options: { onSuccess, onError: onRefused },
  })
}

export function useUpdateRole(organizationId: string, roleId: string) {
  const { onSuccess, onRefused } = useRolesChanged(
    organizationId,
    "organization.customRoles.updated"
  )
  return useHTTPActionPatch<CustomRole, RoleBody>({
    url: API.organizations(organizationId, "roles", roleId),
    options: { onSuccess, onError: onRefused },
  })
}

export function useDeleteRole(organizationId: string) {
  const options = useRolesChanged(
    organizationId,
    "organization.customRoles.deleted"
  )
  return useHTTPActionDelete<void, string>({
    url: (id) => API.organizations(organizationId, "roles", id),
    options,
  })
}

export function useGrantRole(organizationId: string, roleId: string) {
  const { onSuccess, onRefused } = useRolesChanged(
    organizationId,
    "organization.customRoles.granted"
  )
  return useHTTPActionPost<
    CustomRoleGrant,
    { auth_sub: string; webhook_endpoint_id?: string }
  >({
    url: API.organizations(organizationId, "roles", roleId, "grants"),
    options: { onSuccess, onError: onRefused },
  })
}

export function useRevokeGrant(organizationId: string) {
  const options = useRolesChanged(
    organizationId,
    "organization.customRoles.revoked"
  )
  return useHTTPActionDelete<void, { roleId: string; grantId: string }>({
    url: ({ roleId, grantId }) =>
      API.organizations(organizationId, "roles", roleId, "grants", grantId),
    options,
  })
}
