package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/api"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/base"

	"github.com/gin-gonic/gin"
)

func TestDemoSessionLostConfirmation(t *testing.T) {
	t.Setenv("NEXUS_ADMIN_TOKEN", "local-demo-test")
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	gin.SetMode(gin.TestMode)
	db, err := base.InitDatabaseSqlite(global.DBConnectConfig{DBPath: filepath.Join(t.TempDir(), "demo.db")})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	base.AutoMigrate(db)
	oldDB, oldStat, oldMonitor := global.DB, monitor.GlobalStat, monitor.GlobalMonitor
	defer func() { global.DB, monitor.GlobalStat, monitor.GlobalMonitor = oldDB, oldStat, oldMonitor }()
	global.DB = db
	monitor.GlobalStat = monitor.NewOnlineStat()
	monitor.GlobalMonitor = monitor.NewMonitor(monitor.GlobalStat)

	router := api.NewServer()
	api.NewProductController().RegisterRoutes(router)
	api.NewLicenseController().RegisterRoutes(router)
	api.NewAccessController().RegisterRoutes(router)
	server := httptest.NewServer(router)
	defer server.Close()
	httpClient := server.Client()
	transport := httpClient.Transport
	registered, beats := 0, 0
	httpClient.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		switch req.URL.Path {
		case "/access/register":
			registered++
		case "/access/heartbeat":
			beats++
			if beats == 1 && response.StatusCode == 200 {
				// The server already accepted and renewed this seat. Lose only its reply.
				_, _ = io.Copy(io.Discard, response.Body)
				response.Body.Close()
				return nil, io.ErrUnexpectedEOF
			}
		}
		return response, nil
	})
	c := client{baseURL: server.URL, http: httpClient}
	if err := c.run("test", "1.0.0", "test-device", 2, time.Millisecond, 1, 1, 24); err != nil {
		t.Fatal(err)
	}
	if registered != 1 || beats != 3 || len(monitor.GlobalStat.Snapshot()) != 1 {
		t.Fatalf("registrations=%d beats=%d seats=%d", registered, beats, len(monitor.GlobalStat.Snapshot()))
	}
}
