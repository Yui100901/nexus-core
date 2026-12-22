package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// The legacy API allows the default database to be assigned after routes
// are built. Mounted applications bind a fixed database instead.
type databaseSource func() *gorm.DB

type operations struct {
	gate     *accessGate
	database databaseSource
}

func (o operations) pool() *sql.DB {
	if db := o.database(); db != nil {
		pool, err := db.DB()
		if err == nil {
			return pool
		}
	}
	return nil
}

// A probe must not race changes to business data or depend on issued licenses.
// Even an empty installation has all of these tables. The no-op write acquires
// SQLite's writer lock and fails on a read-only connection. Never commit it.
func checkReady(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE license SET id = id WHERE 0"); err != nil {
		return err
	}
	var rows int
	err = tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT id FROM product) +
 EXISTS(SELECT id FROM node_license_binding) +
 EXISTS(SELECT product_id FROM access_application) +
 EXISTS(SELECT id FROM access_nonce)`).Scan(&rows)
	if err != nil {
		return err
	}
	return tx.Rollback()
}

// @Summary SQLite authorization readiness
// @Tags system
// @Produce json
// @Success 200 {object} api.CommonResponse
// @Failure 503 {object} api.CommonResponse
// @Router /readyz [get]
func (o operations) ready(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	if pool := o.pool(); pool != nil && checkReady(ctx, pool) == nil && ctx.Err() == nil {
		Success(c, gin.H{"status": "ready"})
		return
	}
	JSON(c, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "not ready", nil)
}

// Labels are fixed at compile time. Count inner results even for sealed HTTP 200
// replies and for operations that never use an HTTP response (WS and MQTT).
type gateMetrics struct {
	ok, denied, failed, rejected atomic.Uint64
}

func (m *gateMetrics) record(code int) {
	switch {
	case code == http.StatusOK:
		m.ok.Add(1)
	case code >= 400 && code < 500:
		m.denied.Add(1)
	default:
		m.failed.Add(1)
	}
}

// @Summary Prometheus access, SQLite and runtime metrics
// @Tags system
// @Produce plain
// @Success 200 {string} string
// @Router /metrics [get]
func (o operations) metrics(c *gin.Context) {
	g := o.gate
	var buf strings.Builder
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Fprintf(&buf, `# TYPE nexus_access_total counter
nexus_access_total{result="success"} %d
nexus_access_total{result="denied"} %d
nexus_access_total{result="error"} %d
nexus_access_total{result="overload"} %d
# TYPE nexus_access_active gauge
nexus_access_active %d
# TYPE nexus_access_waiting gauge
nexus_access_waiting %d
# TYPE nexus_access_queue_capacity gauge
nexus_access_queue_capacity %d
# TYPE nexus_go_heap_bytes gauge
nexus_go_heap_bytes %d
# TYPE nexus_go_goroutines gauge
nexus_go_goroutines %d
`, g.stats.ok.Load(), g.stats.denied.Load(), g.stats.failed.Load(), g.stats.rejected.Load(), len(g.active), len(g.waiting), cap(g.waiting), m.HeapAlloc, runtime.NumGoroutine())
	if pool := o.pool(); pool != nil {
		s := pool.Stats()
		fmt.Fprintf(&buf, `# TYPE nexus_db_in_use gauge
nexus_db_in_use %d
# TYPE nexus_db_wait_total counter
nexus_db_wait_total %d
# TYPE nexus_db_wait_seconds_total counter
nexus_db_wait_seconds_total %.9f
`, s.InUse, s.WaitCount, s.WaitDuration.Seconds())
	}
	c.Data(http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", []byte(buf.String()))
}
