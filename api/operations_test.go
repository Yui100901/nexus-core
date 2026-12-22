package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nexus-core/domain/service"
	"nexus-core/global"

	"github.com/gin-gonic/gin"
)

func TestProductionReadinessAndMetrics(t *testing.T) {
	setupControlAPITest(t)
	router := defaultRoutes(t)
	for _, path := range []string{"/readyz", "/metrics"} {
		expectStatus(t, router, "", "GET", path, nil, 401)
		expectStatus(t, router, testAdminToken, "GET", path, nil, 200)
	}
	db, err := global.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("SELECT total_changes()").Scan(&n); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, router, testAdminToken, "GET", "/readyz", nil, 200)
	var after int
	if err = db.QueryRow("SELECT total_changes()").Scan(&after); err != nil || after != n {
		t.Fatal("probe changed database", err)
	}
	if _, err = db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, router, testAdminToken, "GET", "/readyz", nil, 503)
	expectStatus(t, router, "", "GET", "/health", nil, 200)
	if _, err = db.Exec("PRAGMA query_only=OFF"); err != nil {
		t.Fatal(err)
	}
	held, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err = (*service.Runtime)(nil).CheckReady(ctx); err == nil {
		t.Fatal("starved connection reported ready")
	}
	held.Close()
	expectStatus(t, router, testAdminToken, "GET", "/readyz", nil, 200)
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, router, testAdminToken, "GET", "/readyz", nil, 503)
}
func TestAccessCounters(t *testing.T) {
	t.Setenv("NEXUS_ACCESS_CONCURRENCY", "1")
	t.Setenv("NEXUS_ACCESS_QUEUE_SIZE", "0")
	gate := testAccessGate(t)
	ctx := context.Background()
	gate.run(ctx, func() (any, error) { return "secret-id", nil })
	gate.stats.record(403)
	gate.stats.record(500)
	if !gate.acquire(ctx) {
		t.Fatal("slot")
	}
	gate.run(ctx, func() (any, error) { t.Fatal("not admitted"); return nil, nil })
	<-gate.active
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	operations{gate: gate}.metrics(c)
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(body, "secret-id") {
		t.Fatal("invalid metrics")
	}
	for _, kind := range []string{"success", "denied", "overload", "error"} {
		if !strings.Contains(body, `nexus_access_total{result="`+kind+`"} 1`) {
			t.Error("missing result", kind)
		}
	}
}
