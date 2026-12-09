package organization

import (
	"errors"
	"slices"
	"testing"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/apperr"
)

func TestNewAccess(t *testing.T) {
	auditor := []contracts.Capability{contracts.CapAuditLogView}
	integrations := []contracts.Capability{contracts.CapAuditLogView, contracts.CapWebhooksManage, contracts.CapWebhooksView}

	t.Run("built-in roles without grants", func(t *testing.T) {
		for _, role := range []string{contracts.RoleOwner, contracts.RoleAdmin, contracts.RoleMember} {
			got := newAccess(role, nil)
			if !slices.Equal(got.Capabilities, contracts.BuiltInCapabilities(role)) || got.Resources == nil || len(got.Resources) != 0 {
				t.Errorf("%s: %+v", role, got)
			}
		}
	})

	t.Run("organization-wide grant adds to the built-in set", func(t *testing.T) {
		got := newAccess(contracts.RoleMember, []roleGrant{{capabilities: auditor}})
		if !got.Can(contracts.CapAuditLogView, "") || !got.Can(contracts.CapMembersView, "") {
			t.Errorf("member + auditor: %+v", got)
		}
		if !slices.IsSorted(got.Capabilities) {
			t.Errorf("capabilities not sorted: %v", got.Capabilities)
		}
	})

	t.Run("endpoint grant gives only webhook capabilities on that endpoint", func(t *testing.T) {
		got := newAccess(contracts.RoleMember, []roleGrant{
			{webhookEndpointID: "wh-1", capabilities: integrations},
			{webhookEndpointID: "wh-1", capabilities: []contracts.Capability{contracts.CapWebhooksView}},
		})
		if got.Can(contracts.CapAuditLogView, "") || got.Can(contracts.CapWebhooksView, "") {
			t.Errorf("an endpoint grant leaked to the organization: %+v", got)
		}
		want := []contracts.Capability{contracts.CapWebhooksManage, contracts.CapWebhooksView}
		if !slices.Equal(got.Resources["wh-1"], want) {
			t.Errorf("wh-1 = %v, want %v", got.Resources["wh-1"], want)
		}
		if got.Can(contracts.CapWebhooksManage, "wh-2") {
			t.Error("wh-1's grant reached wh-2")
		}
	})

	t.Run("an organization-wide grant gives only grantable capabilities", func(t *testing.T) {
		got := newAccess(contracts.RoleMember, []roleGrant{
			{capabilities: []contracts.Capability{contracts.CapAuditLogView, contracts.CapRolesManage, contracts.CapSettingsDangerDelete}},
		})
		if !got.Can(contracts.CapAuditLogView, "") || got.Can(contracts.CapRolesManage, "") || got.Can(contracts.CapSettingsDangerDelete, "") {
			t.Errorf("member + a row holding owner-only powers: %+v", got)
		}
	})

	t.Run("owner ignores grants", func(t *testing.T) {
		got := newAccess(contracts.RoleOwner, []roleGrant{{webhookEndpointID: "wh-1", capabilities: integrations}})
		if len(got.Resources) != 0 || !slices.Equal(got.Capabilities, contracts.BuiltInCapabilities(contracts.RoleOwner)) {
			t.Errorf("owner: %+v", got)
		}
	})
}

func TestNormalizeCapabilities(t *testing.T) {
	got, err := normalizeCapabilities([]string{"webhooks.view", "auditLog.view", "webhooks.manage", "webhooks.view"})
	want := []contracts.Capability{contracts.CapAuditLogView, contracts.CapWebhooksManage, contracts.CapWebhooksView}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	for _, in := range [][]string{
		nil,
		{},
		{"billing.manage"},
		{"roles.manage"},
		{"members.manage"},
		{"nope"},
		{"webhooks.manage"},
	} {
		_, err := normalizeCapabilities(in)
		var appErr *apperr.Error
		if !errors.As(err, &appErr) || appErr.Code != "INVALID_CAPABILITIES" {
			t.Errorf("%v: err = %v, want INVALID_CAPABILITIES", in, err)
		}
	}
}
