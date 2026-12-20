package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"
)

// One gate per access controller, shared by registration and heartbeat.
// Do not hold capacity while reading a request body or writing a response.
type accessGate struct {
	active, waiting chan struct{}
	wait            time.Duration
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
	return &accessGate{
		active:  make(chan struct{}, setting("NEXUS_ACCESS_CONCURRENCY", 4, 1, 65536)),
		waiting: make(chan struct{}, setting("NEXUS_ACCESS_QUEUE_SIZE", 1024, 0, 65536)),
		wait:    time.Duration(setting("NEXUS_ACCESS_QUEUE_TIMEOUT_MS", 8000, 1, 60000)) * time.Millisecond,
	}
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
	wait, cancel := context.WithTimeout(ctx, g.wait)
	defer cancel()
	select {
	case <-wait.Done():
		return false
	case g.active <- struct{}{}:
		if wait.Err() != nil {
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

func (g *accessGate) run(ctx context.Context, run func() (any, error)) CommonResponse {
	if !g.acquire(ctx) {
		return accessOverloaded()
	}
	defer func() { <-g.active }()
	result, err := run()
	if err != nil {
		return accessError(err)
	}
	return CommonResponse{Code: CodeOK, Message: "ok", Data: result}
}
