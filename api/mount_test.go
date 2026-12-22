package api

import (
	"net/http"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/licensekey"
)

func mountDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	dir := t.TempDir()
	db, err := base.InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: filepath.Join(dir, "server.db")})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := base.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := licensekey.Enable(db, filepath.Join(dir, "test.key")); err != nil {
		t.Fatal(err)
	}
	return db
}

// Exercise the same composition used by the executable without setting any
// process-wide DB, monitor or engine. Both databases issue product/license 1.
func TestMountIsolatesApplications(t *testing.T) {
	gin.SetMode(gin.TestMode)
	type app struct {
		db     *gorm.DB
		router *gin.Engine
		admin  string
	}
	build := func(token string, control bool) app {
		t.Helper()
		t.Setenv("NEXUS_ADMIN_TOKEN", token)
		t.Setenv("NEXUS_CONTROL_ENABLED", strconv.FormatBool(control))
		t.Setenv("NEXUS_ACCESS_KEY_DIR", t.TempDir())
		db := mountDatabase(t)
		router := gin.New()
		settings, err := ReadSettings()
		if err != nil {
			t.Fatal(err)
		}
		rt, access, err := settings.Mount(router, db, &global.Config{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(rt.CloseControlWebSockets)
		t.Cleanup(access.CloseWebSockets)
		return app{db, router, token}
	}
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			a, b := build("a-admin", true), build("b-admin", false)
			expectStatus(t, a.router, b.admin, "GET", "/readyz", nil, 401)
			expectStatus(t, b.router, a.admin, "GET", "/readyz", nil, 401)
			call := func(x app, method, path string, data any) map[string]any {
				t.Helper()
				return doJSONWithToken(t, x.router, x.admin, method, path, data).Data.(map[string]any)
			}
			if call(a, "GET", "/admin/session", nil)["control_enabled"] != true || call(b, "GET", "/admin/session", nil)["control_enabled"] != false {
				t.Fatal("remote control setting leaked between instances")
			}
			seed := func(x app) gin.H {
				t.Helper()
				product := call(x, "POST", "/products", gin.H{"name": "test-product"})
				if product["id"] != float64(1) {
					t.Fatal("product IDs are not independent")
				}
				doJSONWithToken(t, x.router, x.admin, "POST", "/products/versions", gin.H{"product_id": 1, "version_code": "1.0.0", "release_method": 0})
				license := call(x, "POST", "/licenses", gin.H{"product_id": 1, "validity_hours": 24, "max_nodes": 1, "max_concurrent": 1})
				if license["id"] != float64(1) {
					t.Fatal("license IDs are not independent")
				}
				return gin.H{"product_id": 1, "device_code": "same-device", "version_code": "1.0.0", "license_key": license["license_key"]}
			}
			first, second := seed(a), seed(b)
			beat := func(x app, data gin.H) {
				t.Helper()
				doJSONWithToken(t, x.router, "", "POST", "/access/register", data)
				doJSONWithToken(t, x.router, "", "POST", "/access/heartbeat", data)
			}
			seats := func(x app) any { return call(x, "GET", "/monitor/online", nil)["total_online"] }
			beat(a, first)
			if seats(a) != float64(1) || seats(b) != float64(0) {
				t.Fatal("heartbeat leaked to another application")
			}
			beat(b, second)
			doJSONWithToken(t, a.router, a.admin, "POST", "/licenses/1/force-offline", nil)
			if seats(a) != float64(0) || seats(b) != float64(1) {
				t.Fatal("forced sign-out affected another application")
			}
			pool, _ := a.db.DB()
			if err := pool.Close(); err != nil {
				t.Fatal(err)
			}
			expectStatus(t, a.router, a.admin, "GET", "/readyz", nil, http.StatusServiceUnavailable)
			expectStatus(t, b.router, b.admin, "GET", "/readyz", nil, http.StatusOK)
			doJSONWithToken(t, b.router, "", "POST", "/access/heartbeat", second)
		})
	}
}

func TestInvalidSettingsRejectedBeforeMount(t *testing.T) {
	for _, option := range []string{"NEXUS_ACCESS_CONCURRENCY", "NEXUS_ADMIN_USERS_FILE", "NEXUS_OFFLINE_GRACE_SECONDS"} {
		t.Run(option, func(t *testing.T) {
			t.Setenv(option, "invalid")
			if _, err := ReadSettings(); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestMountRejectsPopulatedEngine(t *testing.T) {
	settings, err := ReadSettings()
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/existing", func(*gin.Context) {})
	if _, _, err := settings.Mount(router, mountDatabase(t), &global.Config{}); err == nil || len(router.Routes()) != 1 {
		t.Fatal("mount accepted an existing route without the authorization middleware")
	}
}
