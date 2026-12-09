package query_test

import (
	"context"
	"slices"
	"testing"

	"github.com/aasumitro/stratum/studio/internal/query"
)

func TestGetSupportUserOrganizations_ListsCustomRoles(t *testing.T) {
	pool := gracePool(t)
	ctx := t.Context()
	const owner, member = "studio-roles-owner", "studio-roles-member"

	var org string
	if err := pool.QueryRow(ctx, `
		INSERT INTO organization.organizations (slug, name, owner_id)
		VALUES ('studio-roles-test', 'Studio roles', $1) RETURNING id`, owner).Scan(&org); err != nil {
		t.Fatalf("seed organization: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM organization.organizations WHERE id = $1`, org)
	})
	seed := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	seed(`INSERT INTO organization.memberships (organization_id, auth_sub, role) VALUES ($1, $2, 'owner'), ($1, $3, 'member')`,
		org, owner, member)
	seed(`INSERT INTO organization.roles (organization_id, name, capabilities) VALUES
		($1, 'Integrations', '{webhooks.view}'), ($1, 'Auditors', '{auditLog.view}')`, org)
	seed(`INSERT INTO organization.role_grants (organization_id, role_id, auth_sub)
		SELECT organization_id, id, $2 FROM organization.roles WHERE organization_id = $1`, org, member)

	for sub, want := range map[string][]string{member: {"Auditors", "Integrations"}, owner: {}} {
		orgs, err := query.GetSupportUserOrganizations(ctx, pool, sub)
		if err != nil {
			t.Fatalf("%s: %v", sub, err)
		}
		i := slices.IndexFunc(orgs, func(o query.SupportOrganization) bool { return o.ID == org })
		if i < 0 {
			t.Fatalf("%s: organization missing from %+v", sub, orgs)
		}
		if got := orgs[i].CustomRoles; got == nil || !slices.Equal(got, want) {
			t.Errorf("%s: custom roles = %#v, want %#v", sub, got, want)
		}
	}
}
