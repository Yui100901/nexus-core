package api

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"nexus-core/domain/service"

	"github.com/gin-gonic/gin"
)

type operations struct {
	gate *accessGate
	rt   *service.Runtime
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
	if o.rt.CheckReady(ctx) == nil && ctx.Err() == nil {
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
	if s, ok := o.rt.PoolStats(); ok {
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
