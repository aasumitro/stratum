package billing

import (
	"context"
	"uuid"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/db"
	"github.com/aasumitro/stratum/internal/platform/httpserver"
	"github.com/aasumitro/stratum/internal/platform/httpserver/middleware"
)

// NewHandlerEngine wires billing handlers with no service and fixed context.
// Only use for binding/validation tests — service calls will panic.
func NewHandlerEngine() *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: "sub_owner"})
		c.Set("organization.organization", contracts.OrganizationInfo{
			ID: "ws_01", Slug: "acme", Name: "Acme", Status: "active", OwnerID: "sub_owner",
		})
		c.Next()
	})
	h := &handler{svc: nil}
	e.PATCH("/billing/plan", h.changePlan)
	e.POST("/billing/cancel", h.cancelSubscription)
	e.POST("/billing/invoices/:invoiceID/pay", h.createPaymentLink)
	e.POST("/billing/usage", h.recordUsage)
	e.POST("/webhooks/stripe", h.handleStripeWebhook)
	e.POST("/webhooks/xendit", h.handleXenditWebhook)
	return e
}

// NewHandlerEngineWithCaller wires billing handlers with a caller that differs
// from the organization owner — use for ownership-check tests.
func NewHandlerEngineWithCaller(callerSub, ownerSub string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	role := contracts.RoleMember
	if callerSub == ownerSub {
		role = contracts.RoleOwner
	}
	e.Use(func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: callerSub})
		c.Set("organization.organization", contracts.OrganizationInfo{
			ID: "ws_01", Slug: "acme", Name: "Acme", Status: "active", OwnerID: ownerSub,
		})
		middleware.SetAccess(c, contracts.Access{Role: role, Capabilities: contracts.BuiltInCapabilities(role)})
		c.Next()
	})
	h := &handler{svc: nil}
	manageBilling := middleware.RequireCapability(contracts.CapBillingManage, "")
	// GETs are member-visible; only mutations are owner-only — mirrors
	// module.go's Register exactly so RBAC tests exercise the real wiring.
	e.GET("/billing", h.getSubscription)
	e.GET("/billing/history", h.listHistory)
	e.GET("/billing/invoices", h.listInvoices)
	e.GET("/billing/payments", h.listPayments)
	e.GET("/billing/invoices/:invoiceID/pdf", h.invoicePDF)
	e.GET("/billing/payment-links", h.listPaymentLinks)
	e.GET("/billing/usage", h.getUsage)
	e.GET("/billing/features", h.listFeatures)
	e.GET("/billing/addons", h.listAddons)
	e.GET("/billing/preview", h.previewInvoice)
	e.GET("/billing/coupons", h.listEligibleCoupons)

	e.PATCH("/billing/plan", manageBilling, h.changePlan)
	e.POST("/billing/downgrade/undo", manageBilling, h.undoDowngrade)
	e.POST("/billing/cancel", manageBilling, h.cancelSubscription)
	e.POST("/billing/cancel/undo", manageBilling, h.undoCancellation)
	e.POST("/billing/resume", manageBilling, h.resumeSubscription)
	e.POST("/billing/extend", manageBilling, h.extendSubscription)
	e.POST("/billing/activate", manageBilling, h.activateTrialNow)
	e.POST("/billing/invoices/:invoiceID/pay", manageBilling, h.createPaymentLink)
	e.POST("/billing/usage", manageBilling, h.recordUsage)
	e.POST("/billing/coupons/redeem", manageBilling, h.redeemCoupon)
	e.POST("/billing/addons", manageBilling, h.attachAddon)
	e.DELETE("/billing/addons/:addonID", manageBilling, h.detachAddon)
	e.POST("/billing/addons/:addonID/undo", manageBilling, h.undoAddonQuantityChange)
	return e
}

// NewWebhookEngine creates a handler engine with explicit webhook secrets
// for testing signature verification paths.
func NewWebhookEngine(stripeSecret, xenditToken string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	h := &handler{svc: nil, stripeSecret: stripeSecret, xenditToken: xenditToken}
	e.POST("/webhooks/stripe", h.handleStripeWebhook)
	e.POST("/webhooks/xendit", h.handleXenditWebhook)
	return e
}

// referenceStub is the tax-rate concern billing consumes from outside its
// own schema (catalog data is billing's own schema — read via s.repo, never
// through an injected reader). Kept as its own named type since existing
// fakes (e.g. stubRefReader in integration_test.go) implement it alongside
// unrelated interfaces.
type referenceStub interface {
	contracts.CountryTaxReader
}

// CreatePaymentLinkForTest opens a checkout for invoiceID the way the worker does.
func (m *Module) CreatePaymentLinkForTest(ctx context.Context, invoiceID string) error {
	_, err := m.svc.createPaymentLink(ctx, "", "", invoiceID)
	return err
}

// InsertPaymentLinkForTest records a checkout for invoiceID the way
// createPaymentLink does once its provider has answered, in its own transaction.
func (m *Module) InsertPaymentLinkForTest(ctx context.Context, invoiceID, externalID string) error {
	return db.WithTx(ctx, m.svc.pool, func(tx db.Querier) error {
		url := "https://checkout.example/" + externalID
		_, err := m.svc.repo.insertPaymentLink(ctx, tx, uuid.NewV7().String(), invoiceID, providerStripe, "USD", 900,
			&externalID, &url, nil)
		return err
	})
}

// NewModuleForTest creates a Module backed by a real pool. A nil ref leaves
// the tax rate unwired — tax defaults to 0 (see service.go's
// optional-dependency comments).
func NewModuleForTest(pool *pgxpool.Pool, ref referenceStub) *Module {
	return New(pool, ProviderConfig{}, ref, nil, nil)
}

// NewModuleForTestWithSuspender is NewModuleForTest with suspender wired, so a
// worker test can assert the unsuspend calls a handler makes.
func NewModuleForTestWithSuspender(pool *pgxpool.Pool, suspender contracts.OrganizationSuspender) *Module {
	return New(pool, ProviderConfig{}, nil, suspender, nil)
}

// NewWebhookModuleEngine creates a gin.Engine with both billing routes (authed)
// and public webhook routes (/webhooks/stripe, /webhooks/xendit), backed by a
// real DB. ProviderConfig is empty so webhook secrets are bypassed (dev mode).
// No organization suspender is wired, so suspend/unsuspend calls are skipped.
func NewWebhookModuleEngine(pool *pgxpool.Pool, authSub, organizationID string) *gin.Engine {
	return NewWebhookModuleEngineWithSuspender(pool, authSub, organizationID, nil)
}

// NewWebhookModuleEngineWithSuspender is NewWebhookModuleEngine with
// suspender wired as the module's organization suspender, so a test can
// assert the suspend/unsuspend calls a webhook triggers.
func NewWebhookModuleEngineWithSuspender(
	pool *pgxpool.Pool, authSub, organizationID string, suspender contracts.OrganizationSuspender,
) *gin.Engine {
	return NewWebhookModuleEngineWithOrgReader(pool, authSub, organizationID, suspender, nil)
}

// NewWebhookModuleEngineWithOrgReader is NewWebhookModuleEngineWithSuspender
// with an organization reader wired (nil leaves it unwired), for paths that
// look the organization up — a late payment for a deleted organization.
func NewWebhookModuleEngineWithOrgReader(
	pool *pgxpool.Pool, authSub, organizationID string,
	suspender contracts.OrganizationSuspender, reader contracts.OrganizationReader,
) *gin.Engine {
	gin.SetMode(gin.TestMode)
	// pool doubles as the webhook pool here — every caller of this helper
	// connects via TEST_DATABASE_URL (stratum_test, BYPASSRLS by design —
	// see testPoolBilling), not POSTGRES_APP_URL, so there's no RLS-bypass
	// distinction for this helper to preserve. webhook_rls_test.go
	// exercises the real stratum_app/stratum_webhook split directly
	// instead of through here.
	mod := New(pool, ProviderConfig{}, nil, suspender, pool)
	if reader != nil {
		mod.SetOrganizationReader(reader)
	}
	e := gin.New()
	authMW := func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: authSub})
		c.Next()
	}
	orgMW := func(c *gin.Context) {
		c.Set("organization.organization", contracts.OrganizationInfo{
			ID: organizationID, Slug: "test-ws", Name: "Test WS",
			Status: "active", OwnerID: authSub,
		})
		middleware.SetAccess(c, contracts.Access{Role: contracts.RoleOwner, Capabilities: contracts.BuiltInCapabilities(contracts.RoleOwner)})
		c.Next()
	}
	noopMW := func(c *gin.Context) { c.Next() }
	api := e.Group("/api")
	mod.Register(api, httpserver.RouteDeps{Auth: authMW, RateLimit: noopMW, Org: orgMW, Idempotency: noopMW, RLS: noopMW, MFA: noopMW})
	if err := mod.RegisterWebhooks(e.Group("/webhooks")); err != nil {
		panic(err) // unreachable with the empty ProviderConfig this test helper always uses
	}
	return e
}

// NewModuleEngine creates a full gin.Engine backed by a real DB module.
// Pass an optional referenceStub as a 4th argument to enable plan-dependent
// routes (changePlan, resumeSubscription from expired state).
func NewModuleEngine(pool *pgxpool.Pool, authSub, organizationID string, ref ...referenceStub) *gin.Engine {
	gin.SetMode(gin.TestMode)
	var r referenceStub
	if len(ref) > 0 {
		r = ref[0]
	}
	mod := NewModuleForTest(pool, r)
	e := gin.New()
	authMW := func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: authSub})
		c.Next()
	}
	orgMW := func(c *gin.Context) {
		c.Set("organization.organization", contracts.OrganizationInfo{
			ID: organizationID, Slug: "test-ws", Name: "Test WS",
			Status: "active", OwnerID: authSub,
		})
		middleware.SetAccess(c, contracts.Access{Role: contracts.RoleOwner, Capabilities: contracts.BuiltInCapabilities(contracts.RoleOwner)})
		c.Next()
	}
	noopMW := func(c *gin.Context) { c.Next() }
	api := e.Group("/api")
	mod.Register(api, httpserver.RouteDeps{Auth: authMW, RateLimit: noopMW, Org: orgMW, Idempotency: noopMW, RLS: middleware.NewRLSTxMiddleware(pool), MFA: noopMW})
	return e
}

// NewModuleEngineWithRealRLS is NewModuleEngine but wires the real
// per-request RLS transaction middleware instead of a no-op — needed for
// tests that exercise behavior which only holds under an actual
// transaction (e.g. row locks held for a request's duration), since every
// other test engine in this package fakes RLS away.
func NewModuleEngineWithRealRLS(pool *pgxpool.Pool, authSub, organizationID string, ref ...referenceStub) *gin.Engine {
	gin.SetMode(gin.TestMode)
	var r referenceStub
	if len(ref) > 0 {
		r = ref[0]
	}
	mod := NewModuleForTest(pool, r)
	e := gin.New()
	authMW := func(c *gin.Context) {
		c.Set("auth.claims", middleware.Claims{Subject: authSub})
		c.Next()
	}
	orgMW := func(c *gin.Context) {
		c.Set("organization.organization", contracts.OrganizationInfo{
			ID: organizationID, Slug: "test-ws", Name: "Test WS",
			Status: "active", OwnerID: authSub,
		})
		middleware.SetAccess(c, contracts.Access{Role: contracts.RoleOwner, Capabilities: contracts.BuiltInCapabilities(contracts.RoleOwner)})
		c.Next()
	}
	noopMW := func(c *gin.Context) { c.Next() }
	api := e.Group("/api")
	mod.Register(api, httpserver.RouteDeps{
		Auth: authMW, RateLimit: noopMW, Org: orgMW, Idempotency: noopMW,
		RLS: middleware.NewRLSTxMiddleware(pool), MFA: noopMW,
	})
	return e
}

// ReissuePendingRenewalForTest runs reissuePendingRenewal on subID in its own
// transaction, the way a schedule change reissues a pending renewal.
func ReissuePendingRenewalForTest(ctx context.Context, m *Module, pool *pgxpool.Pool, subID string) error {
	return db.WithTx(ctx, pool, func(tx db.Querier) error {
		ctx := db.WithQuerier(ctx, tx)
		sub, err := m.svc.repo.findSubscriptionByID(ctx, tx, subID)
		if err != nil {
			return err
		}
		return m.svc.reissuePendingRenewal(ctx, sub)
	})
}

// MFAWhenChoosingPlan exposes the Resume route's MFA gate.
func MFAWhenChoosingPlan(mfa gin.HandlerFunc) gin.HandlerFunc { return mfaWhenChoosingPlan(mfa) }
