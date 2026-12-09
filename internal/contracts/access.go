package contracts

import "slices"

// Capability is one feature/action pair of the permission catalogue, such as "billing.manage".
// ui/app/src/lib/permissions-matrix.json holds the same catalogue for the web app; a test keeps
// the two equal.
type Capability string

const (
	CapMembersView               Capability = "members.view"
	CapMembersManage             Capability = "members.manage"
	CapInvitationsView           Capability = "invitations.view"
	CapInvitationsManage         Capability = "invitations.manage"
	CapInvitationsManageCode     Capability = "invitations.manageCode"
	CapWebhooksView              Capability = "webhooks.view"
	CapWebhooksManage            Capability = "webhooks.manage"
	CapAuditLogView              Capability = "auditLog.view"
	CapBillingView               Capability = "billing.view"
	CapBillingManage             Capability = "billing.manage"
	CapSettingsGeneralView       Capability = "settingsGeneral.view"
	CapSettingsGeneralEdit       Capability = "settingsGeneral.edit"
	CapSettingsGeneralUploadLogo Capability = "settingsGeneral.uploadLogo"
	CapSettingsSecurityView      Capability = "settingsSecurity.view"
	CapSettingsSecurityEdit      Capability = "settingsSecurity.edit"
	CapSettingsDangerView        Capability = "settingsDanger.view"
	CapSettingsDangerTransfer    Capability = "settingsDanger.transfer"
	CapSettingsDangerSuspend     Capability = "settingsDanger.suspend"
	CapSettingsDangerDelete      Capability = "settingsDanger.delete"
	CapRolesManage               Capability = "roles.manage"
)

// capabilityMinRole is the lowest built-in role that holds each capability. A built-in role holds
// every capability whose minimum ranks at or below it.
var capabilityMinRole = map[Capability]string{
	CapMembersView:               RoleMember,
	CapMembersManage:             RoleAdmin,
	CapInvitationsView:           RoleAdmin,
	CapInvitationsManage:         RoleAdmin,
	CapInvitationsManageCode:     RoleOwner,
	CapWebhooksView:              RoleOwner,
	CapWebhooksManage:            RoleOwner,
	CapAuditLogView:              RoleAdmin,
	CapBillingView:               RoleAdmin,
	CapBillingManage:             RoleOwner,
	CapSettingsGeneralView:       RoleMember,
	CapSettingsGeneralEdit:       RoleOwner,
	CapSettingsGeneralUploadLogo: RoleAdmin,
	CapSettingsSecurityView:      RoleAdmin,
	CapSettingsSecurityEdit:      RoleOwner,
	CapSettingsDangerView:        RoleOwner,
	CapSettingsDangerTransfer:    RoleOwner,
	CapSettingsDangerSuspend:     RoleOwner,
	CapSettingsDangerDelete:      RoleOwner,
	CapRolesManage:               RoleOwner,
}

var roleRank = map[string]int{RoleMember: 0, RoleAdmin: 1, RoleOwner: 2}

// BuiltInCapabilities is the sorted capability set of a built-in role. Any other string holds none.
func BuiltInCapabilities(role string) []Capability {
	out := []Capability{}
	rank, ok := roleRank[role]
	if !ok {
		return out
	}
	for c, minRole := range capabilityMinRole {
		if roleRank[minRole] <= rank {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

// Access is what an active member may do in one organization: their built-in role, the
// capabilities they hold on the whole organization, and the capabilities they hold only on single
// resources, keyed by resource id. Lists are sorted and Resources is never nil.
type Access struct {
	Role         string                  `json:"role"`
	Capabilities []Capability            `json:"capabilities"`
	Resources    map[string][]Capability `json:"resources"`
}

// Can reports whether the access holds c on the whole organization or, when resourceID is set, on
// that one resource.
func (a Access) Can(c Capability, resourceID string) bool {
	return slices.Contains(a.Capabilities, c) || (resourceID != "" && slices.Contains(a.Resources[resourceID], c))
}
