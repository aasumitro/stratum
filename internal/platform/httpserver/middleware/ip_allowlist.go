package middleware

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"github.com/gin-gonic/gin"
)

// NewIPAllowlistMiddleware restricts access to the route based on the
// caller's IP, resolved via gin's Context.ClientIP(). ClientIP() is only
// safe to trust once (*gin.Engine).SetTrustedProxies matches the
// deployment (httpserver.New wires it from config.TrustedProxies). Without
// it, gin ignores forwarded-for headers and uses the TCP peer, so this fails
// closed; with it, this sees the real caller behind a load balancer instead
// of the proxy's own IP.
//
// An empty cidrs list allows all traffic: config.RequireSecretsOutsideDev
// refuses to boot outside development with it unset, and this also logs a
// warning so an empty list is never silent.
func NewIPAllowlistMiddleware(cidrs []string) (gin.HandlerFunc, error) {
	if len(cidrs) == 0 {
		slog.Warn("ip allowlist: empty CIDR list, allowing all traffic — must not run outside development")
		return func(c *gin.Context) { c.Next() }, nil
	}

	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, fmt.Errorf("ip allowlist: invalid CIDR %q: %w", cidr, err)
		}
		nets = append(nets, n)
	}

	return func(c *gin.Context) {
		clientIP := c.ClientIP()
		ip := net.ParseIP(clientIP)
		for _, n := range nets {
			if ip != nil && n.Contains(ip) {
				c.Next()
				return
			}
		}
		slog.WarnContext(c.Request.Context(), "ip allowlist: rejected request", "client_ip", clientIP)
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "source not allowed"})
	}, nil
}
