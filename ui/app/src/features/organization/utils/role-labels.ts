import type { TFunction } from "i18next"
import type { Capability } from "@/lib/permissions-matrix"
import type { Member } from "@/types/organization"

// The label the permissions reference uses for a feature/action pair.
export function capabilityLabel(t: TFunction, capability: Capability) {
  const [feature, action] = capability.split(".")
  return `${t(`organization.permissions.features.${feature}`)} · ${t(`organization.permissions.actions.${action}`)}`
}

export function memberLabel(
  m: Pick<Member, "full_name" | "email" | "auth_sub">
) {
  return m.full_name || m.email || m.auth_sub
}
