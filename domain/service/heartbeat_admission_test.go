package service

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func registerHeartbeatSession(t testing.TB, f *flowFixture, code string) *RegisterResult {
	t.Helper()
	reg, err := f.accessService.Register(f.ctx, AccessCommand{
		DeviceCode: code, ProductID: f.product.ID, LicenseKey: f.license.LicenseKey, VersionCode: "1.0.0", RequestSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// Measures business admission and durable session refresh only. Message
// encryption, signatures and replay claims execute before this entry point.
func BenchmarkHeartbeatAdmission(b *testing.B) {
	for _, size := range []int{1, 10000} {
		b.Run(fmt.Sprintf("bindings=%d", size), func(b *testing.B) { benchmarkAdmission(b, size) })
	}
}

func benchmarkAdmission(b *testing.B, size int) {
	b.Setenv("NEXUS_SEAT_MODE", "memory")
	b.Setenv("NEXUS_CONTROL_ENABLED", "false")
	f := newFlowFixture(b, 1, 1, 24)
	f.db.Logger = logger.Default.LogMode(logger.Silent)
	// Seed earlier rows for the same product. Only the final binding belongs
	// to the actual client, so a product-index scan has to visit every row.
	if size > 1 {
		err := f.db.Exec(`WITH RECURSIVE seed(i) AS (
			SELECT 2 UNION ALL SELECT i+1 FROM seed WHERE i < ?
		) INSERT INTO node_license_binding (
			node_id, license_id, product_id, created_at, updated_at, status, session_token_hash, session_expires_ns
		) SELECT i, i, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, ?, printf('%064x',i), ? FROM seed`,
			size, f.product.ID, entity.BindingStatusBound, time.Now().Add(time.Hour).UnixNano()).Error
		if err != nil {
			b.Fatal(err)
		}
	}
	token := registerHeartbeatSession(b, f, "bench").SessionToken
	beat := func() {
		if _, err := f.accessService.HeartbeatSession(f.ctx, "bench", f.product.ID, "1.0.0", token); err != nil {
			b.Fatal(err)
		}
	}
	beat()
	var reads int
	if err := f.db.Callback().Query().After("gorm:query").Register("bench:queries", func(*gorm.DB) { reads++ }); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		beat()
	}
	b.ReportMetric(float64(reads)/float64(b.N), "selects/op")
}

func TestHeartbeatAdmissionQueryPlan(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "memory")
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	f := newFlowFixture(t, 1, 1, 24)
	reg := registerHeartbeatSession(t, f, "registered")
	type query struct {
		sql  string
		args []any
	}
	var reads []query
	requireSeatSuccess(t, f.db.Callback().Query().After("gorm:query").Register("test:admission_queries", func(tx *gorm.DB) {
		reads = append(reads, query{tx.Statement.SQL.String(), append([]any(nil), tx.Statement.Vars...)})
	}))
	_, err := f.accessService.HeartbeatSession(f.ctx, "registered", f.product.ID, "1.0.0", reg.SessionToken)
	requireSeatSuccess(t, err)
	if len(reads) != 2 {
		t.Fatalf("heartbeat executed %d reads, want 2", len(reads))
	}
	var details []string
	for _, q := range reads {
		var plan []struct{ Detail string }
		requireSeatSuccess(t, f.db.Raw("EXPLAIN QUERY PLAN "+q.sql, q.args...).Scan(&plan).Error)
		for _, step := range plan {
			details = append(details, step.Detail)
		}
	}
	plan := strings.Join(details, "\n")
	for _, index := range []string{"idx_node_license_binding_session_token_hash", "idx_node_device_code", "idx_node_license ("} {
		if !strings.Contains(plan, index) {
			t.Fatalf("missing %s in plan:\n%s", index, plan)
		}
	}
}

func TestHeartbeatAdmissionDetachedSession(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			f := newFlowFixture(t, 1, 1, 24)
			reg := registerHeartbeatSession(t, f, "a")
			// Force logout after the detached ID lookup, before the license slot.
			// The first read must not itself authorize the heartbeat.
			revoked := false
			requireSeatSuccess(t, f.db.Callback().Query().After("gorm:query").Register("test:logout", func(tx *gorm.DB) {
				if !revoked && tx.Statement.Table == "product" {
					revoked = true
					requireSeatSuccess(t, f.licenseService.ForceOfflineLicense(f.ctx, f.license.ID))
				}
			}))
			_, err := f.accessService.HeartbeatSession(f.ctx, "a", f.product.ID, "1.0.0", reg.SessionToken)
			var app *AppError
			if !revoked || !errors.As(err, &app) || app.Reason != "session_invalid" {
				t.Fatalf("stale token: %v", err)
			}
			summary, err := NewMonitorService().GetOnlineSummary(f.ctx)
			requireSeatSuccess(t, err)
			if summary.TotalOnline != 0 {
				t.Fatal("stale session acquired a seat")
			}
		})
	}
}

func TestHeartbeatAdmissionSoftDeletes(t *testing.T) {
	for _, tc := range []struct {
		row    any
		reason string
	}{
		{&model.License{}, "license_invalid"},
		{&model.Node{}, "node_not_found"},
		{&model.NodeLicenseBinding{}, "binding_missing"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			reg := registerHeartbeatSession(t, f, "a")
			requireSeatSuccess(t, f.db.Where("id = ?", 1).Delete(tc.row).Error)
			check := func(err error, want string) {
				t.Helper()
				var app *AppError
				if !errors.As(err, &app) || app.Reason != want {
					t.Fatalf("want %s got %v", want, err)
				}
			}
			_, err := f.accessService.Heartbeat(f.ctx, "a", f.product.ID, "1.0.0", f.license.LicenseKey)
			check(err, tc.reason)
			_, err = f.accessService.HeartbeatSession(f.ctx, "a", f.product.ID, "1.0.0", reg.SessionToken)
			check(err, "session_invalid")
			f.checkSeats(t, 0)
		})
	}
}
