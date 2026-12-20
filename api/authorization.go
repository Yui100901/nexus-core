package api

import (
	"crypto/subtle"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"

	"nexus-core/domain/service"
)

// Use the matched route template, never a caller-provided URL prefix. All new
// handlers, including compatibility aliases, require admin access by default.
func authorizeRequests() gin.HandlerFunc {
	admin := strings.TrimSpace(os.Getenv("NEXUS_ADMIN_TOKEN"))
	return func(c *gin.Context) {
		path := c.FullPath()
		route := c.Request.Method + " " + path
		c.Header("Cache-Control", "no-store")
		switch route {
		case "GET /health", "POST /access/register", "POST /access/heartbeat", "GET /access/ws", "POST /access/secure":
			c.Request = c.Request.WithContext(service.WithAuditOperator(c.Request.Context(), "client"))
			c.Next()
			return
		}
		token := bearerToken(c)
		if token == "" {
			unauthorized(c)
			return
		}
		isAdmin := admin != "" && subtle.ConstantTimeCompare([]byte(admin), []byte(token)) == 1
		control := path == "/licenses/:id/service-scope" || strings.HasPrefix(path, "/control-") || strings.HasPrefix(path, "/node-capabilities") || strings.HasPrefix(path, "/node-control/")
		if control && !service.ControlEnabled() {
			c.Abort()
			Forbidden(c, "remote control is disabled")
			return
		}
		switch route {
		case "POST /node-capabilities", "POST /control-commands/:id/complete", "GET /node-control/ws":
			if isAdmin {
				c.Abort()
				Forbidden(c, "node identity required")
				return
			}
			ctx, err := service.AuthenticateNode(c.Request.Context(), token)
			if err != nil {
				c.Abort()
				HandleError(c, err)
				return
			}
			c.Request = c.Request.WithContext(ctx)
		default:
			if !isAdmin {
				if strings.HasPrefix(token, service.NodeTokenPrefix) {
					c.Abort()
					Forbidden(c, "administrator identity required")
				} else {
					unauthorized(c)
				}
				return
			}
			c.Request = c.Request.WithContext(service.WithAuditOperator(c.Request.Context(), "admin"))
		}
		c.Next()
	}
}

func unauthorized(c *gin.Context) {
	c.Header("WWW-Authenticate", `Bearer realm="nexus-core"`)
	c.Abort()
	JSON(c, http.StatusUnauthorized, http.StatusUnauthorized, "authentication required", nil)
}

func bearerToken(c *gin.Context) string {
	headers := c.Request.Header.Values("Authorization")
	parts := strings.Fields(c.GetHeader("Authorization"))
	if len(headers) != 1 || len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return parts[1]
}
