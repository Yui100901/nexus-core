package api

import (
	"fmt"
	"time"

	"github.com/gin-gonic/gin"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	"nexus-core/domain/service"
	"nexus-core/global"

	_ "nexus-core/docs"
)

//
// @Author yfy2001
// @Date 2025/7/22 09 26
//

var WebEngine *gin.Engine

// NewServer 创建并配置Gin服务器引擎
// 包括跨域配置、请求ID中间件和简单日志中间件
func NewServer() *gin.Engine {
	r := gin.New()
	// Never redirect a legacy path containing a credential or log raw URLs.
	r.RedirectTrailingSlash = false
	r.Use(CorsMiddleware())
	// Log the registered route template only, including for retired URLs.
	r.Use(func(c *gin.Context) {
		start := time.Now()
		c.Next()
		latency := time.Since(start)
		status := c.Writer.Status()
		fmt.Fprintf(gin.DefaultWriter, "%s %s %d %s\n", c.Request.Method, c.FullPath(), status, latency)
	})
	// Gin's default recovery dumps headers, URLs and panic values.
	r.Use(gin.RecoveryWithWriter(nil))
	r.Use(authorizeRequests())
	return r
}

// RegisterDefaultRoutes 注册默认的API路由
// 包括健康检查端点、控制器路由和Swagger文档
func RegisterDefaultRoutes() *AccessController {
	WebEngine.GET("/health", health)
	WebEngine.GET("/admin/session", adminSession)

	// controllers
	NewLicenseController().RegisterRoutes(WebEngine)
	NewProductController().RegisterRoutes(WebEngine)
	NewNodeController().RegisterRoutes(WebEngine)
	access := NewAccessController()
	access.RegisterRoutes(WebEngine)
	WebEngine.GET("/readyz", ready)
	WebEngine.GET("/metrics", access.gate.metrics)
	NewControlController().RegisterRoutes(WebEngine)
	NewMonitorController().RegisterRoutes(WebEngine)

	// serve swagger UI under /swagger when enabled in config
	cfg := global.GetConfig()
	if cfg.SwaggerEnabled {
		// the generated swagger JSON is served at /swagger/doc.json by swag; use that URL in the UI
		WebEngine.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler, ginSwagger.URL(cfg.SwaggerDocURL)))
	}
	return access
}

// health reports liveness without testing database availability.
// @Summary 服务存活检查
// @Tags system
// @Produce json
// @Security
// @Success 200 {object} api.CommonResponse "data.status 为 ok"
// @Router /health [get]
func health(c *gin.Context) {
	Success(c, map[string]string{"status": "ok"})
}

// adminSession verifies the administrator token without issuing a session.
// @Summary 验证管理员令牌并查询远控开关
// @Tags system
// @Produce json
// @Success 200 {object} api.CommonResponse "data.control_enabled 为布尔值"
// @Failure 401 {object} api.CommonResponse
// @Router /admin/session [get]
func adminSession(c *gin.Context) {
	data := gin.H{"control_enabled": service.ControlEnabled()}
	if value, ok := c.Get("admin_identity"); ok {
		u := value.(*adminUser)
		data["name"], data["role"], data["otp_writes"] = u.name, u.role, len(u.seed) > 0
		data["control_enabled"] = u.role == "admin" && service.ControlEnabled()
	}
	Success(c, data)
}

func init() {
	WebEngine = NewServer()
}
