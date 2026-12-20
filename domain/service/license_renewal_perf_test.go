package service

import (
	"strconv"
	"strings"
	"testing"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Measure a new idempotent operation on an active license. Include the
// versioned write, operation record and audit entry in every iteration.
func BenchmarkLicenseRenewal(b *testing.B) {
	f := newFlowFixture(b, 1, 1, 24)
	f.db.Logger = logger.Default.LogMode(logger.Silent)
	for _, pragma := range []string{"PRAGMA journal_mode = WAL", "PRAGMA synchronous = FULL"} {
		if err := f.db.Exec(pragma).Error; err != nil {
			b.Fatal(err)
		}
	}
	registerHeartbeatSession(b, f, "bench")
	var reads int
	if err := f.db.Callback().Query().After("gorm:query").Register("bench:renewal_reads", func(*gorm.DB) { reads++ }); err != nil {
		b.Fatal(err)
	}
	cmd := RenewLicenseCommand{ID: f.license.ID, ExtraHours: 1}
	op := 0
	b.ReportAllocs()
	for b.Loop() {
		cmd.OperationID = strconv.Itoa(op)
		op++
		if err := f.licenseService.RenewLicense(f.ctx, cmd); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(reads)/float64(b.N), "selects/op")
}

func TestRenewalQueryPlan(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "registered")
	var reads int
	var sql string
	var args []any
	requireSeatSuccess(t, f.db.Callback().Query().After("gorm:query").Register("test:renewal_read", func(tx *gorm.DB) {
		reads++
		sql = tx.Statement.SQL.String()
		args = append([]any(nil), tx.Statement.Vars...)
	}))
	cmd := RenewLicenseCommand{ID: f.license.ID, OperationID: "invoice", ExtraHours: 1}
	for _, op := range []string{"invoice", "INVOICE", ""} {
		reads = 0
		cmd.OperationID = op
		requireSeatSuccess(t, f.licenseService.RenewLicense(f.ctx, cmd))
		if reads != 1 {
			t.Fatalf("operation %q used %d reads, want one", op, reads)
		}
		if strings.Contains(sql, "license_key") || strings.Contains(sql, "*") {
			t.Fatalf("renewal loaded unnecessary fields: %s", sql)
		}
		if op == "" {
			if strings.Contains(sql, "license_renewal") {
				t.Fatalf("unexpected operation lookup: %s", sql)
			}
			continue
		}
		var plan []struct{ Detail string }
		requireSeatSuccess(t, f.db.Raw("EXPLAIN QUERY PLAN "+sql, args...).Scan(&plan).Error)
		var indexed bool
		for _, step := range plan {
			if strings.HasPrefix(step.Detail, "SCAN ") {
				t.Fatalf("renewal scanned a table: %+v", plan)
			}
			if strings.Contains(step.Detail, "license_id=? AND operation_id=?") {
				indexed = true
			}
		}
		if !indexed {
			t.Fatalf("missing compound operation key lookup: %+v", plan)
		}
	}
	storedRenewalState(t, f, 26, int(entity.StatusActive), 2)
}

func TestRenewalReplayRequiresLiveLicense(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	cmd := RenewLicenseCommand{ID: f.license.ID, OperationID: "invoice", ExtraHours: 2}
	renew := func() error { return f.licenseService.RenewLicense(f.ctx, cmd) }
	requireSeatSuccess(t, renew())
	requireSeatSuccess(t, f.licenseService.RevokeLicense(f.ctx, cmd.ID))
	assertAppErrorKind(t, renew(), ErrorKindForbidden)
	storedRenewalState(t, f, 26, int(entity.StatusRevoked), 1)
	requireSeatSuccess(t, f.db.Delete(&model.License{}, cmd.ID).Error)
	assertAppErrorKind(t, renew(), ErrorKindNotFound)
}

func TestRenewalOnlyWritesStatusOnTransition(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "registered")
	requireSeatSuccess(t, f.db.Exec(`CREATE TRIGGER reject_redundant_status
		BEFORE UPDATE OF status ON license WHEN OLD.status = NEW.status
		BEGIN SELECT RAISE(ABORT, 'redundant status write'); END`).Error)
	row := storedRenewalState(t, f, 24, int(entity.StatusActive), 0)
	for i, step := range []struct {
		extra, total int
		status       entity.LicenseStatus
	}{
		{1, 25, entity.StatusActive},
		{-26, 0, entity.StatusExpired},
		{12, 12, entity.StatusActive},
	} {
		requireSeatSuccess(t, f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{
			ID: f.license.ID, OperationID: strconv.Itoa(i), ExtraHours: step.extra,
		}))
		got := storedRenewalState(t, f, step.total, int(step.status), i+1)
		if got.LifecycleVersion != row.LifecycleVersion+1 {
			t.Fatalf("version %d after renewal, want %d", got.LifecycleVersion, row.LifecycleVersion+1)
		}
		row = got
	}
}
