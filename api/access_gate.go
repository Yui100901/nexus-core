package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// One gate per access controller, shared by registration and heartbeat.
// Do not hold capacity while reading a request body or writing a response.
type accessGate struct {
	active, waiting chan struct{}
	wait            time.Duration
	timers          sync.Pool
	timing          *accessTiming
	stats           gateMetrics
}

func newAccessGate() *accessGate {
	// Reject typos during route setup, before accepting any requests.
	setting := func(name string, fallback, min, max int) int {
		raw, set := os.LookupEnv(name)
		if !set {
			return fallback
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < min || n > max {
			panic(fmt.Sprintf("%s must be an integer between %d and %d", name, min, max))
		}
		return n
	}
	g := &accessGate{
		active:  make(chan struct{}, setting("NEXUS_ACCESS_CONCURRENCY", 4, 1, 65536)),
		waiting: make(chan struct{}, setting("NEXUS_ACCESS_QUEUE_SIZE", 1024, 0, 65536)),
		wait:    time.Duration(setting("NEXUS_ACCESS_QUEUE_TIMEOUT_MS", 8000, 1, 60000)) * time.Millisecond,
	}
	if setting("NEXUS_ACCESS_TIMING", 0, 0, 1) == 1 {
		g.timing = newAccessTiming()
	}
	return g
}

func (g *accessGate) acquire(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case g.active <- struct{}{}:
		return true
	default:
	}
	select {
	case g.waiting <- struct{}{}:
		defer func() { <-g.waiting }()
	default:
		return false
	}
	// The queue only needs a deadline and the caller's cancellation signal.
	// Avoid adding/removing a child context for every contended handoff.
	deadline := time.Now().Add(g.wait)
	if parent, ok := ctx.Deadline(); ok && parent.Before(deadline) {
		deadline = parent
	}
	timer, _ := g.timers.Get().(*time.Timer)
	if timer == nil {
		timer = time.NewTimer(time.Until(deadline))
	} else {
		timer.Reset(time.Until(deadline))
	}
	defer func() {
		timer.Stop()
		// Go 1.23+ synchronous timers guarantee Reset cannot receive a
		// stale tick. Discard legacy buffered timers (asynctimerchan=1).
		if cap(timer.C) == 0 {
			g.timers.Put(timer)
		}
	}()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	case g.active <- struct{}{}:
		// A timeout or cancellation can race a slot becoming available.
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			<-g.active
			return false
		}
		return true
	}
}

func accessOverloaded() CommonResponse {
	retry := true
	return CommonResponse{
		Code: http.StatusServiceUnavailable, Message: "access queue busy", Reason: "service_overloaded", Retryable: &retry,
	}
}

func (g *accessGate) run(ctx context.Context, run func() (any, error)) (response CommonResponse) {
	if !g.acquire(ctx) {
		g.stats.rejected.Add(1)
		return accessOverloaded()
	}
	defer func() { <-g.active; g.stats.record(response.Code) }()
	result, err := run()
	if err != nil {
		return accessError(err)
	}
	return CommonResponse{Code: CodeOK, Message: "ok", Data: result}
}
