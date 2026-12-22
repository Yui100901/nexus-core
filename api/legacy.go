package api

import (
	"sync"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"nexus-core/global"
)

func legacyDB() *gorm.DB { return global.DB }

// WebEngine remains available to embedders that capture the default engine
// before RegisterDefaultRoutes. Defer reading credentials until first use.
// Deprecated: use gin.New and Settings.Mount.
var WebEngine = legacyEngine()

func legacyEngine() *gin.Engine {
	r := gin.New()
	auth := sync.OnceValue(legacyAuthorization)
	configureServer(r, func(c *gin.Context) { auth()(c) })
	return r
}

func legacyAuthorization() gin.HandlerFunc {
	admins, err := loadAdmins()
	if err != nil {
		panic(err)
	}
	return authorizeRequests(admins, legacyDB, nil)
}

// NewServer preserves middleware setup for custom route sets.
// New applications should use Settings.Mount to bind handlers to their own database.
func NewServer() *gin.Engine {
	r := gin.New()
	configureServer(r, legacyAuthorization())
	return r
}

// Deprecated: use Settings.Mount to keep requests, seats and workers scoped to one app.
func RegisterDefaultRoutes() *AccessController {
	access := NewAccessController()
	registerRoutes(WebEngine, global.GetConfig(), nil, access, legacyDB)
	return access
}

// NewAccessController 创建新的访问控制器实例
func NewAccessController() *AccessController {
	settings, err := readAccessSettings()
	if err != nil {
		panic(err)
	}
	return newAccessController(nil, legacyDB(), settings)
}
