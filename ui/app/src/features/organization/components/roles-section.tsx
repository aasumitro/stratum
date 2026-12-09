import { useState, type ReactNode } from "react"
import { useTranslation } from "react-i18next"
import { IconShieldPlus } from "@tabler/icons-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardAction,
  CardContent,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { ConfirmationDialog } from "@/components/shared/confirmation-dialog"
import { EmptyState } from "@/components/shared/empty-state"
import { SettingsSection } from "@/features/organization/components/settings-section"
import { RoleFormDialog } from "@/features/organization/components/role-form-dialog"
import { RoleGrantDialog } from "@/features/organization/components/role-grant-dialog"
import { useOrganizationMembers } from "@/features/organization/hooks/use-members"
import {
  useDeleteRole,
  useRevokeGrant,
  useRoles,
} from "@/features/organization/hooks/use-roles"
import { useWebhooks } from "@/features/organization/hooks/use-webhooks"
import {
  capabilityLabel,
  memberLabel,
} from "@/features/organization/utils/role-labels"
import type { CustomRole, CustomRoleGrant } from "@/types/organization"

interface Props {
  organizationId: string
  titleBadge?: ReactNode
}

// The Roles section of Settings: the owner's custom roles, who holds each
// and on what scope. Only rendered for a caller who can manage roles.
export function RolesSection({ organizationId, titleBadge }: Props) {
  const { t } = useTranslation()
  const { data, isLoading, isError, refetch } = useRoles(organizationId)
  const { data: membersData, isSuccess: membersLoaded } =
    useOrganizationMembers(organizationId)
  const { data: webhooksData } = useWebhooks(organizationId)
  const { mutate: deleteRole, isPending: deleting } =
    useDeleteRole(organizationId)
  const { mutate: revoke, isPending: revoking } = useRevokeGrant(organizationId)
  const [editing, setEditing] = useState<CustomRole | "new" | null>(null)
  const [granting, setGranting] = useState<CustomRole | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<CustomRole | null>(null)
  const [revokeTarget, setRevokeTarget] = useState<{
    role: CustomRole
    grant: CustomRoleGrant
  } | null>(null)

  const view = data?.data
  const roles = view?.roles ?? []
  const atLimit = !!view && roles.length >= view.limit
  const members = membersData?.data ?? []
  const endpoints = webhooksData?.data ?? []

  function grantee(g: CustomRoleGrant) {
    const m = members.find((x) => x.auth_sub === g.auth_sub)
    return m ? memberLabel(m) : g.auth_sub
  }

  function scope(g: CustomRoleGrant) {
    if (!g.webhook_endpoint_id)
      return t("organization.customRoles.wholeOrganization")
    return (
      endpoints.find((e) => e.id === g.webhook_endpoint_id)?.url ??
      g.webhook_endpoint_id
    )
  }

  return (
    <SettingsSection
      id="roles"
      title={t("organization.settings.sections.roles")}
      titleBadge={titleBadge}
      description={t("organization.customRoles.settingsDescription")}
      isLoading={isLoading}
      isError={isError}
      onRetry={() => void refetch()}
      actions={
        view && (
          <>
            <Button
              size="sm"
              disabled={atLimit}
              onClick={() => setEditing("new")}
            >
              {t("organization.customRoles.create")}
            </Button>
            {atLimit && (
              <p className="text-xs text-muted-foreground">
                {t("organization.customRoles.limitReached", {
                  limit: view.limit,
                })}
              </p>
            )}
          </>
        )
      }
    >
      {roles.length === 0 ? (
        <div className="rounded-xl border bg-card">
          <EmptyState
            icon={IconShieldPlus}
            title={t("organization.customRoles.emptyTitle")}
            description={t("organization.customRoles.emptyDescription")}
            action={{
              label: t("organization.customRoles.create"),
              onClick: () => setEditing("new"),
            }}
          />
        </div>
      ) : (
        <div className="flex flex-col gap-3">
          {roles.map((role) => (
            <Card
              key={role.id}
              size="sm"
              role="group"
              aria-labelledby={`role-title-${role.id}`}
            >
              <CardHeader>
                <CardTitle id={`role-title-${role.id}`}>{role.name}</CardTitle>
                <div className="flex flex-wrap gap-1">
                  {role.capabilities.map((c) => (
                    <Badge key={c} variant="outline">
                      {capabilityLabel(t, c)}
                    </Badge>
                  ))}
                </div>
                <CardAction className="flex gap-1">
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={!membersLoaded}
                    onClick={() => setGranting(role)}
                  >
                    {t("organization.customRoles.grant")}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setEditing(role)}
                  >
                    {t("organization.customRoles.edit")}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setDeleteTarget(role)}
                  >
                    {t("organization.customRoles.delete")}
                  </Button>
                </CardAction>
              </CardHeader>
              <CardContent>
                {role.grants.length === 0 ? (
                  <p className="text-xs text-muted-foreground">
                    {t("organization.customRoles.noGrants")}
                  </p>
                ) : (
                  <ul className="divide-y">
                    {role.grants.map((g) => (
                      <li
                        key={g.id}
                        className="flex items-center justify-between gap-2 py-2"
                      >
                        <div className="min-w-0">
                          <p className="truncate text-sm">{grantee(g)}</p>
                          <p className="truncate text-xs text-muted-foreground">
                            {scope(g)}
                          </p>
                        </div>
                        <Button
                          size="sm"
                          variant="ghost"
                          aria-label={t("organization.customRoles.revokeAria", {
                            role: role.name,
                            member: grantee(g),
                            scope: scope(g),
                          })}
                          onClick={() => setRevokeTarget({ role, grant: g })}
                        >
                          {t("organization.customRoles.revoke")}
                        </Button>
                      </li>
                    ))}
                  </ul>
                )}
              </CardContent>
            </Card>
          ))}
        </div>
      )}

      {editing && view && (
        <RoleFormDialog
          key={editing === "new" ? "new" : editing.id}
          organizationId={organizationId}
          open
          onOpenChange={(open) => !open && setEditing(null)}
          role={editing === "new" ? undefined : editing}
          grantable={view.grantable}
        />
      )}
      {deleteTarget && (
        <ConfirmationDialog
          open
          onOpenChange={(open) => !open && setDeleteTarget(null)}
          render={<span className="hidden" />}
          nativeButton={false}
          title={t("organization.customRoles.deleteTitle", {
            name: deleteTarget.name,
          })}
          description={t("organization.customRoles.deleteDescription")}
          consequences={
            deleteTarget.grants.length > 0
              ? [
                  t("organization.customRoles.deleteGrants", {
                    count: deleteTarget.grants.length,
                  }),
                ]
              : undefined
          }
          confirmLabel={t("organization.customRoles.delete")}
          pending={deleting}
          onConfirm={() =>
            deleteRole(deleteTarget.id, {
              onSettled: () => setDeleteTarget(null),
            })
          }
        >
          {null}
        </ConfirmationDialog>
      )}
      {revokeTarget && (
        <ConfirmationDialog
          open
          onOpenChange={(open) => !open && setRevokeTarget(null)}
          render={<span className="hidden" />}
          nativeButton={false}
          title={t("organization.customRoles.revokeTitle", {
            role: revokeTarget.role.name,
            member: grantee(revokeTarget.grant),
          })}
          description={t("organization.customRoles.revokeDescription", {
            scope: scope(revokeTarget.grant),
          })}
          consequences={[t("organization.customRoles.revokeConsequence")]}
          confirmLabel={t("organization.customRoles.revoke")}
          pending={revoking}
          onConfirm={() =>
            revoke(
              { roleId: revokeTarget.role.id, grantId: revokeTarget.grant.id },
              { onSettled: () => setRevokeTarget(null) }
            )
          }
        >
          {null}
        </ConfirmationDialog>
      )}
      {granting && view && (
        <RoleGrantDialog
          key={granting.id}
          organizationId={organizationId}
          role={granting}
          open
          onOpenChange={(open) => !open && setGranting(null)}
          members={members.filter((m) => m.role !== "owner")}
          endpoints={endpoints}
          webhookCapabilities={view.webhook_capabilities}
        />
      )}
    </SettingsSection>
  )
}
