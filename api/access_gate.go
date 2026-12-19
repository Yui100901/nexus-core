package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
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

func (g *accessGate) serve(c *gin.Context, run func() (any, error)) {
	if !g.acquire(c.Request.Context()) {
		retry := true
		c.Header("Retry-After", "1")
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, CommonResponse{
			Code: http.StatusServiceUnavailable, Message: "access queue busy", Reason: "service_overloaded", Retryable: &retry,
		})
		return
	}
	result, err := func() (any, error) {
		defer func() { <-g.active }()
		return run()
	}()
	if err != nil {
		accessFailure(c, err)
		return
	}
	Success(c, result)
}
