import { useState } from "react"
import { useTranslation } from "react-i18next"
import { IconLoader2 } from "@tabler/icons-react"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Button } from "@/components/ui/button"
import { Label } from "@/components/ui/label"
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { parseApiError } from "@/lib/api/error"
import type { Capability } from "@/lib/permissions-matrix"
import { useGrantRole } from "@/features/organization/hooks/use-roles"
import { memberLabel } from "@/features/organization/utils/role-labels"
import type { CustomRole, Member, WebhookEndpoint } from "@/types/organization"

type Scope = "organization" | "endpoint"

interface Props {
  organizationId: string
  role: CustomRole
  open: boolean
  onOpenChange: (open: boolean) => void
  // Every member but the owner, who already holds every capability.
  members: Member[]
  endpoints: WebhookEndpoint[]
  webhookCapabilities: Capability[]
}

// Mount it with a key per role, so it starts empty for each role.
export function RoleGrantDialog({
  organizationId,
  role,
  open,
  onOpenChange,
  members,
  endpoints,
  webhookCapabilities,
}: Props) {
  const { t } = useTranslation()
  const [authSub, setAuthSub] = useState("")
  const [scope, setScope] = useState<Scope>("organization")
  const [endpointId, setEndpointId] = useState("")
  const [serverError, setServerError] = useState<string | null>(null)
  const { mutate: grant, isPending } = useGrantRole(organizationId, role.id)

  // Only a role with a webhook capability can be granted on one endpoint.
  const offersEndpoint =
    endpoints.length > 0 &&
    role.capabilities.some((c) => webhookCapabilities.includes(c))
  // The chosen scope stands even if the endpoints go away meanwhile: Grant
  // then waits for a new choice rather than widen to the organization.
  const onEndpoint = scope === "endpoint"
  const member = members.find((m) => m.auth_sub === authSub)
  const endpoint = endpoints.find((e) => e.id === endpointId)
  const ready = !!member && (!onEndpoint || !!endpoint)

  function submit() {
    setServerError(null)
    grant(
      {
        auth_sub: authSub,
        ...(onEndpoint ? { webhook_endpoint_id: endpointId } : {}),
      },
      {
        onSuccess: () => onOpenChange(false),
        onError: (err) =>
          setServerError(
            parseApiError(err, t("organization.customRoles.grantFailed"))
          ),
      }
    )
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>
            {t("organization.customRoles.grantTitle", { name: role.name })}
          </DialogTitle>
          <DialogDescription>
            {t("organization.customRoles.grantDescription")}
          </DialogDescription>
        </DialogHeader>

        {members.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            {t("organization.customRoles.noMembers")}
          </p>
        ) : (
          <div className="flex flex-col gap-4">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="grant-member">
                {t("organization.customRoles.member")}
              </Label>
              <Select
                value={authSub}
                onValueChange={(v) => {
                  setServerError(null)
                  setAuthSub(v ?? "")
                }}
              >
                <SelectTrigger id="grant-member" className="w-full">
                  <SelectValue
                    placeholder={t(
                      "organization.customRoles.memberPlaceholder"
                    )}
                  >
                    {member ? memberLabel(member) : undefined}
                  </SelectValue>
                </SelectTrigger>
                <SelectContent>
                  {members.map((m) => (
                    <SelectItem key={m.auth_sub} value={m.auth_sub}>
                      {memberLabel(m)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>

            <fieldset className="flex flex-col gap-2">
              <legend className="mb-1.5 text-sm font-medium">
                {t("organization.customRoles.scope")}
              </legend>
              <RadioGroup
                value={scope}
                onValueChange={(v) => {
                  setServerError(null)
                  setScope(v as Scope)
                }}
              >
                <label className="flex items-center gap-2 text-sm">
                  <RadioGroupItem value="organization" />
                  {t("organization.customRoles.wholeOrganization")}
                </label>
                {offersEndpoint && (
                  <label className="flex items-center gap-2 text-sm">
                    <RadioGroupItem value="endpoint" />
                    {t("organization.customRoles.oneEndpoint")}
                  </label>
                )}
              </RadioGroup>
            </fieldset>

            {onEndpoint && offersEndpoint && (
              <div className="flex flex-col gap-1.5">
                <Select
                  value={endpointId}
                  onValueChange={(v) => {
                    setServerError(null)
                    setEndpointId(v ?? "")
                  }}
                >
                  <SelectTrigger
                    className="w-full"
                    aria-label={t("organization.customRoles.oneEndpoint")}
                  >
                    <SelectValue
                      placeholder={t(
                        "organization.customRoles.endpointPlaceholder"
                      )}
                    >
                      {endpoint?.url}
                    </SelectValue>
                  </SelectTrigger>
                  <SelectContent>
                    {endpoints.map((e) => (
                      <SelectItem key={e.id} value={e.id}>
                        <span className="font-mono text-xs">{e.url}</span>
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                <p className="text-xs text-muted-foreground">
                  {t("organization.customRoles.endpointScopeHint")}
                </p>
              </div>
            )}

            {role.capabilities.includes("webhooks.manage") && (
              <p className="text-xs text-amber-600 dark:text-amber-400">
                {t(
                  onEndpoint
                    ? "organization.customRoles.manageWarning"
                    : "organization.customRoles.manageWarningOrganization"
                )}
              </p>
            )}

            {serverError && (
              <p role="alert" className="text-xs text-destructive">
                {serverError}
              </p>
            )}
          </div>
        )}

        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={isPending}
            onClick={() => onOpenChange(false)}
          >
            {t("common.cancel")}
          </Button>
          <Button type="button" disabled={isPending || !ready} onClick={submit}>
            {isPending && (
              <IconLoader2 data-icon="inline-start" className="animate-spin" />
            )}
            {t("organization.customRoles.grant")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
