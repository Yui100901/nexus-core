package api

import (
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAccessQueueRejectsBothRoutesAndRecovers(t *testing.T) {
	t.Setenv("NEXUS_ACCESS_CONCURRENCY", "1")
	t.Setenv("NEXUS_ACCESS_QUEUE_SIZE", "0")
	c := NewAccessController()
	router := gin.New()
	c.RegisterRoutes(router)
	if !c.gate.acquire(context.Background()) {
		t.Fatal("no initial slot")
	}
	for _, path := range []string{"/access/register", "/access/heartbeat"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"device_code":"n","license_key":"example","product_id":1,"version_code":"1"}`)))
		var body CommonResponse
		if json.Unmarshal(rec.Body.Bytes(), &body) != nil || rec.Code != 503 || rec.Header().Get("Retry-After") != "1" || body.Code != 503 || body.Reason != "service_overloaded" || body.Retryable == nil || !*body.Retryable || body.Data != nil {
			t.Fatalf("%s unexpected response %d %s", path, rec.Code, rec.Body.String())
		}
	}
	// Management bypasses the access queue and still performs validation.
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/node-bindings/session", nil))
	if w.Code != 400 {
		t.Fatalf("management status %d", w.Code)
	}
	<-c.gate.active
	checkGateRecovery(t, c.gate)
}

func checkGateRecovery(t *testing.T, g *accessGate) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	g.serve(c, func() (any, error) { return "recovered", nil })
	if w.Code != 200 || !strings.Contains(w.Body.String(), "recovered") || len(g.active)+len(g.waiting) != 0 {
		t.Fatal("gate did not recover")
	}
}

func TestAccessQueueWaitAndCancel(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		g := &accessGate{active: make(chan struct{}, 1), waiting: make(chan struct{}, 1), wait: 3 * time.Second}
		g.active <- struct{}{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan bool, 1)
		go func() { done <- g.acquire(ctx) }()
		deadline := time.Now().Add(time.Second)
		for len(g.waiting) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("never queued")
			}
			time.Sleep(time.Millisecond)
		}
		if g.acquire(context.Background()) {
			t.Fatal("queue overflow")
		}
		if cancelled {
			cancel()
		} else {
			<-g.active
		}
		select {
		case got := <-done:
			if got == cancelled || len(g.waiting) != 0 {
				t.Fatal("incorrect queue handoff")
			}
		case <-time.After(time.Second):
			t.Fatal("queued request did not wake up")
		}
		<-g.active
		checkGateRecovery(t, g)
	}
}

func TestAccessQueueDeadlineAndPanicRelease(t *testing.T) {
	t.Setenv("NEXUS_ACCESS_CONCURRENCY", "1")
	t.Setenv("NEXUS_ACCESS_QUEUE_TIMEOUT_MS", "5")
	g := newAccessGate()
	g.active <- struct{}{}
	if g.acquire(context.Background()) || len(g.waiting) > 0 {
		t.Fatal("queue timeout leaked a slot")
	}
	<-g.active
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("handler not run")
			}
		}()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		g.serve(c, func() (any, error) { panic("failure") })
	}()
	checkGateRecovery(t, g)
}

func TestAccessQueueRejectsInvalidConfig(t *testing.T) {
	for name, value := range map[string]string{"NEXUS_ACCESS_CONCURRENCY": "0", "NEXUS_ACCESS_QUEUE_SIZE": "65537", "NEXUS_ACCESS_QUEUE_TIMEOUT_MS": "bad"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			defer func() {
				if recover() == nil {
					t.Fatal("invalid setting accepted")
				}
			}()
			newAccessGate()
		})
	}
}
