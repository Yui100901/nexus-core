package api

import (
	"errors"
	"fmt"
	"time"

	"github.com/gin-gonic/gin"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
	"gorm.io/gorm"

	"nexus-core/domain/service"
	"nexus-core/global"

	_ "nexus-core/docs"
)

// Settings holds validated API configuration for one mount. Load it before
// opening or migrating the database, even if no listeners have been started.
type Settings struct {
	admins adminDirectory
	access accessSettings
}

func ReadSettings() (*Settings, error) {
	admins, err := loadAdmins()
	if err != nil {
		return nil, err
	}
	access, err := readAccessSettings()
	if err != nil {
		return nil, err
	}
	return &Settings{admins: admins, access: access}, nil
}

// Mount attaches middleware and all routes to a fresh engine. Use the returned
// runtime for workers and the same access controller for the MQTT listener.
func (s *Settings) Mount(engine *gin.Engine, db *gorm.DB, cfg *global.Config, options ...service.RuntimeOption) (*service.Runtime, *AccessController, error) {
	if s == nil || s.access.concurrency == 0 || engine == nil || db == nil || cfg == nil {
		return nil, nil, errors.New("missing router, database or configuration")
	}
	if len(engine.Routes()) != 0 {
		return nil, nil, errors.New("mount requires an empty router")
	}
	rt := service.NewRuntime(db, cfg, options...)
	source := func() *gorm.DB { return db }
	configureServer(engine, authorizeRequests(s.admins, source, rt))
	access := newAccessController(rt, db, s.access)
	registerRoutes(engine, cfg, rt, access, source)
	return rt, access, nil
}

func configureServer(r *gin.Engine, authorize gin.HandlerFunc) {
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
	r.Use(authorize)
}

func registerRoutes(r *gin.Engine, cfg *global.Config, rt *service.Runtime, access *AccessController, source databaseSource) {
	ops := operations{gate: access.gate, database: source}
	r.GET("/health", health)
	r.GET("/admin/session", func(c *gin.Context) { adminSession(c, rt.ControlEnabled()) })
	r.GET("/readyz", ops.ready)
	r.GET("/metrics", ops.metrics)

	(&LicenseController{ls: rt.Licenses()}).RegisterRoutes(r)
	(&ProductController{ps: rt.Products()}).RegisterRoutes(r)
	(&NodeController{ns: rt.Nodes()}).RegisterRoutes(r)
	(&MonitorController{ms: rt.Monitor(), as: rt.Audit()}).RegisterRoutes(r)
	(&ControlController{cs: rt.Control()}).RegisterRoutes(r)
	access.RegisterRoutes(r)

	if cfg.SwaggerEnabled {
		r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler, ginSwagger.URL(cfg.SwaggerDocURL)))
	}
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
func adminSession(c *gin.Context, enabled bool) {
	data := gin.H{"control_enabled": enabled}
	if value, ok := c.Get("admin_identity"); ok {
		u := value.(*adminUser)
		data["name"], data["role"], data["otp_writes"] = u.name, u.role, len(u.seed) > 0
		data["control_enabled"] = u.role == "admin" && enabled
	}
	Success(c, data)
}
