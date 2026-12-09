package contracts

import (
	"context"
	"errors"
	"time"
)

// Role constants for organization memberships.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// OrganizationInfo is the minimal projection of organization data other
// modules may depend on. Never import internal/modules/organization directly.
type OrganizationInfo struct {
	ID                string
	Slug              string
	Name              string
	Status            string // "active" | "suspended" | "deleted"
	OwnerID           string // auth_sub of the organization creator
	InviteCode        *string
	InviteCodeEnabled bool
	Timezone          string
	Locale            string
	CountryCode       string
	AllowedIPs        []string // CIDR blocks; empty = allow all
	RequireMFA        bool     // every member must use a session with a verified second factor (aal2)
}

// OrganizationReader is implemented by the organization module and consumed by
// any module that needs to resolve organization data without owning its schema.
type OrganizationReader interface {
	// GetOrganizationByID reports a missing organization, including an ID that
	// is not a UUID, as an error wrapping pgx.ErrNoRows; any other error is a
	// failed lookup.
	GetOrganizationByID(ctx context.Context, organizationID string) (*OrganizationInfo, error)
	// GetMemberAccess resolves what an active member may do in the organization:
	// their built-in role plus their custom-role grants. It reports a caller who
	// is not an active member as an error wrapping pgx.ErrNoRows; any other error
	// is a failed lookup.
	GetMemberAccess(ctx context.Context, organizationID, authSub string) (Access, error)
	ListMemberAuthSubs(ctx context.Context, organizationID string) ([]string, error)
	// GetFirstOrganizationIDForMember returns the auth_sub's earliest-joined
	// organization — used to anchor personal (non-org-scoped) notifications,
	// since notification.messages.organization_id is NOT NULL. Empty string
	// if the member belongs to no organization.
	GetFirstOrganizationIDForMember(ctx context.Context, authSub string) (string, error)

	// ListMembershipsForExport returns every organization a user is or was
	// a member of, including soft-deleted organizations — used by the GDPR
	// data-export flow, which intentionally doesn't filter by status
	// (unlike a "my organizations" list).
	ListMembershipsForExport(ctx context.Context, authSub string) ([]OrgMembershipInfo, error)

	// ListOwnedOrganizationIDs returns the IDs of every organization a user
	// owns, regardless of status — used by billing's trial-eligibility
	// check ("has this owner ever had a subscription before"), which counts
	// against all owned organizations, matching the cross-schema JOIN this
	// replaces (no status filter). Not the same query as an owned-organization
	// *count* for account deletion, which does filter out deleted organizations —
	// don't reuse this for that without checking the filtering matches.
	ListOwnedOrganizationIDs(ctx context.Context, authSub string) ([]string, error)

	// CountActiveOwnedOrganizations returns how many non-deleted
	// organizations a user owns — used to block GDPR self-deletion while
	// the caller still owns organizations. Unlike ListOwnedOrganizationIDs,
	// this excludes deleted organizations: a user who only ever owned
	// since-deleted organizations should still be able to delete their account.
	CountActiveOwnedOrganizations(ctx context.Context, authSub string) (int, error)
}

// OrgMembershipInfo is the minimal projection of a user's organization
// membership for the GDPR data-export flow.
type OrgMembershipInfo struct {
	ID       string    `json:"id"`
	Slug     string    `json:"slug"`
	Name     string    `json:"name"`
	Role     string    `json:"role"`
	JoinedAt time.Time `json:"joined_at"`
	// CustomRoles names every custom role granted to the member, on the organization or on one
	// of its resources.
	CustomRoles []string `json:"custom_roles"`
}

// OrganizationSuspender is called by the billing module to suspend/unsuspend
// organizations on subscription expiry or reactivation.
// UnsuspendOrganization lifts a suspension only when its reason is one of
// reasons, so billing lifts its own suspensions and never an owner's pause
// or a Studio operator's; any other state is a no-op, not an error.
type OrganizationSuspender interface {
	SuspendOrganization(ctx context.Context, organizationID, reason string) error
	UnsuspendOrganization(ctx context.Context, organizationID string, reasons []string) error
}

// OrganizationCacheInvalidator is called by the organization module after mutations
// to clear stale cached data. Implemented by CachedOrganizationReader.
type OrganizationCacheInvalidator interface {
	InvalidateOrganization(ctx context.Context, organizationID string)
	InvalidateMemberAccess(ctx context.Context, organizationID, authSub string)
}

// ErrOwnsActiveOrganization is RemoveAllMemberships' refusal while the user
// still owns an organization that is not deleted. Retrying cannot help until
// ownership moves.
var ErrOwnsActiveOrganization = errors.New("organization: the user still owns an organization")

// OrganizationWriter is implemented by the organization module and consumed
// by modules that need to mutate organization-owned data across a schema
// boundary — currently only the GDPR account-deletion flow.
type OrganizationWriter interface {
	// RemoveAllMemberships deletes every membership row for a user across
	// all organizations. It removes nothing and fails with
	// ErrOwnsActiveOrganization while the user still owns an organization that
	// is not deleted, so none is left without its owner.
	RemoveAllMemberships(ctx context.Context, authSub string) error
}

type OrganizationCommander interface {
	// ResolveDowngradeOverage brings organizationID's member count to at most
	// memberLimit, in one organization-owned transaction.
	// preferredMemberAuthSubs are removed first (silently ignoring IDs that
	// don't belong to this org or are the owner); if that isn't enough,
	// additional non-owner members are removed deterministically (see
	// selection order below) until the target is met or nothing removable
	// remains. A limit of -1 means unlimited (no removal). Returns everything
	// actually removed, split by whether it was in the caller's preferred
	// list or auto-selected. dryRun=true computes the same result without
	// deleting anything, for the preview endpoint.
	ResolveDowngradeOverage(
		ctx context.Context, organizationID string,
		preferredMemberAuthSubs []string,
		memberLimit int, dryRun bool,
	) (result OverageResolution, err error)
}

type OverageResolution struct {
	RemovedMemberAuthSubs  []string `json:"removed_member_auth_subs"`
	AutoSelectedMemberSubs []string `json:"auto_selected_member_subs"` // subset of RemovedMemberAuthSubs
}
