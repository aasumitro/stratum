package organization

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/db"
	"github.com/aasumitro/stratum/internal/platform/geoip"
	"github.com/aasumitro/stratum/internal/platform/httpserver"
	"github.com/aasumitro/stratum/internal/platform/httpserver/middleware"
	"github.com/aasumitro/stratum/internal/platform/storage"
)

// Module owns organizations, memberships, and outbound webhooks.
// Implements contracts.OrganizationReader so the organization middleware can
// resolve organization data without importing this package directly.
type Module struct {
	svc             *service
	pool            *pgxpool.Pool
	cacheInval      contracts.OrganizationCacheInvalidator
	countryResolver *geoip.Resolver
	Worker          *WebhookWorker
}

func New(pool *pgxpool.Pool, secretEncryptionKey, secretEncryptionKeyPrevious string, secretEncryptionKeyVersion int) *Module {
	repo := &repository{}
	svc := &service{repo: repo, pool: pool, secretEncryptionKey: secretEncryptionKey, secretEncryptionKeyPrevious: secretEncryptionKeyPrevious, secretEncryptionKeyVersion: secretEncryptionKeyVersion}
	return &Module{
		svc:    svc,
		pool:   pool,
		Worker: &WebhookWorker{repo: repo, pool: pool, secretEncryptionKey: secretEncryptionKey, secretEncryptionKeyPrevious: secretEncryptionKeyPrevious, secretEncryptionKeyVersion: secretEncryptionKeyVersion, log: slog.Default()},
	}
}

// SuspendOrganization implements contracts.OrganizationSuspender.
func (m *Module) SuspendOrganization(ctx context.Context, organizationID, reason string) error {
	return m.svc.suspendOrganization(ctx, organizationID, reason)
}

// UnsuspendOrganization implements contracts.OrganizationSuspender.
func (m *Module) UnsuspendOrganization(ctx context.Context, organizationID string, reasons []string) error {
	return m.svc.unsuspendOrganization(ctx, organizationID, reasons)
}

// SetCacheInvalidator wires the cache invalidator after construction.
// Called from main.go after the cached reader is created. Also wired onto
// svc, not just the handler, so service-layer bulk operations that never
// go through this module's own HTTP handler (resolveDowngradeOverage,
// called cross-module from billing) can still invalidate a removed
// member's cached RBAC role immediately instead of leaving them with
// stale cached access for up to the cache's TTL.
func (m *Module) SetCacheInvalidator(inv contracts.OrganizationCacheInvalidator) {
	m.cacheInval = inv
	m.svc.cacheInval = inv
}

// SetBillingReader wires the billing reader after construction to enforce plan limits.
// Called from main.go after the billing module is created.
func (m *Module) SetBillingReader(br contracts.BillingReader) {
	m.svc.billingReader = br
}

// SetBillingWriter wires the billing writer after construction to record usage.
// Called from main.go after the billing module is created.
func (m *Module) SetBillingWriter(bw contracts.BillingWriter) {
	m.svc.billingWriter = bw
}

// SetStorageClient wires the storage client after construction.
// Called from main.go after the storage client is created. Also wired onto
// Worker, not just svc — HandleOrganizationDeleted needs it to purge a
// deleted organization's logo, and runs in the worker process, which
// constructs its own storage client (see RunWorker) independently of the
// API's.
func (m *Module) SetStorageClient(s *storage.Client) {
	m.svc.store = s
	m.Worker.store = s
}

// SetCatalogReader wires the catalog reader after construction to validate
// an optional plan on organization creation. Called from main.go after the
// billing module is created (billing owns the catalog schema).
func (m *Module) SetCatalogReader(r contracts.CatalogReader) {
	m.svc.catalogReader = r
}

// SetCountryResolver wires the GeoIP resolver after construction — the
// trusted source for a new organization's billing country/currency (see
// createOrganization), replacing the client-supplied country_code field
// this used to accept. Nil-safe like every other optional dependency here:
// unwired, createOrganization falls back to the same "US" default it always
// has, just without a GeoIP-informed reason for it.
func (m *Module) SetCountryResolver(r *geoip.Resolver) {
	m.countryResolver = r
}

// SetUserReader wires the user reader after construction to resolve an
// inviter's email for GET /me/invitations. Called from main.go after the
// account module is created.
func (m *Module) SetUserReader(r contracts.UserReader) {
	m.svc.userReader = r
}

// MustBeWired panics if billingReader or billingWriter was never wired.
// Unlike catalogReader, userReader, or store (deliberately nil-safe,
// genuinely optional features that degrade gracefully when unwired), these
// two gate checkMemberLimitLocked (seat-limit enforcement) and
// syncMemberUsage (usage tracking) — security/billing controls this
// workspace has already treated as production-critical. Call once at
// startup, after SetBillingReader/SetBillingWriter, so a missing wire is a
// boot-time panic instead of a silently fail-open control.
func (m *Module) MustBeWired() {
	switch {
	case m.svc.billingReader == nil:
		panic("organization.Module: billing reader not wired (call SetBillingReader)")
	case m.svc.billingWriter == nil:
		panic("organization.Module: billing writer not wired (call SetBillingWriter)")
	}
}

// SetUnscopedPool wires the stratum_app_unscoped (BYPASSRLS) pool cmd/api uses
// for the paths with no organization to scope a transaction to — see
// service.unscoped. cmd/worker leaves it unset: its own pool already
// bypasses RLS.
func (m *Module) SetUnscopedPool(pool *pgxpool.Pool) {
	m.svc.unscopedPool = pool
}

// MustHaveUnscopedPool panics when cmd/api starts without SetUnscopedPool.
// Unwired, the authorization lookups fall back to the RLS-constrained main
// pool and every organization-scoped route answers 404 once the
// organization tables' row-level security is on — call once at API startup.
func (m *Module) MustHaveUnscopedPool() {
	if m.svc.unscopedPool == nil {
		panic("organization.Module: unscoped pool not wired (call SetUnscopedPool)")
	}
}

// RemoveAllMemberships implements contracts.OrganizationWriter — deletes
// every membership for a user across all organizations. Called by the
// account module's GDPR delete-account flow.
func (m *Module) RemoveAllMemberships(ctx context.Context, authSub string) error {
	return m.svc.removeAllMemberships(ctx, authSub)
}

// GetOrganizationByID implements contracts.OrganizationReader.
func (m *Module) GetOrganizationByID(ctx context.Context, organizationID string) (*contracts.OrganizationInfo, error) {
	t, err := m.svc.lookupOrganization(ctx, organizationID)
	if err != nil {
		return nil, fmt.Errorf("organization.GetOrganizationByID: %w", err)
	}
	var s struct {
		AllowedIPs []string `json:"allowed_ips"`
		RequireMFA bool     `json:"require_mfa"`
	}
	if len(t.Settings) > 0 {
		_ = json.Unmarshal(t.Settings, &s)
	}

	return &contracts.OrganizationInfo{
		ID:                t.ID,
		Slug:              t.Slug,
		Name:              t.Name,
		Status:            t.Status,
		OwnerID:           t.OwnerID,
		InviteCode:        t.InviteCode,
		InviteCodeEnabled: t.InviteCodeEnabled,
		Timezone:          t.Timezone,
		Locale:            t.Locale,
		CountryCode:       t.CountryCode,
		AllowedIPs:        s.AllowedIPs,
		RequireMFA:        s.RequireMFA,
	}, nil
}

// GetMemberAccess implements contracts.OrganizationReader.
func (m *Module) GetMemberAccess(ctx context.Context, organizationID, authSub string) (contracts.Access, error) {
	return m.svc.getMemberAccess(ctx, organizationID, authSub)
}

// ListMemberAuthSubs implements contracts.OrganizationReader.
func (m *Module) ListMemberAuthSubs(ctx context.Context, organizationID string) (subs []string, err error) {
	err = db.WithOrgTx(ctx, m.pool, organizationID, func(ctx context.Context, q db.Querier) error {
		subs, err = m.svc.repo.listMemberAuthSubs(ctx, q, organizationID)
		return err
	})
	return subs, err
}

// GetFirstOrganizationIDForMember implements contracts.OrganizationReader.
func (m *Module) GetFirstOrganizationIDForMember(ctx context.Context, authSub string) (string, error) {
	var id string
	err := db.WithAuthTx(ctx, m.pool, authSub, func(ctx context.Context, q db.Querier) error {
		var err error
		id, err = m.svc.repo.findFirstOrganizationIDByMember(ctx, q, authSub)
		return err
	})
	if err != nil {
		// belonging to no organization is a valid, common state — not an error for callers
		return "", nil
	}
	return id, nil
}

// ListMembershipsForExport implements contracts.OrganizationReader. Called
// by the account module's GDPR data-export flow.
func (m *Module) ListMembershipsForExport(ctx context.Context, authSub string) ([]contracts.OrgMembershipInfo, error) {
	views, err := m.svc.listMembershipsForExport(ctx, authSub)
	if err != nil {
		return nil, fmt.Errorf("organization.ListMembershipsForExport: %w", err)
	}
	out := make([]contracts.OrgMembershipInfo, len(views))
	for i, v := range views {
		out[i] = contracts.OrgMembershipInfo{
			ID: v.ID, Slug: v.Slug, Name: v.Name, Role: v.Role, JoinedAt: v.JoinedAt, CustomRoles: v.CustomRoles,
		}
	}
	return out, nil
}

// ListOwnedOrganizationIDs implements contracts.OrganizationReader. Called
// by billing's provisionSubscription trial-eligibility check.
func (m *Module) ListOwnedOrganizationIDs(ctx context.Context, authSub string) ([]string, error) {
	return m.svc.listOwnedOrganizationIDs(ctx, authSub)
}

// CountActiveOwnedOrganizations implements contracts.OrganizationReader.
// Called by the account module's GDPR delete-account gate.
func (m *Module) CountActiveOwnedOrganizations(ctx context.Context, authSub string) (int, error) {
	return m.svc.countActiveOwnedOrganizations(ctx, authSub)
}

// ResolveDowngradeOverage implements contracts.OrganizationCommander.
func (m *Module) ResolveDowngradeOverage(
	ctx context.Context, organizationID string,
	preferredMemberAuthSubs []string, memberLimit int,
	dryRun bool,
) (contracts.OverageResolution, error) {
	return m.svc.resolveDowngradeOverage(ctx, organizationID, preferredMemberAuthSubs, memberLimit, dryRun)
}

// CleanupExpiredInvitations deletes invitations past their expiry, across
// every organization. Called only by the worker's ticker, whose pool bypasses
// RLS — under the API's RLS-constrained pool it would match nothing.
func (m *Module) CleanupExpiredInvitations(ctx context.Context) {
	_ = m.svc.repo.deleteExpiredInvitations(ctx, m.pool)
}

// SweepRetention removes webhook deliveries past deliveryDays and purges
// organizations soft-deleted more than deletedOrgDays ago, and returns how many
// rows it removed directly (cascades not counted). Both always run, so one failure
// does not hold up the other. Called only by the worker's ticker, whose pool
// bypasses RLS: under the API's RLS-constrained pool it would match nothing.
func (m *Module) SweepRetention(ctx context.Context, deliveryDays, deletedOrgDays int) (int64, error) {
	removed, deliveryErr := m.svc.repo.deleteExpiredWebhookDeliveries(ctx, m.pool, deliveryDays)
	purged, purgeErr := m.svc.repo.purgeDeletedOrganizations(ctx, m.pool, deletedOrgDays)
	return removed + purged, errors.Join(deliveryErr, purgeErr)
}

// Register mounts organization and member routes onto r.
//
//	POST   /organizations
//	GET    /organizations
//	GET    /organizations/:organizationID
//	PATCH  /organizations/:organizationID
//	DELETE /organizations/:organizationID
//
//	GET    /organizations/:organizationID/members
//	POST   /organizations/:organizationID/members
//	DELETE /organizations/:organizationID/members/:authSub
//	PATCH  /organizations/:organizationID/members/:authSub/role
//	POST   /organizations/:organizationID/members/:authSub/suspend
//	POST   /organizations/:organizationID/members/:authSub/reinstate
//
//	GET    /organizations/join/preview — read-only organization + owner details before the caller commits to joining
//	POST   /organizations/join
//
//	GET    /me/invitations         — the caller's own pending invitations, across every organization
//	GET    /invitations/preview     — read-only invitation details before the caller commits to accepting
//	POST   /invitations/accept
//	POST   /invitations/decline     — deletes the invitation, notifies the original inviter in-app
//	POST   /invitations/request-new — notifies the original inviter, not the requester
//
// deps.MFA guards organization deletion, ownership transfer, suspension and
// every custom role write — an aal2-only gate for users who have MFA enabled,
// see contracts.UserReader.IsMFAEnabled.
func (m *Module) Register(r *gin.RouterGroup, deps httpserver.RouteDeps) {
	h := &handler{svc: m.svc, pool: m.pool, cacheInval: m.cacheInval, countryResolver: m.countryResolver}
	need := func(c contracts.Capability) gin.HandlerFunc { return middleware.RequireCapability(c, "") }
	needOnWebhook := func(c contracts.Capability) gin.HandlerFunc { return middleware.RequireCapability(c, "webhookID") }

	ws := r.Group("/organizations")
	ws.Use(deps.Auth)
	{
		// Unscoped routes — no org membership required, rate-limited per route
		// rather than at the group level (the scoped subgroup below needs Org
		// before RateLimit, and the shared parent Use() can't serve both).
		ws.POST("", deps.RateLimit, h.createOrganization)
		ws.GET("", deps.RateLimit, h.listOrganizations)
		ws.GET("/join/preview", deps.RateLimit, h.previewInviteCode)
		ws.POST("/join", deps.RateLimit, h.joinByCode)

		// Scoped routes (org membership required, rate-limited after Org
		// so a non-member gets 403 before the rate limiter ever runs).
		scoped := ws.Group("/:organizationID")
		scoped.Use(deps.Org, deps.RateLimit)
		if deps.ActivationGate != nil {
			scoped.Use(deps.ActivationGate)
		}
		{
			scoped.GET("", h.getOrganization)
			scoped.PATCH("", need(contracts.CapSettingsGeneralEdit), h.updateOrganization)
			scoped.DELETE("", need(contracts.CapSettingsDangerDelete), deps.MFA, h.deleteOrganization)
			scoped.DELETE("/leave", h.leaveOrganization)
			scoped.POST("/transfer", need(contracts.CapSettingsDangerTransfer), deps.MFA, h.transferOwnership)
			scoped.PATCH("/settings", need(contracts.CapSettingsGeneralEdit), need(contracts.CapSettingsSecurityEdit), h.updateSettings)
			scoped.POST("/suspend", need(contracts.CapSettingsDangerSuspend), deps.MFA, h.suspendOrganization)
			scoped.POST("/unsuspend", need(contracts.CapSettingsDangerSuspend), deps.MFA, h.unsuspendOrganization)

			scoped.POST("/invite-code", need(contracts.CapInvitationsManageCode), h.regenerateInviteCode)
			scoped.PATCH("/invite-code", need(contracts.CapInvitationsManageCode), h.toggleInviteCode)

			manageMembers := need(contracts.CapMembersManage)
			scoped.GET("/members", h.listMembers)
			scoped.POST("/members", manageMembers, h.addMember)
			scoped.POST("/members/import", manageMembers, h.importMembers)
			scoped.DELETE("/members/:authSub", manageMembers, h.removeMember)
			scoped.PATCH("/members/:authSub/role", manageMembers, h.updateMemberRole)
			scoped.POST("/members/:authSub/suspend", manageMembers, h.suspendMember)
			scoped.POST("/members/:authSub/reinstate", manageMembers, h.reinstateMember)

			scoped.GET("/audit-log", need(contracts.CapAuditLogView), h.auditLog)
			scoped.GET("/audit-log/export", need(contracts.CapAuditLogView), h.exportAuditLog)

			scoped.GET("/invitations", need(contracts.CapInvitationsView), h.listInvitations)
			scoped.POST("/invitations", need(contracts.CapInvitationsManage), h.createInvitation)
			scoped.DELETE("/invitations/:invitationID", need(contracts.CapInvitationsManage), h.revokeInvitation)

			manageRoles := need(contracts.CapRolesManage)
			scoped.GET("/roles", manageRoles, h.listRoles)
			scoped.POST("/roles", manageRoles, deps.MFA, h.createRole)
			scoped.PATCH("/roles/:roleID", manageRoles, deps.MFA, h.updateRole)
			scoped.DELETE("/roles/:roleID", manageRoles, deps.MFA, h.deleteRole)
			scoped.POST("/roles/:roleID/grants", manageRoles, deps.MFA, h.grantRole)
			scoped.DELETE("/roles/:roleID/grants/:grantID", manageRoles, deps.MFA, h.revokeGrant)

			// Each webhook route checks its own capability: a custom role may hold it on one
			// endpoint only. The list checks in its handler, which shows such a member only the
			// endpoints they hold it on.
			webhooks := scoped.Group("/webhooks")
			{
				manageWebhook := needOnWebhook(contracts.CapWebhooksManage)
				webhooks.POST("", need(contracts.CapWebhooksManage), h.createWebhook)
				webhooks.GET("", h.listWebhooks)
				webhooks.PATCH("/:webhookID", manageWebhook, h.updateWebhook)
				webhooks.DELETE("/:webhookID", manageWebhook, h.deleteWebhook)
				webhooks.POST("/:webhookID/rotate-secret", manageWebhook, h.rotateWebhookSecret)
				webhooks.POST("/:webhookID/test-event", manageWebhook, h.sendWebhookTestEvent)
				webhooks.GET("/:webhookID/deliveries", needOnWebhook(contracts.CapWebhooksView), h.listWebhookDeliveries)
				webhooks.POST("/:webhookID/deliveries/:deliveryID/retry", manageWebhook, h.retryWebhookDelivery)
				webhooks.POST("/:webhookID/deliveries/retry-failed", manageWebhook, h.retryAllFailedWebhookDeliveries)
			}

			scoped.POST("/logo", need(contracts.CapSettingsGeneralUploadLogo), h.uploadLogo)
		}
	}

	invites := r.Group("/invitations")
	invites.Use(deps.Auth, deps.RateLimit)
	{
		invites.GET("/preview", h.previewInvitation)
		invites.POST("/accept", h.acceptInvitation)
		invites.POST("/decline", h.declineInvitation)
		invites.POST("/request-new", h.requestNewInvitation)
	}

	r.GET("/me/invitations", deps.Auth, deps.RateLimit, h.listMyInvitations)
}
