package billing

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/aasumitro/stratum/internal/contracts"
	"github.com/aasumitro/stratum/internal/platform/audit"
	"github.com/aasumitro/stratum/internal/platform/httpserver/middleware"
	"github.com/aasumitro/stratum/internal/platform/httpserver/reqctx"
	"github.com/aasumitro/stratum/internal/platform/httpserver/request"
	"github.com/aasumitro/stratum/internal/platform/httpserver/response"
)

// --- subscription routes (organization-scoped) ---

// Audit before/after snapshot keys shared by changePlan and
// downgradeSubscription's before/after logging below.
const (
	auditKeyPlan   = "plan"
	auditKeyCycle  = "cycle"
	auditKeyStatus = "status"
)

// subscriptionWithCoupon extends subscriptionRecord's JSON shape with the
// subscription's currently-active coupon code and its extend-cap, if any —
// kept as a response wrapper rather than fields on subscriptionRecord
// itself so every other call site returning that type is unaffected.
type subscriptionWithCoupon struct {
	subscriptionRecord
	ActiveCoupon *string `json:"active_coupon,omitempty"`
	// MaxExtendableMonths lets the frontend gate the Extend flow's counter,
	// "Switch to Annual" option, and entry point without re-deriving the
	// 24-month runway cap from raw dates itself (see maxExtendableMonths
	// in service_subscription_billing.go for why that's rejected). 0 for a
	// subscription with no current period (e.g. still trialing) — nothing
	// to extend.
	MaxExtendableMonths int `json:"max_extendable_months"`
}

// getSubscription godoc
// @Summary      Get the organization's subscription
// @Tags         billing
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string  true  "Organization ID"
// @Success      200             {object}  response.Payload{data=subscriptionWithCoupon}
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing [get]
func (h *handler) getSubscription(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	sub, err := h.svc.getSubscription(
		c.Request.Context(), subjectTypeOrganization, ws.ID)
	if err != nil {
		response.FromError(c, err)
		return
	}

	resp := subscriptionWithCoupon{subscriptionRecord: *sub}
	if redemption, err := h.svc.findActiveCouponRedemption(
		c.Request.Context(), h.svc.querier(c.Request.Context()), sub.ID,
	); err == nil {
		resp.ActiveCoupon = &redemption.CouponCode
	}
	if sub.PeriodEnd != nil {
		resp.MaxExtendableMonths = maxExtendableMonths(*sub.PeriodEnd, time.Now())
	}
	response.Success(resp).JSON(c, http.StatusOK)
}

// listPlansCatalog godoc
// @Summary      List the plan catalog, scoped to this subscription's currency
// @Description  Same catalog as GET /references/plans, but prices are scoped to the
// @Description  subscription's own already-fixed currency instead of the caller's GeoIP-resolved
// @Description  one — correct for an existing subscription, which never changes currency.
// @Description  When the organization is on a plan retired from sale, that plan is listed too,
// @Description  with active false, so its screens can price it; it is never offered for a change.
// @Tags         billing
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string  true  "Organization ID"
// @Success      200             {object}  response.Payload{data=[]contracts.PlanInfo}
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/plans/catalog [get]
func (h *handler) listPlansCatalog(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	plans, err := h.svc.listPlansCatalog(c.Request.Context(), ws.ID)
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.List(plans, int64(len(plans))).JSON(c, http.StatusOK)
}

type changePlanRequest struct {
	// Plan is validated dynamically against billing.plans via the catalog
	// lookup in changePlan — no oneof here: a static enum would reject any plan an
	// operator adds through Studio's catalog composition UI that isn't one
	// of the 3 originally-seeded slugs.
	Plan  string `json:"plan"  binding:"required"`
	Cycle string `json:"cycle" binding:"required,oneof=monthly yearly"`
	// TermsAgreed must be true — binding:"required" on a bool rejects both a
	// missing field and an explicit false, since the validator treats false
	// as the zero value.
	TermsAgreed bool `json:"terms_agreed" binding:"required"`
}

type changePlanMetadata struct {
	TermsAgreed bool      `json:"terms_agreed"`
	AgreedAt    time.Time `json:"agreed_at"`
}

// changePlan godoc
// @Summary      Change the subscription plan
// @Description  Owner only. Requires step-up MFA (aal2) if the caller has MFA enabled. A lower plan is
// @Description  refused on every status with PLAN_CHANGE_IS_DOWNGRADE: use POST .../billing/downgrade. A
// @Description  plan with no price is refused with PLAN_NOT_SELF_SERVICE, unless the subscription is
// @Description  already on it and only the cycle changes.
// @Tags         billing
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string             true  "Organization ID"
// @Param        body            body      changePlanRequest  true  "New plan and cycle"
// @Success      200             {object}  response.Payload{data=subscriptionRecord}
// @Failure      422             {object}  response.Payload  "validation failed; a lower plan (PLAN_CHANGE_IS_DOWNGRADE); in grace a higher plan or another cycle (GRACE_PAYMENT_REQUIRED); a payment is processing (PAYMENT_PROCESSING)"
// @Failure      403             {object}  response.Payload  "owner role or MFA step-up required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/plan [patch]
func (h *handler) changePlan(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	if h.svc != nil {
		if before, err := h.svc.getSubscription(
			c.Request.Context(), subjectTypeOrganization, ws.ID,
		); err == nil {
			audit.SetBefore(c, map[string]any{auditKeyPlan: before.Plan, auditKeyCycle: before.Cycle, auditKeyStatus: before.Status})
		}
	}

	var req changePlanRequest
	if !request.Bind(c, &req) {
		return
	}

	metadata, _ := json.Marshal(changePlanMetadata{
		TermsAgreed: req.TermsAgreed,
		AgreedAt:    time.Now().UTC(),
	})
	_, sub, err := h.svc.changePlanForOwner(
		c.Request.Context(), subjectTypeOrganization,
		ws.ID, req.Plan, req.Cycle, reqctx.Subject(c), metadata)
	if err != nil {
		response.FromError(c, err)
		return
	}
	audit.SetAfter(c, map[string]any{auditKeyPlan: sub.Plan, auditKeyCycle: sub.Cycle, auditKeyStatus: sub.Status})
	response.Success(sub).JSON(c, http.StatusOK)
}

type downgradeSubscriptionRequest struct {
	Plan                    string   `json:"plan" binding:"required"`
	Cycle                   string   `json:"cycle" binding:"required,oneof=monthly yearly"`
	PreferredMemberAuthSubs []string `json:"preferred_member_auth_subs"`
}

// downgradeSubscriptionResponse carries the OverageResolution alongside the
// updated subscription so the frontend's success screen can show exactly
// what was removed and whether each item was owner-selected or
// auto-selected, instead of only recording it in the audit trail.
type downgradeSubscriptionResponse struct {
	Subscription *subscriptionRecord         `json:"subscription"`
	Overage      contracts.OverageResolution `json:"overage"`
}

// downgradeSubscription godoc
// @Summary      Downgrade the subscription plan and resolve overage
// @Description  Owner only. Requires step-up MFA (aal2) if the caller has MFA enabled.
// @Tags         billing
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string                        true  "Organization ID"
// @Param        body            body      downgradeSubscriptionRequest  true  "Downgrade details"
// @Success      200             {object}  response.Payload{data=downgradeSubscriptionResponse}
// @Failure      422             {object}  response.Payload  "validation failed; a payment is processing (PAYMENT_PROCESSING)"
// @Failure      403             {object}  response.Payload  "owner role or MFA step-up required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/downgrade [post]
func (h *handler) downgradeSubscription(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	sub, err := h.svc.getSubscription(c.Request.Context(), subjectTypeOrganization, ws.ID)
	if err == nil {
		audit.SetBefore(c, map[string]any{"current_plan": sub.Plan, "current_cycle": sub.Cycle})
	}

	var req downgradeSubscriptionRequest
	if !request.Bind(c, &req) {
		return
	}

	audit.SetAfter(c, map[string]any{"target_plan": req.Plan, "target_cycle": req.Cycle, "preferred_member_auth_subs": req.PreferredMemberAuthSubs})

	updated, overage, err := h.svc.downgradeSubscription(c.Request.Context(), subjectTypeOrganization, ws.ID, req.Plan, req.Cycle, reqctx.Subject(c), req.PreferredMemberAuthSubs)
	if err != nil {
		response.FromError(c, err)
		return
	}
	audit.SetAfter(c, map[string]any{auditKeyPlan: updated.Plan, auditKeyCycle: updated.Cycle, auditKeyStatus: updated.Status})
	response.Success(downgradeSubscriptionResponse{Subscription: updated, Overage: overage}).JSON(c, http.StatusOK)
}

// undoDowngrade godoc
// @Summary      Undo a scheduled plan downgrade
// @Description  Owner only. Requires step-up MFA (aal2) if the caller has MFA enabled.
// @Tags         billing
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string  true  "Organization ID"
// @Success      200             {object}  response.Payload{data=subscriptionRecord}
// @Failure      422             {object}  response.Payload  "nothing scheduled to undo; a payment is processing (PAYMENT_PROCESSING)"
// @Failure      403             {object}  response.Payload  "owner role or MFA step-up required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/downgrade/undo [post]
func (h *handler) undoDowngrade(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	sub, err := h.svc.undoScheduledPlanDowngrade(
		c.Request.Context(), subjectTypeOrganization, ws.ID, reqctx.Subject(c))
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.Success(sub).JSON(c, http.StatusOK)
}

// undoCancellation godoc
// @Summary      Undo a scheduled cancellation
// @Description  Owner only.
// @Tags         billing
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string  true  "Organization ID"
// @Success      200             {object}  response.Payload{data=subscriptionRecord}
// @Failure      422             {object}  response.Payload  "nothing scheduled to undo"
// @Failure      403             {object}  response.Payload  "owner role required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/cancel/undo [post]
func (h *handler) undoCancellation(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	sub, err := h.svc.undoScheduledCancellation(
		c.Request.Context(), subjectTypeOrganization, ws.ID, reqctx.Subject(c))
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.Success(sub).JSON(c, http.StatusOK)
}

type cancelSubscriptionRequest struct {
	Reason  string `json:"reason"  binding:"required,oneof=too_expensive missing_features switching_provider no_longer_needed other"`
	Details string `json:"details" binding:"omitempty,max=500"`
}

// cancelSubscription godoc
// @Summary      Cancel the subscription
// @Description  Owner only. Schedules the cancellation for the end of the paid period (or trial). In grace that period
// @Description  has already ended: the response still shows status grace with scheduled_cancel_at set, and the
// @Description  cancellation applies within moments, ending access.
// @Tags         billing
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string                     true  "Organization ID"
// @Param        body            body      cancelSubscriptionRequest  true  "Cancellation reason"
// @Success      200             {object}  response.Payload{data=subscriptionRecord}
// @Failure      422             {object}  response.Payload  "validation failed; a payment is processing (PAYMENT_PROCESSING)"
// @Failure      403             {object}  response.Payload  "owner role required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/cancel [post]
func (h *handler) cancelSubscription(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	var req cancelSubscriptionRequest
	if !request.Bind(c, &req) {
		return
	}

	sub, err := h.svc.cancelSubscription(
		c.Request.Context(), subjectTypeOrganization,
		ws.ID, reqctx.Subject(c), req.Reason, req.Details)
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.Success(sub).JSON(c, http.StatusOK)
}

type extendSubscriptionRequest struct {
	Months         int  `json:"months" binding:"required_without=SwitchToAnnual,omitempty,min=1,max=24"`
	SwitchToAnnual bool `json:"switch_to_annual"`
}

// extendSubscription godoc
// @Summary      Extend the subscription
// @Description  Owner only. Requires step-up MFA (aal2) if the caller has MFA enabled.
// @Tags         billing
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string                      true  "Organization ID"
// @Param        body            body      extendSubscriptionRequest  true  "Months to extend by, or switch_to_annual"
// @Success      200             {object}  response.Payload{data=invoiceRecord}
// @Failure      422             {object}  response.Payload  "validation failed; in grace (GRACE_PAYMENT_REQUIRED); a payment is processing (PAYMENT_PROCESSING)"
// @Failure      403             {object}  response.Payload  "owner role or MFA step-up required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/extend [post]
func (h *handler) extendSubscription(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	var req extendSubscriptionRequest
	if !request.Bind(c, &req) {
		return
	}

	inv, err := h.svc.extendSubscription(
		c.Request.Context(), subjectTypeOrganization,
		ws.ID, req.Months, req.SwitchToAnnual, reqctx.Subject(c))
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.Success(inv).JSON(c, http.StatusOK)
}

// activateTrialNow godoc
// @Summary      Activate a trial immediately
// @Description  Owner only. Converts an active trial to a paid subscription before its scheduled end. Requires step-up MFA (aal2) if the caller has MFA enabled. data is the invoice to pay, or null when a coupon covers the whole charge.
// @Tags         billing
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string  true  "Organization ID"
// @Success      200             {object}  response.Payload{data=invoiceRecord}
// @Failure      422             {object}  response.Payload  "not trialing, a cancellation is scheduled (CANCELLATION_SCHEDULED), the plan has no price (PLAN_NOT_SELF_SERVICE), or a payment is processing (PAYMENT_PROCESSING)"
// @Failure      403             {object}  response.Payload  "owner role or MFA step-up required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/activate [post]
func (h *handler) activateTrialNow(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	inv, err := h.svc.activateTrialNow(
		c.Request.Context(), subjectTypeOrganization,
		ws.ID, reqctx.Subject(c))
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.Success(inv).JSON(c, http.StatusOK)
}

// resumeSubscriptionRequest names the plan an ended subscription resumes on. It
// is optional: without it the subscription resumes on its own plan, which must
// still be on sale.
type resumeSubscriptionRequest struct {
	Plan  string `json:"plan" binding:"required_with=Cycle"`
	Cycle string `json:"cycle" binding:"required_with=Plan,omitempty,oneof=monthly yearly"`
}

// mfaWhenChoosingPlan runs mfa only for a Resume that names a plan: that one
// changes the plan, as PATCH /plan does, while a plain Resume pays for the plan
// the subscription already has. The body is read here and put back for the handler.
func mfaWhenChoosingPlan(mfa gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 64<<10))
		if err != nil {
			response.Error("INVALID_REQUEST", "could not read the request body").JSON(c, http.StatusBadRequest)
			c.Abort()
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		var req resumeSubscriptionRequest
		if json.Unmarshal(body, &req) == nil && req.Plan != "" {
			mfa(c)
		}
	}
}

// resumeSubscription godoc
// @Summary      Resume a cancelled or expired subscription
// @Description  Owner only. Issues an invoice for the next period and returns the subscription
// @Description  unchanged; it reactivates once that invoice is paid. A repeat request while the
// @Description  invoice is still unpaid reuses it instead of issuing another. A coupon covering the
// @Description  whole charge reactivates at once, with no invoice.
// @Description  A subscription on a plan retired from sale does not resume on it: the optional body
// @Description  names a plan on sale and a cycle to resume on instead, replacing the plan, any
// @Description  scheduled plan change and an unpaid Resume invoice. A body is accepted only off a
// @Description  retired plan, never names a lower plan (that goes through /downgrade), and needs a
// @Description  verified second factor from an owner with MFA enabled. A Resume invoice issued
// @Description  before the plan was retired is still honored.
// @Tags         billing
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string                     true   "Organization ID"
// @Param        body            body      resumeSubscriptionRequest  false  "Plan and cycle to resume on (both or neither)"
// @Success      200             {object}  response.Payload{data=subscriptionRecord}
// @Failure      422             {object}  response.Payload  "not cancelled or expired (SUBSCRIPTION_NOT_RESUMABLE), the plan has no price in this currency and cycle (PLAN_NOT_SELF_SERVICE), the plan is retired or unknown (UNKNOWN_PLAN), a plan named while the subscription's own is on sale (PLAN_CHANGE_NOT_ALLOWED), a lower plan named (PLAN_CHANGE_IS_DOWNGRADE), a payment is still processing (PAYMENT_PROCESSING), or an invalid body"
// @Failure      403             {object}  response.Payload  "owner role required, or a plan named without a verified second factor (MFA_REQUIRED)"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/billing/resume [post]
func (h *handler) resumeSubscription(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)

	// No body at all is a plain Resume, also when its length is not declared.
	var req resumeSubscriptionRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		request.ValidationError(err).JSON(c, http.StatusUnprocessableEntity)
		return
	}
	var target *planChoice
	if req.Plan != "" {
		target = &planChoice{Plan: req.Plan, Cycle: req.Cycle}
	}
	sub, err := h.svc.resumeSubscription(
		c.Request.Context(), subjectTypeOrganization,
		ws.ID, reqctx.Subject(c), target)
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.Success(sub).JSON(c, http.StatusOK)
}
