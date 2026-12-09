package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/aasumitro/stratum/internal/contracts"
)

const memberAccessContextKey = "organization.access"

// RequireCapability returns middleware that lets the request through only when the caller's
// access, set by NewOrganizationMiddleware, holds capability. With resourceParam empty the
// capability must be held on the whole organization; otherwise it may also be held on the one
// resource the path parameter names.
func RequireCapability(capability contracts.Capability, resourceParam string) gin.HandlerFunc {
	return func(c *gin.Context) {
		access, ok := AccessFromContext(c)
		resourceID := ""
		if resourceParam != "" {
			resourceID = c.Param(resourceParam)
		}
		if !ok || !access.Can(capability, resourceID) {
			AbortInsufficientPermissions(c)
			return
		}
		c.Next()
	}
}

// AbortInsufficientPermissions answers a refused caller the way every capability check does.
func AbortInsufficientPermissions(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "insufficient permissions"})
}

// SetAccess stores the caller's access in the current organization.
func SetAccess(c *gin.Context, access contracts.Access) {
	c.Set(memberAccessContextKey, access)
}

// AccessFromContext retrieves the caller's access in the current organization.
func AccessFromContext(c *gin.Context) (contracts.Access, bool) {
	v, exists := c.Get(memberAccessContextKey)
	if !exists {
		return contracts.Access{}, false
	}
	access, ok := v.(contracts.Access)
	return access, ok
}
