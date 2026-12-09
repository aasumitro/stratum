import type { OrganizationRole } from "@/types/organization"
import matrix from "./permissions-matrix.json"

// The capability catalogue: the lowest built-in role holding each feature/action
// pair. The API's catalogue is tested against this same file.
type Matrix = typeof matrix

export type PermissionFeature = keyof Matrix
export type PermissionAction = {
  [F in PermissionFeature]: keyof Matrix[F]
}[PermissionFeature]
export type Capability = {
  [F in PermissionFeature]: `${F}.${keyof Matrix[F] & string}`
}[PermissionFeature]

const ROLE_RANK: Record<OrganizationRole, number> = {
  member: 0,
  admin: 1,
  owner: 2,
}

export const PERMISSION_MATRIX = matrix as Record<
  PermissionFeature,
  Partial<Record<PermissionAction, OrganizationRole>>
>

// Whether a built-in role holds a feature/action pair. Custom grants come on
// top of it; `usePermissions().can` combines both.
export function hasPermission(
  role: OrganizationRole | undefined,
  feature: PermissionFeature,
  action: PermissionAction
): boolean {
  const required = PERMISSION_MATRIX[feature]?.[action]
  return !!required && !!role && ROLE_RANK[role] >= ROLE_RANK[required]
}
