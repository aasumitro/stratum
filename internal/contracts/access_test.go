package contracts

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// The web app gates its UI with the same catalogue, read from this file. Both must agree on every
// capability and its minimum role, or the UI would show controls the API refuses, or hide ones it
// allows.
func TestCapabilityCatalogueMatchesWebMatrix(t *testing.T) {
	raw, err := os.ReadFile("../../ui/app/src/lib/permissions-matrix.json")
	if err != nil {
		t.Fatal(err)
	}
	var matrix map[string]map[string]string
	if err := json.Unmarshal(raw, &matrix); err != nil {
		t.Fatal(err)
	}
	web := map[Capability]string{}
	for feature, actions := range matrix {
		for action, minRole := range actions {
			web[Capability(feature+"."+action)] = minRole
		}
	}
	for c, minRole := range capabilityMinRole {
		if web[c] != minRole {
			t.Errorf("%s: web matrix says %q, API says %q", c, web[c], minRole)
		}
	}
	for c := range web {
		if _, ok := capabilityMinRole[c]; !ok {
			t.Errorf("%s: in the web matrix only", c)
		}
	}
}

func TestBuiltInCapabilities(t *testing.T) {
	member := []Capability{CapMembersView, CapSettingsGeneralView}
	admin := []Capability{
		CapAuditLogView, CapBillingView, CapInvitationsManage, CapInvitationsView, CapMembersManage,
		CapMembersView, CapSettingsGeneralUploadLogo, CapSettingsGeneralView, CapSettingsSecurityView,
	}
	slices.Sort(member)
	slices.Sort(admin)
	if got := BuiltInCapabilities(RoleMember); !slices.Equal(got, member) {
		t.Errorf("member = %v, want %v", got, member)
	}
	if got := BuiltInCapabilities(RoleAdmin); !slices.Equal(got, admin) {
		t.Errorf("admin = %v, want %v", got, admin)
	}
	if got := BuiltInCapabilities(RoleOwner); len(got) != len(capabilityMinRole) || !slices.IsSorted(got) {
		t.Errorf("owner holds %d of %d capabilities, sorted = %v", len(got), len(capabilityMinRole), slices.IsSorted(got))
	}
	if got := BuiltInCapabilities("auditor"); got == nil || len(got) != 0 {
		t.Errorf("unknown role = %#v, want an empty list", got)
	}
}

func TestAccessCan(t *testing.T) {
	a := Access{
		Role:         RoleMember,
		Capabilities: []Capability{CapAuditLogView},
		Resources:    map[string][]Capability{"wh-1": {CapWebhooksManage, CapWebhooksView}},
	}
	cases := []struct {
		c        Capability
		resource string
		want     bool
	}{
		{CapAuditLogView, "", true},
		{CapAuditLogView, "wh-1", true},
		{CapWebhooksManage, "wh-1", true},
		{CapWebhooksManage, "wh-2", false},
		{CapWebhooksManage, "", false},
		{CapBillingManage, "", false},
	}
	for _, tc := range cases {
		if got := a.Can(tc.c, tc.resource); got != tc.want {
			t.Errorf("Can(%s, %q) = %v, want %v", tc.c, tc.resource, got, tc.want)
		}
	}
	if (Access{}).Can(CapMembersView, "wh-1") {
		t.Error("the zero Access holds nothing")
	}
}
