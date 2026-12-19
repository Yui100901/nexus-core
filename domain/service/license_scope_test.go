package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestLicenseMutationScope(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "held")
	other := *f
	var err error
	other.license, err = f.licenseService.CreateLicense(f.ctx, CreateLicenseCommand{
		ProductID: f.product.ID, ValidityHours: 24, MaxNodes: 1, MaxConcurrent: 1,
	})
	requireSeatSuccess(t, err)
	// Hold exactly the lock taken by renewal before it opens a transaction.
	// A blocked heartbeat must not retain our fixture's only SQL connection.
	unlock, err := lockLicense(f.ctx, f.license.ID)
	requireSeatSuccess(t, err)
	release := sync.OnceFunc(unlock)
	defer release()
	if seatLifecycle.TryLock() {
		seatLifecycle.Unlock()
		t.Fatal("a cross-license cleanup could run under a license mutation")
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	read := make(chan struct{})
	signal := sync.OnceFunc(func() { close(read) })
	requireSeatSuccess(t, f.db.Callback().Query().After("gorm:query").Register("test:admission_lookup", func(tx *gorm.DB) {
		if tx.Statement.Table == "license" && tx.Statement.Context == ctx {
			signal()
		}
	}))
	done := make(chan error, 1)
	go func() {
		_, err := f.accessService.Heartbeat(ctx, "held", f.product.ID, "1.0.0", f.license.LicenseKey)
		done <- err
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat did not resolve its license")
	}
	// Complete all three operations on an unrelated license before releasing
	// the original slot. The timer is only a guard against a lock-order bug.
	independent := make(chan error, 1)
	go func() {
		_, err := other.enroll("independent")
		if err == nil {
			err = other.licenseService.RenewLicense(other.ctx, RenewLicenseCommand{ID: other.license.ID, ExtraHours: 1})
		}
		if err == nil {
			err = other.beat("independent")
		}
		independent <- err
	}()
	select {
	case err := <-independent:
		requireSeatSuccess(t, err)
	case <-time.After(5 * time.Second):
		release()
		<-independent
		t.Fatal("unrelated license waited for the held slot")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected heartbeat to wait for its own license until cancellation, got %v", err)
		}
	case <-time.After(5 * time.Second):
		release()
		<-done
		t.Fatal("cancelled heartbeat still waiting for its license")
	}
	other.checkSeats(t, 1)
	f.checkSeats(t, 0)
	release()
	requireSeatSuccess(t, f.beat("held"))
}

func TestHeartbeatReadsGrantAfterLicenseLookup(t *testing.T) {
	f := newFlowFixture(t, 2, 2, 24)
	f.register(t, "first")
	f.register(t, "second")
	requireSeatSuccess(t, f.beat("first"))
	// The ID lookup cannot be used as a grant. A downgrade completed while
	// resolving the ID must prevent this attempt from admitting a new seat.
	err := interleaveLicenseRead(t, f, func() error { return f.beat("second") }, func() error { return f.setConcurrency(1) })
	assertAppErrorKind(t, err, ErrorKindConflict)
	f.expectOnline(t, "first")
}

func TestConcurrentLicenseEnrollmentAndRenewal(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			f := newFlowFixture(t, 2, 2, 24)
			licenses, err := f.licenseService.BatchCreateLicenses(f.ctx, BatchCreateLicenseCommand{
				ProductID: f.product.ID, MaxNodes: 2, MaxConcurrent: 2, ValidityHours: 24,
				Count: 8,
			})
			requireSeatSuccess(t, err)

			// Reopen the fixture with the real file DSN and a larger pool.
			var file string
			requireSeatSuccess(t, f.db.Raw("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&file).Error)
			db, err := base.InitDatabaseSqlite(global.DBConnectConfig{DBPath: file})
			requireSeatSuccess(t, err)
			pool, err := db.DB()
			requireSeatSuccess(t, err)
			pool.SetMaxOpenConns(4)
			defer pool.Close()
			global.DB = db
			start := make(chan struct{})
			errs := make(chan error, len(licenses))
			for i, license := range licenses {
				go func() {
					<-start
					for _, code := range []string{"shared", fmt.Sprintf("device-%d", i)} {
						reg, err := f.accessService.Register(f.ctx, AccessCommand{
							ProductID: f.product.ID, DeviceCode: code, LicenseKey: license.LicenseKey,
							VersionCode: "1.0.0", RequestSession: true,
						})
						if err != nil {
							errs <- err
							return
						}
						if _, err := f.accessService.HeartbeatSession(f.ctx, code, f.product.ID, "1.0.0", reg.SessionToken); err != nil {
							errs <- err
							return
						}
					}
					errs <- f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{ID: license.ID, ExtraHours: 1})
				}()
			}
			close(start)
			for range licenses {
				if err := <-errs; err != nil {
					t.Error(err)
				}
			}
			var count int64
			requireSeatSuccess(t, db.Model(&model.Node{}).Count(&count).Error)
			if count != int64(len(licenses)+1) {
				t.Fatalf("nodes = %d, expected one shared identity plus %d distinct nodes", count, len(licenses))
			}
			requireSeatSuccess(t, db.Model(&model.License{}).Where("current_node_count = 2 AND validity_hours = 25").Count(&count).Error)
			if count != int64(len(licenses)) {
				t.Fatalf("only %d licenses bound and renewed", count)
			}
		})
	}
}
