package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"nexus-core/api"
	"nexus-core/global"
	"nexus-core/persistence/base"
)

func TestListenerLifecycle(t *testing.T) {
	for _, failure := range []bool{false, true} {
		name := "cancel"
		if failure {
			name = "listener-failure"
		}
		t.Run(name, func(t *testing.T) {
			cfg := &global.Config{}
			db, err := base.InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: filepath.Join(t.TempDir(), "app.db")})
			if err != nil {
				t.Fatal(err)
			}
			pool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			if err := base.Migrate(db); err != nil {
				t.Fatal(err)
			}
			engine := gin.New()
			settings, err := api.ReadSettings()
			if err != nil {
				t.Fatal(err)
			}
			rt, access, err := settings.Mount(engine, db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := &http.Server{Handler: engine}
			done := make(chan error, 1)
			go func() { done <- runListeners(ctx, server, listener, rt, access, cfg) }()
			dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
			socket, _, err := dialer.Dial("ws://"+listener.Addr().String()+"/access/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			if failure {
				if err := listener.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			select {
			case err := <-done:
				if (failure && !errors.Is(err, net.ErrClosed)) || (!failure && err != nil) {
					t.Fatalf("unexpected shutdown result %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown did not finish")
			}
			_ = socket.SetReadDeadline(time.Now().Add(time.Second))
			if _, _, err := socket.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseAbnormalClosure, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				t.Fatalf("upgraded connection still open: %v", err)
			}
			// runListeners borrows the connection. Only the caller closes it.
			if err := pool.Ping(); err != nil {
				t.Fatalf("database closed by listener: %v", err)
			}
		})
	}
}

func TestInvalidAPISettingsLeaveDatabaseUntouched(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("NEXUS_PRODUCTION", "false")
	t.Setenv("NEXUS_TRANSPORT", "local")
	t.Setenv("NEXUS_ACCESS_QUEUE_TIMEOUT_MS", "0")
	t.Setenv("NEXUS_LICENSE_HMAC_FILE", filepath.Join("data", "test-hmac.key"))
	err := run(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "NEXUS_ACCESS_QUEUE_TIMEOUT_MS") {
		t.Fatalf("unexpected preflight result %v", err)
	}
	if _, err := os.Stat("data"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed startup created database or key directory")
	}
}
