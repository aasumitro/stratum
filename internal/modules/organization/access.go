package organization

import (
	"fmt"
	"slices"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/apperr"
)

// grantableCapabilities are the capabilities a custom role may hold, sorted. The roles table's
// CHECK holds the same set, so nothing else can reach a custom role whatever writes the row.
var grantableCapabilities = []contracts.Capability{
	contracts.CapAuditLogView, contracts.CapBillingView, contracts.CapWebhooksManage, contracts.CapWebhooksView,
}

// webhookCapabilities are the grantable capabilities that apply to one webhook endpoint, sorted.
var webhookCapabilities = []contracts.Capability{contracts.CapWebhooksManage, contracts.CapWebhooksView}

// roleGrant is one custom role granted to a member: on the whole organization when
// webhookEndpointID is empty, else on that endpoint alone.
type roleGrant struct {
	webhookEndpointID string
	capabilities      []contracts.Capability
}

// newAccess folds a member's built-in role and custom-role grants into their access. Grants only
// add to the built-in set, and only with grantable capabilities, whatever a row holds. The owner
// already holds every capability, so grants add nothing to it. On an endpoint a grant gives only
// its webhook capabilities.
func newAccess(role string, grants []roleGrant) contracts.Access {
	capabilities := contracts.BuiltInCapabilities(role)
	resources := map[string][]contracts.Capability{}
	if role != contracts.RoleOwner {
		for _, g := range grants {
			if g.webhookEndpointID == "" {
				for _, c := range g.capabilities {
					if slices.Contains(grantableCapabilities, c) {
						capabilities = append(capabilities, c)
					}
				}
				continue
			}
			for _, c := range g.capabilities {
				if slices.Contains(webhookCapabilities, c) {
					resources[g.webhookEndpointID] = append(resources[g.webhookEndpointID], c)
				}
			}
		}
	}
	for id, held := range resources {
		resources[id] = sortedUnique(held)
	}
	return contracts.Access{Role: role, Capabilities: sortedUnique(capabilities), Resources: resources}
}

// normalizeCapabilities validates a custom role's capability list and returns it sorted, without
// duplicates.
func normalizeCapabilities(in []string) ([]contracts.Capability, error) {
	out := make([]contracts.Capability, 0, len(in))
	for _, s := range in {
		c := contracts.Capability(s)
		if !slices.Contains(grantableCapabilities, c) {
			return nil, apperr.Validation("INVALID_CAPABILITIES", fmt.Sprintf("%q cannot be given to a custom role", s))
		}
		out = append(out, c)
	}
	out = sortedUnique(out)
	if len(out) == 0 {
		return nil, apperr.Validation("INVALID_CAPABILITIES", "a role needs at least one capability")
	}
	if slices.Contains(out, contracts.CapWebhooksManage) && !slices.Contains(out, contracts.CapWebhooksView) {
		return nil, apperr.Validation("INVALID_CAPABILITIES", "webhooks.manage needs webhooks.view")
	}
	return out, nil
}

func toCapabilities(in []string) []contracts.Capability {
	out := make([]contracts.Capability, len(in))
	for i, s := range in {
		out[i] = contracts.Capability(s)
	}
	return out
}

func sortedUnique(cs []contracts.Capability) []contracts.Capability {
	slices.Sort(cs)
	return slices.Compact(cs)
}
