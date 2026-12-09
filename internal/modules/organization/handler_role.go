package organization

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/aasumitro/stratum/internal/platform/audit"
	"github.com/aasumitro/stratum/internal/platform/httpserver/middleware"
	"github.com/aasumitro/stratum/internal/platform/httpserver/request"
	"github.com/aasumitro/stratum/internal/platform/httpserver/response"
)

type roleRequest struct {
	Name         string   `json:"name" binding:"required"`
	Capabilities []string `json:"capabilities"`
}

type grantRequest struct {
	AuthSub           string `json:"auth_sub" binding:"required"`
	WebhookEndpointID string `json:"webhook_endpoint_id" binding:"omitempty,uuid"`
}

// listRoles godoc
// @Summary      List custom roles
// @Description  Owner only. Every custom role with its grants, the capabilities a role may hold, the ones that
// @Description  apply to a single webhook endpoint, and the role limit.
// @Tags         organization
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string  true  "Organization ID"
// @Success      200             {object}  response.Payload{data=rolesView}
// @Failure      403             {object}  response.Payload  "roles.manage required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/roles [get]
func (h *handler) listRoles(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)
	view, err := h.svc.listRoles(c.Request.Context(), ws.ID)
	if err != nil {
		response.FromError(c, err)
		return
	}
	response.Success(view).JSON(c, http.StatusOK)
}

// createRole godoc
// @Summary      Create a custom role
// @Description  Owner only. A name of 1-50 characters after trimming, unique in the organization ignoring case and not
// @Description  owner/admin/member, and 1-4 capabilities from the grantable set; webhooks.manage needs webhooks.view.
// @Tags         organization
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string       true  "Organization ID"
// @Param        body            body      roleRequest  true  "Role"
// @Success      201             {object}  response.Payload{data=roleRecord}
// @Failure      422             {object}  response.Payload  "invalid name or capabilities, reserved name, or the role limit reached"
// @Failure      409             {object}  response.Payload  "a role with this name exists"
// @Failure      403             {object}  response.Payload  "roles.manage required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/roles [post]
func (h *handler) createRole(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)
	var req roleRequest
	if !request.Bind(c, &req) {
		return
	}
	rec, err := h.svc.createRole(c.Request.Context(), ws.ID, req.Name, req.Capabilities)
	if err != nil {
		response.FromError(c, err)
		return
	}
	audit.SetAfter(c, roleState(rec))
	response.Success(rec).JSON(c, http.StatusCreated)
}

// updateRole godoc
// @Summary      Replace a custom role's name and capabilities
// @Description  Owner only. The same rules as create. A role granted on a webhook endpoint must keep a webhook
// @Description  capability. Every grantee's access changes within 10 seconds.
// @Tags         organization
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string       true  "Organization ID"
// @Param        roleID          path      string       true  "Role ID"
// @Param        body            body      roleRequest  true  "Role"
// @Success      200             {object}  response.Payload{data=roleRecord}
// @Failure      422             {object}  response.Payload  "invalid name or capabilities, reserved name, or the role no longer applies to an endpoint it is granted on"
// @Failure      409             {object}  response.Payload  "a role with this name exists"
// @Failure      404             {object}  response.Payload  "role not found"
// @Failure      403             {object}  response.Payload  "roles.manage required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/roles/{roleID} [patch]
func (h *handler) updateRole(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)
	var req roleRequest
	if !request.Bind(c, &req) {
		return
	}
	before, after, err := h.svc.updateRole(c.Request.Context(), ws.ID, c.Param("roleID"), req.Name, req.Capabilities)
	if err != nil {
		response.FromError(c, err)
		return
	}
	audit.SetBefore(c, roleState(before))
	audit.SetAfter(c, roleState(after))
	h.invalidateGrantees(c, ws.ID, after.Grants)
	response.Success(after).JSON(c, http.StatusOK)
}

// deleteRole godoc
// @Summary      Delete a custom role
// @Description  Owner only. Deletes every grant of the role too.
// @Tags         organization
// @Security     BearerAuth
// @Param        organizationID  path  string  true  "Organization ID"
// @Param        roleID          path  string  true  "Role ID"
// @Success      204             "no content"
// @Failure      404             {object}  response.Payload  "role not found"
// @Failure      403             {object}  response.Payload  "roles.manage required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/roles/{roleID} [delete]
func (h *handler) deleteRole(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)
	rec, err := h.svc.deleteRole(c.Request.Context(), ws.ID, c.Param("roleID"))
	if err != nil {
		response.FromError(c, err)
		return
	}
	state := roleState(rec)
	grants := make([]map[string]any, len(rec.Grants))
	for i, g := range rec.Grants {
		grants[i] = map[string]any{"id": g.ID, auditAuthSub: g.AuthSub, "webhook_endpoint_id": g.WebhookEndpointID}
	}
	state["grants"] = grants
	audit.SetBefore(c, state)
	h.invalidateGrantees(c, ws.ID, rec.Grants)
	c.Status(http.StatusNoContent)
}

// grantRole godoc
// @Summary      Grant a custom role to a member
// @Description  Owner only. Without webhook_endpoint_id the role applies to the whole organization; with it, only the
// @Description  role's webhook capabilities apply, on that endpoint alone. The owner cannot be granted a role.
// @Tags         organization
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        organizationID  path      string        true  "Organization ID"
// @Param        roleID          path      string        true  "Role ID"
// @Param        body            body      grantRequest  true  "Grant"
// @Success      201             {object}  response.Payload{data=grantRecord}
// @Failure      422             {object}  response.Payload  "validation failed, the target is the owner, or the role has no webhook capability for an endpoint grant"
// @Failure      409             {object}  response.Payload  "the member already holds this role on this scope"
// @Failure      404             {object}  response.Payload  "role, member or webhook not found"
// @Failure      403             {object}  response.Payload  "roles.manage required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/roles/{roleID}/grants [post]
func (h *handler) grantRole(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)
	var req grantRequest
	if !request.Bind(c, &req) {
		return
	}
	grant, role, err := h.svc.grantRole(c.Request.Context(), ws.ID, c.Param("roleID"), req.AuthSub, req.WebhookEndpointID)
	if err != nil {
		response.FromError(c, err)
		return
	}
	audit.SetAfter(c, map[string]any{
		"id": grant.ID, "role_id": role.ID, "role_name": role.Name, auditAuthSub: grant.AuthSub,
		"webhook_endpoint_id": grant.WebhookEndpointID,
	})
	h.invalidateAccess(c, ws.ID, grant.AuthSub)
	response.Success(grant).JSON(c, http.StatusCreated)
}

// revokeGrant godoc
// @Summary      Revoke one grant of a custom role
// @Description  Owner only.
// @Tags         organization
// @Security     BearerAuth
// @Param        organizationID  path  string  true  "Organization ID"
// @Param        roleID          path  string  true  "Role ID"
// @Param        grantID         path  string  true  "Grant ID"
// @Success      204             "no content"
// @Failure      404             {object}  response.Payload  "grant not found"
// @Failure      403             {object}  response.Payload  "roles.manage required"
// @Failure      401             {object}  response.Payload  "missing/invalid auth token"
// @Router       /organizations/{organizationID}/roles/{roleID}/grants/{grantID} [delete]
func (h *handler) revokeGrant(c *gin.Context) {
	ws, _ := middleware.OrganizationFromContext(c)
	grant, err := h.svc.revokeGrant(c.Request.Context(), ws.ID, c.Param("roleID"), c.Param("grantID"))
	if err != nil {
		response.FromError(c, err)
		return
	}
	audit.SetBefore(c, grant)
	h.invalidateAccess(c, ws.ID, grant.AuthSub)
	c.Status(http.StatusNoContent)
}

// auditAuthSub is the key that names a member in an audit state.
const auditAuthSub = "auth_sub"

func roleState(r roleRecord) map[string]any {
	return map[string]any{"id": r.ID, "name": r.Name, "capabilities": r.Capabilities}
}

// invalidateGrantees clears the cached access of every member a role is granted to.
func (h *handler) invalidateGrantees(c *gin.Context, organizationID string, grants []grantRecord) {
	seen := map[string]bool{}
	for _, g := range grants {
		if !seen[g.AuthSub] {
			seen[g.AuthSub] = true
			h.invalidateAccess(c, organizationID, g.AuthSub)
		}
	}
}
