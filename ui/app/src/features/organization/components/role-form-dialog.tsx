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
import { Checkbox } from "@/components/ui/checkbox"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { parseApiError } from "@/lib/api/error"
import type { Capability } from "@/lib/permissions-matrix"
import {
  useCreateRole,
  useUpdateRole,
} from "@/features/organization/hooks/use-roles"
import { capabilityLabel } from "@/features/organization/utils/role-labels"
import type { CustomRole } from "@/types/organization"

interface Props {
  organizationId: string
  open: boolean
  onOpenChange: (open: boolean) => void
  // The role to edit; absent to create one.
  role?: CustomRole
  grantable: Capability[]
}

// Mount it with a key per role, so it starts from that role's values.
export function RoleFormDialog({
  organizationId,
  open,
  onOpenChange,
  role,
  grantable,
}: Props) {
  const { t } = useTranslation()
  const [name, setName] = useState(role?.name ?? "")
  const [capabilities, setCapabilities] = useState<Capability[]>(
    role?.capabilities ?? []
  )
  const [serverError, setServerError] = useState<string | null>(null)
  const create = useCreateRole(organizationId)
  const update = useUpdateRole(organizationId, role?.id ?? "")
  const saving = create.isPending || update.isPending

  // webhooks.manage needs webhooks.view, so checking manage checks view and
  // keeps it checked until manage is cleared.
  const managesWebhooks = capabilities.includes("webhooks.manage")
  const trimmed = name.trim()
  // Counted in code points, as the API counts characters.
  const nameValid = trimmed.length > 0 && [...trimmed].length <= 50

  function toggle(capability: Capability, on: boolean) {
    setServerError(null)
    setCapabilities((prev) => {
      const next = prev.filter((c) => c !== capability)
      if (!on) return next
      next.push(capability)
      if (capability === "webhooks.manage" && !next.includes("webhooks.view"))
        next.push("webhooks.view")
      return next
    })
  }

  function submit() {
    setServerError(null)
    const body = { name: trimmed, capabilities }
    const options = {
      onSuccess: () => onOpenChange(false),
      onError: (err: unknown) =>
        setServerError(
          parseApiError(err, t("organization.customRoles.saveFailed"))
        ),
    }
    if (role) update.mutate(body, options)
    else create.mutate(body, options)
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>
            {t(
              role
                ? "organization.customRoles.editTitle"
                : "organization.customRoles.createTitle"
            )}
          </DialogTitle>
          <DialogDescription>
            {t("organization.customRoles.formDescription")}
          </DialogDescription>
        </DialogHeader>

        <div className="flex flex-col gap-4">
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="role-name">
              {t("organization.customRoles.name")}
            </Label>
            <Input
              id="role-name"
              value={name}
              placeholder={t("organization.customRoles.namePlaceholder")}
              aria-invalid={name !== "" && !nameValid}
              onChange={(e) => {
                setServerError(null)
                setName(e.target.value)
              }}
            />
            {name !== "" && !nameValid && (
              <p className="text-xs text-destructive">
                {t("organization.customRoles.nameRequired")}
              </p>
            )}
          </div>

          <fieldset className="flex flex-col gap-2">
            <legend className="mb-1.5 text-sm font-medium">
              {t("organization.customRoles.capabilities")}
            </legend>
            {grantable.map((capability) => {
              const locked = capability === "webhooks.view" && managesWebhooks
              return (
                <label key={capability} className="flex items-start gap-2">
                  <Checkbox
                    checked={capabilities.includes(capability)}
                    disabled={locked}
                    onCheckedChange={(v) => toggle(capability, v === true)}
                    className="mt-0.5"
                  />
                  <span className="flex flex-col text-sm">
                    {capabilityLabel(t, capability)}
                    {locked && (
                      <span className="text-xs text-muted-foreground">
                        {t("organization.customRoles.manageNeedsView")}
                      </span>
                    )}
                  </span>
                </label>
              )
            })}
          </fieldset>

          {serverError && (
            <p role="alert" className="text-xs text-destructive">
              {serverError}
            </p>
          )}
        </div>

        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            disabled={saving}
            onClick={() => onOpenChange(false)}
          >
            {t("common.cancel")}
          </Button>
          <Button
            type="button"
            disabled={saving || !nameValid || capabilities.length === 0}
            onClick={submit}
          >
            {saving && (
              <IconLoader2 data-icon="inline-start" className="animate-spin" />
            )}
            {t("organization.customRoles.save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
