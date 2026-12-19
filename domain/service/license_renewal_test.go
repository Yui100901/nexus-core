package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// Pause after fetching a detached snapshot. The test DB has just one connection,
// so the callback must not run inside a transaction holding that connection.
func interleaveLicenseRead(t *testing.T, f *flowFixture, first, second func() error) error {
	t.Helper()
	var paused atomic.Bool
	read, resume := make(chan struct{}), make(chan struct{})
	err := f.db.Callback().Query().After("gorm:query").Register("test:pause_license_read", func(tx *gorm.DB) {
		if tx.Statement.Table == "license" && paused.CompareAndSwap(false, true) {
			close(read)
			select {
			case <-resume:
			case <-time.After(5 * time.Second):
				t.Error("concurrent operation blocked by first read")
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- first() }()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("missing license read")
	}
	err = second()
	close(resume)
	firstErr := <-done
	if err != nil {
		t.Fatalf("concurrent operation: %v", err)
	}
	return firstErr
}

func storedRenewalState(t *testing.T, f *flowFixture, hours, status, auditCount int) model.License {
	t.Helper()
	var row model.License
	if err := f.db.First(&row, f.license.ID).Error; err != nil {
		t.Fatal(err)
	}
	if row.ValidityHours != hours || row.Status != status {
		t.Fatalf("got hours=%d status=%d, want %d/%d", row.ValidityHours, row.Status, hours, status)
	}
	var logs []model.AuditLog
	if err := f.db.Where("resource_type = ? AND resource_id = ? AND action = ?", "license", row.ID, "renew").Order("id ASC").Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if len(logs) != auditCount {
		t.Fatalf("got %d renewal audits, want %d", len(logs), auditCount)
	}
	if auditCount > 0 {
		var last struct {
			ValidityHours int        `json:"validity_hours"`
			ExpiredAt     *time.Time `json:"expired_at"`
		}
		if err := json.Unmarshal(logs[len(logs)-1].Data, &last); err != nil {
			t.Fatal(err)
		}
		if last.ValidityHours != hours || (last.ExpiredAt == nil) != (row.ExpiredAt == nil) ||
			(last.ExpiredAt != nil && !last.ExpiredAt.Equal(*row.ExpiredAt)) {
			t.Fatal("renewal audit and stored state differ")
		}
	}
	return row
}

func TestConcurrentRenewalAccounting(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second RenewLicenseCommand
		hours, audits int
	}{
		{"independent", RenewLicenseCommand{ExtraHours: 24}, RenewLicenseCommand{ExtraHours: 24}, 72, 2},
		{"distinct_operations", RenewLicenseCommand{ExtraHours: 24, OperationID: "a"}, RenewLicenseCommand{ExtraHours: 24, OperationID: "b"}, 72, 2},
		{"increase_and_decrease", RenewLicenseCommand{ExtraHours: 24}, RenewLicenseCommand{ExtraHours: -6}, 42, 2},
		{"redelivery", RenewLicenseCommand{ExtraHours: 24, OperationID: "a"}, RenewLicenseCommand{ExtraHours: 24, OperationID: "a"}, 48, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			f.register(t, "device")
			tc.first.ID, tc.second.ID = f.license.ID, f.license.ID
			err := interleaveLicenseRead(t, f,
				func() error { return f.licenseService.RenewLicense(f.ctx, tc.first) },
				func() error { return f.licenseService.RenewLicense(f.ctx, tc.second) })
			if err != nil {
				t.Fatal(err)
			}
			row := storedRenewalState(t, f, tc.hours, int(entity.StatusActive), tc.audits)
			if row.ExpiredAt == nil || row.ActivatedAt == nil || row.ExpiredAt.Sub(*row.ActivatedAt) != time.Duration(tc.hours)*time.Hour {
				t.Fatalf("expected %d hours of actual validity", tc.hours)
			}
		})
	}
}

func TestRenewalRollbackAndRetry(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	cmd := RenewLicenseCommand{ID: f.license.ID, ExtraHours: 5, OperationID: "support-123"}
	var injected atomic.Bool
	if err := f.db.Callback().Create().Before("gorm:create").Register("test:fail_renewal_audit", func(tx *gorm.DB) {
		if tx.Statement.Table == "audit_log" && injected.CompareAndSwap(false, true) {
			tx.AddError(errors.New("injected audit write error"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	err := f.licenseService.RenewLicense(f.ctx, cmd)
	assertAppErrorKind(t, err, ErrorKindInternal)
	storedRenewalState(t, f, 24, int(entity.StatusInactive), 0)
	for i := 0; i < 2; i++ {
		if err := NewLicenseService().RenewLicense(f.ctx, cmd); err != nil {
			t.Fatal(err)
		}
	}
	row := storedRenewalState(t, f, 29, int(entity.StatusInactive), 1)
	if row.ActivatedAt != nil || row.ExpiredAt != nil {
		t.Fatal("renewal started an inactive license")
	}
	cmd.ExtraHours = 2
	assertAppErrorKind(t, f.licenseService.RenewLicense(f.ctx, cmd), ErrorKindConflict)
	storedRenewalState(t, f, 29, int(entity.StatusInactive), 1)
}

func TestRenewalAndRevokeOrdering(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "device")
	row := storedRenewalState(t, f, 24, int(entity.StatusActive), 0)
	renew := func() error {
		return f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{ID: row.ID, ExtraHours: 24, OperationID: "a"})
	}
	revoke := func() error { return f.licenseService.RevokeLicense(f.ctx, row.ID) }
	err := interleaveLicenseRead(t, f, renew, revoke)
	assertAppErrorKind(t, err, ErrorKindForbidden)
	revoked := storedRenewalState(t, f, 24, int(entity.StatusRevoked), 0)
	if !row.ExpiredAt.Equal(*revoked.ExpiredAt) {
		t.Fatal("revoked license expiry changed")
	}
	_, err = f.accessService.Register(f.ctx, AccessCommand{DeviceCode: "device", ProductID: f.product.ID, VersionCode: "1.0.0", LicenseKey: f.license.LicenseKey})
	assertAppErrorKind(t, err, ErrorKindConflict)
	_, err = f.accessService.Heartbeat(f.ctx, "device", f.product.ID, "1.0.0", f.license.LicenseKey)
	assertAppErrorKind(t, err, ErrorKindForbidden)
	active, err := f.licenseService.RestoreLicense(f.ctx, RestoreLicenseCommand{ID: row.ID})
	if err != nil || active.Status != int(entity.StatusActive) {
		t.Fatalf("restore active failed: %v", err)
	}
	for _, fn := range []func() error{renew, revoke, revoke} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}
	revoked = storedRenewalState(t, f, 48, int(entity.StatusRevoked), 1)
	if !revoked.ExpiredAt.Equal(row.ExpiredAt.Add(24 * time.Hour)) {
		t.Fatal("revoke lost committed renewal")
	}
}

func TestExpiryReadCannotUndoRevoke(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "device")
	if err := f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	err := interleaveLicenseRead(t, f, func() error {
		_, err := f.licenseService.GetLicenseDataByID(f.ctx, f.license.ID)
		return err
	}, func() error { return f.licenseService.RevokeLicense(f.ctx, f.license.ID) })
	if err != nil {
		t.Fatal(err)
	}
	storedRenewalState(t, f, 24, int(entity.StatusRevoked), 0)
	expired, err := f.licenseService.RestoreLicense(f.ctx, RestoreLicenseCommand{ID: f.license.ID})
	if err != nil || expired.Status != int(entity.StatusExpired) {
		t.Fatalf("restore expired failed: %v", err)
	}
	before := time.Now()
	if err := f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{ID: f.license.ID, ExtraHours: 4}); err != nil {
		t.Fatal(err)
	}
	row := storedRenewalState(t, f, 28, int(entity.StatusActive), 1)
	if row.ExpiredAt.Before(before.Add(4*time.Hour)) || row.ExpiredAt.After(time.Now().Add(4*time.Hour)) {
		t.Fatal("expired renewal not based on current time")
	}
}

func TestStaleRestoreCannotUndoLaterRevoke(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	if err := f.licenseService.RevokeLicense(f.ctx, f.license.ID); err != nil {
		t.Fatal(err)
	}
	restore := func() error {
		row, err := f.licenseService.RestoreLicense(f.ctx, RestoreLicenseCommand{ID: f.license.ID})
		if err == nil && row.Status != int(entity.StatusInactive) {
			return fmt.Errorf("restore inactive gave status %d", row.Status)
		}
		return err
	}
	err := interleaveLicenseRead(t, f, restore, func() error {
		if err := restore(); err != nil {
			return err
		}
		return f.licenseService.RevokeLicense(f.ctx, f.license.ID)
	})
	assertAppErrorKind(t, err, ErrorKindConflict)
	storedRenewalState(t, f, 24, int(entity.StatusRevoked), 0)
}

func TestRenewalMultipleConnections(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	sqlDB, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(4)
	start := make(chan struct{})
	const operations = 4
	errs := make(chan error, operations*2)
	for i := 0; i < operations*2; i++ {
		go func(index int) {
			<-start
			errs <- f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{
				ID: f.license.ID, ExtraHours: 2, OperationID: fmt.Sprintf("order-%d", index%operations),
			})
		}(i)
	}
	close(start)
	for i := 0; i < operations*2; i++ {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	storedRenewalState(t, f, 24+operations*2, int(entity.StatusInactive), operations)
}
