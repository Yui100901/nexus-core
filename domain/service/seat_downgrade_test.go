package service

import (
	"slices"
	"testing"
	"time"

	"nexus-core/monitor"
	"nexus-core/persistence/base"
)

func (f *flowFixture) setConcurrency(limit int) error {
	return f.licenseService.UpdateLicense(f.ctx, UpdateLicenseCommand{ID: f.license.ID, MaxConcurrent: &limit})
}

func (f *flowFixture) expectOnline(t *testing.T, devices ...string) {
	t.Helper()
	summary, err := NewMonitorService().GetOnlineSummary(f.ctx)
	requireSeatSuccess(t, err)
	var got []string
	for _, node := range summary.Nodes {
		if node.LicenseID == f.license.ID {
			got = append(got, node.DeviceCode)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, devices) {
		t.Fatalf("online = %v, want %v", got, devices)
	}
}

func TestSeatDowngradePreservesContinuousHolders(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			f := newFlowFixture(t, 3, 3, 24)
			// Reverse the registration order. A refreshed first holder must
			// keep its seat even when it made the most recent heartbeat.
			c, err := f.accessService.Register(f.ctx, AccessCommand{
				ProductID: f.product.ID, LicenseKey: f.license.LicenseKey, DeviceCode: "c", VersionCode: "1.0.0", RequestSession: true,
			})
			requireSeatSuccess(t, err)
			beatC := func() error {
				_, err := f.accessService.HeartbeatSession(f.ctx, "c", f.product.ID, "1.0.0", c.SessionToken)
				return err
			}
			f.register(t, "b")
			a := f.register(t, "a")
			requireSeatSuccess(t, f.beat("a"))
			requireSeatSuccess(t, f.beat("b"))
			requireSeatSuccess(t, beatC())
			requireSeatSuccess(t, f.beat("a"))
			one := 1
			requireSeatSuccess(t, f.licenseService.UpdateLicense(f.ctx, UpdateLicenseCommand{ID: f.license.ID, MaxNodes: &one}))
			f.expectOnline(t, "a", "b", "c")
			requireSeatSuccess(t, f.setConcurrency(2))
			f.expectOnline(t, "a", "b")
			assertAppErrorKind(t, beatC(), ErrorKindConflict)
			requireSeatSuccess(t, f.beat("a"))
			requireSeatSuccess(t, f.beat("b"))
			requireSeatSuccess(t, f.setConcurrency(1))
			f.expectOnline(t, "a")
			assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
			requireSeatSuccess(t, f.beat("a"))
			info, err := f.licenseService.GetLicenseDataByID(f.ctx, f.license.ID)
			requireSeatSuccess(t, err)
			if info.CurrentNodeCount != 3 || !info.ExpiredAt.Equal(*a.ExpiredAt) {
				t.Fatal("downgrade changed bindings or expiry")
			}
			// Increasing the limit gives C another chance with its original
			// session, but no lease is restored until a successful heartbeat.
			requireSeatSuccess(t, f.setConcurrency(0))
			f.expectOnline(t, "a")
			requireSeatSuccess(t, beatC())
			if mode == "database" {
				seat := f.sharedSeat(t, "a")
				requireSeatSuccess(t, f.db.Model(&seat).UpdateColumn("seat_until_ns", time.Now().Add(-time.Second).UnixNano()).Error)
			} else {
				monitor.GlobalMonitor.HeartBeat(monitor.NewOnlineNodeKey(f.product.ID, a.NodeID, f.license.ID).Key(), -time.Second)
			}
			f.expectOnline(t, "c")
			requireSeatSuccess(t, f.beat("a"))
			requireSeatSuccess(t, beatC())
			requireSeatSuccess(t, f.setConcurrency(1))
			f.expectOnline(t, "c")
			assertAppErrorKind(t, f.beat("a"), ErrorKindConflict)
			requireSeatSuccess(t, beatC())
		})
	}
}

func TestSeatDowngradeRollbackAndConcurrentHeartbeat(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			f := newFlowFixture(t, 2, 2, 24)
			for _, d := range []string{"a", "b"} {
				f.register(t, d)
				requireSeatSuccess(t, f.beat(d))
			}
			requireSeatSuccess(t, f.db.Exec("CREATE TRIGGER fail_patch BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'audit failed'); END").Error)
			assertAppErrorKind(t, f.setConcurrency(1), ErrorKindInternal)
			requireSeatSuccess(t, f.db.Exec("DROP TRIGGER fail_patch").Error)
			f.expectOnline(t, "a", "b")
			requireSeatSuccess(t, f.beat("b"))
			requireSeatSuccess(t, f.beat("a"))

			// No ordering of a downgrade and a refresh may deny the survivor.
			start := make(chan struct{})
			a, b := make(chan error, 1), make(chan error, 1)
			go func() { <-start; a <- f.beat("a") }()
			go func() { <-start; b <- f.beat("b") }()
			close(start)
			patch := f.setConcurrency(1)
			first, second := <-a, <-b
			requireSeatSuccess(t, patch)
			requireSeatSuccess(t, first)
			if second != nil {
				assertAppErrorKind(t, second, ErrorKindConflict)
			}
			f.expectOnline(t, "a")
			assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
		})
	}
}

func TestSharedSeatDowngradeAfterUpgrade(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "database")
	f := newFlowFixture(t, 3, 0, 24)
	for _, code := range []string{"a", "b", "c"} {
		f.register(t, code)
	}
	requireSeatSuccess(t, f.beat("b"))
	requireSeatSuccess(t, f.beat("a"))
	// Simulate an existing SQLite file whose live leases predate the column.
	requireSeatSuccess(t, f.db.Exec("ALTER TABLE node_license_binding DROP COLUMN seat_started_ns").Error)
	base.AutoMigrate(f.db)
	requireSeatSuccess(t, f.beat("c"))
	requireSeatSuccess(t, f.beat("a"))
	requireSeatSuccess(t, f.setConcurrency(2))
	f.expectOnline(t, "a", "b")
	requireSeatSuccess(t, f.setConcurrency(1))
	f.expectOnline(t, "a")
}

func TestSharedSeatDowngradeRepairLegacyOverage(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "database")
	f := newFlowFixture(t, 3, 3, 24)
	for _, code := range []string{"a", "b", "c"} {
		f.register(t, code)
		requireSeatSuccess(t, f.beat(code))
	}
	// The previous server accepted a smaller quota without retiring leases.
	requireSeatSuccess(t, f.db.Exec("UPDATE license SET max_concurrent = 1 WHERE id = ?", f.license.ID).Error)
	requireSeatSuccess(t, f.db.Exec("ALTER TABLE node_license_binding DROP COLUMN seat_started_ns").Error)
	for range 2 {
		base.AutoMigrate(f.db)
		f.expectOnline(t, "a")
		requireSeatSuccess(t, f.beat("a"))
		assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
		assertAppErrorKind(t, f.beat("c"), ErrorKindConflict)
	}
	requireSeatSuccess(t, f.setConcurrency(3))
	requireSeatSuccess(t, f.beat("c"))
	f.expectOnline(t, "a", "c")
}
