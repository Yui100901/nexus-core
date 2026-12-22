package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"nexus-core/domain/service"
)

// Use the matched route template, never a caller-provided URL prefix. All new
// handlers, including compatibility aliases, require admin access by default.
func authorizeRequests(admins adminDirectory, database databaseSource, rt *service.Runtime) gin.HandlerFunc {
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
		user := admins.identity(token)
		control := path == "/licenses/:id/service-scope" || strings.HasPrefix(path, "/control-") || strings.HasPrefix(path, "/node-capabilities") || strings.HasPrefix(path, "/node-control/")
		if control && !rt.ControlEnabled() {
			c.Abort()
			Forbidden(c, "remote control is disabled")
			return
		}
		switch route {
		case "POST /node-capabilities", "POST /control-commands/:id/complete", "GET /node-control/ws":
			if user != nil {
				c.Abort()
				Forbidden(c, "node identity required")
				return
			}
			ctx, err := rt.AuthenticateNode(c.Request.Context(), token)
			if err != nil {
				c.Abort()
				HandleError(c, err)
				return
			}
			c.Request = c.Request.WithContext(ctx)
		default:
			if user == nil {
				if strings.HasPrefix(token, service.NodeTokenPrefix) {
					c.Abort()
					Forbidden(c, "administrator identity required")
				} else {
					unauthorized(c)
				}
				return
			}
			operator := "admin"
			if user.name != "" {
				if !user.allows(route) {
					c.Abort()
					Forbidden(c, "当前角色没有此权限")
					return
				}
				if c.Request.Method != http.MethodGet && route != "POST /licenses/lookup" && !user.requireOTP(c, database(), time.Now()) {
					c.Abort()
					return
				}
				operator += ":" + user.name
				c.Set("admin_identity", user)
			}
			c.Request = c.Request.WithContext(service.WithAuditOperator(c.Request.Context(), operator))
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
