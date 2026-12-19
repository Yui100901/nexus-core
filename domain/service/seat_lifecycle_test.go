package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func (f *flowFixture) beat(device string) error {
	_, err := f.accessService.Heartbeat(f.ctx, device, f.product.ID, "1.0.0", f.license.LicenseKey)
	return err
}

func requireSeatSuccess(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *flowFixture) checkSeats(t *testing.T, want int) {
	t.Helper()
	count := monitor.GlobalStat.GetConcurrentByLicenseForProduct(f.license.ID, f.product.ID)
	if count != want || monitor.GlobalStat.CountByLicense(f.license.ID) != want {
		t.Fatalf("online count = %d, want %d", count, want)
	}
}

func TestSeatConcurrentAdmissions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   int
		devices []string
		want    int
	}{
		{"last seat", 1, []string{"a", "b"}, 1},
		{"refresh while competing", 2, []string{"a", "a", "b", "c"}, 2},
		{"unlimited", 0, []string{"a", "b", "c"}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFlowFixture(t, len(tc.devices), tc.limit, 24)
			for _, d := range tc.devices {
				f.register(t, d)
			}
			if tc.limit == 2 {
				requireSeatSuccess(t, f.beat("a"))
			}

			start := make(chan struct{})
			results := make([]error, len(tc.devices))
			var ready, done sync.WaitGroup
			ready.Add(len(tc.devices))
			done.Add(len(tc.devices))
			for i, d := range tc.devices {
				go func() {
					defer done.Done()
					ready.Done()
					<-start
					results[i] = f.beat(d)
				}()
			}
			ready.Wait()
			close(start)
			done.Wait()

			online := map[string]bool{}
			for i, err := range results {
				if err != nil {
					if tc.limit == 2 && tc.devices[i] == "a" {
						t.Fatalf("refresh rejected: %v", err)
					}
					assertAppErrorKind(t, err, ErrorKindConflict)
					continue
				}
				online[tc.devices[i]] = true
			}
			if len(online) != tc.want || len(monitor.GlobalMonitor.GetOnlineNodes()) != tc.want {
				t.Fatalf("successful devices = %v, want %d", online, tc.want)
			}
			f.checkSeats(t, tc.want)
		})
	}
}

func TestSeatTimeoutHandoff(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	a := f.register(t, "a")
	f.register(t, "b")
	requireSeatSuccess(t, f.beat("a"))
	n := monitor.GlobalMonitor.GetOnlineNodes()[0]
	if a.HeartbeatInterval != 60 || n.Timeout != 120*time.Second || n.Remaining() <= 61*time.Second {
		t.Fatal("seat should tolerate a delayed heartbeat")
	}
	// No background loop runs in the fixture. Admission must still expire A.
	monitor.GlobalMonitor.HeartBeat(n.ID, -time.Second)
	requireSeatSuccess(t, f.beat("b"))
	assertAppErrorKind(t, f.beat("a"), ErrorKindConflict)
	f.checkSeats(t, 1)
}

func TestSeatFailedWriteAndRetry(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	f.register(t, "a")
	f.register(t, "b")
	fail := true
	requireSeatSuccess(t, f.db.Callback().Update().Before("gorm:update").Register("test:heartbeat", func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "node" {
			tx.AddError(errors.New("write failed"))
		}
	}))
	if f.beat("a") == nil || len(monitor.GlobalMonitor.GetOnlineNodes()) != 0 {
		t.Fatal("failed first heartbeat committed a seat")
	}
	f.checkSeats(t, 0)
	canceled, cancel := context.WithCancel(f.ctx)
	cancel()
	if _, err := f.accessService.Heartbeat(canceled, "a", f.product.ID, "1.0.0", f.license.LicenseKey); err == nil {
		t.Fatal("canceled request succeeded")
	}
	f.checkSeats(t, 0)
	fail = false
	requireSeatSuccess(t, f.beat("b"))
	original := monitor.GlobalMonitor.GetOnlineNodes()[0]
	fail = true
	if f.beat("b") == nil {
		t.Fatal("failed refresh reported success")
	}
	f.checkSeats(t, 1)
	if n := monitor.GlobalMonitor.GetOnlineNodes()[0]; n.ID != original.ID || n.ExpireTime() != original.ExpireTime() {
		t.Fatal("failed refresh changed deadline")
	}
	fail = false
	requireSeatSuccess(t, f.beat("b"))
	assertAppErrorKind(t, f.beat("a"), ErrorKindConflict)
	f.checkSeats(t, 1)
}

func TestSeatSummaryFailure(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	f := newFlowFixture(t, 2, 1, 24)
	a := f.register(t, "a")
	b := f.register(t, "b")
	first := true
	requireSeatSuccess(t, f.db.Callback().Query().Before("gorm:query").Register("test:summary", func(tx *gorm.DB) {
		if first && tx.Statement.Table == "control_command" {
			// Complete a new admission before the old optional query fails.
			first = false
			requireSeatSuccess(t, f.nodeService.UnbindByID(f.ctx, UnbindCommand{NodeID: a.NodeID, LicenseID: f.license.ID}))
			requireSeatSuccess(t, f.beat("b"))
			tx.AddError(errors.New("summary unavailable"))
		}
	}))
	result, err := f.accessService.Heartbeat(f.ctx, "a", f.product.ID, "1.0.0", f.license.LicenseKey)
	requireSeatSuccess(t, err)
	if !result.Online || result.PendingControl != nil {
		t.Fatal("summary failure must not reject a confirmed heartbeat")
	}
	f.checkSeats(t, 1)
	if !monitor.GlobalStat.HasOnlineNode(monitor.NewOnlineNodeKey(f.product.ID, b.NodeID, f.license.ID).Key()) {
		t.Fatal("late summary failure displaced the newly admitted node")
	}
}

func TestSeatUnbindRollbackAndRebind(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	a := f.register(t, "a")
	b := f.register(t, "b")
	requireSeatSuccess(t, f.beat("a"))

	other, err := f.licenseService.CreateLicense(f.ctx, CreateLicenseCommand{
		ProductID: f.product.ID, ValidityHours: 24, MaxNodes: 1, MaxConcurrent: 1,
	})
	requireSeatSuccess(t, err)
	_, err = f.accessService.Register(f.ctx, AccessCommand{
		DeviceCode: "a", ProductID: f.product.ID, LicenseKey: other.LicenseKey, VersionCode: "1.0.0",
	})
	requireSeatSuccess(t, err)
	_, err = f.accessService.Heartbeat(f.ctx, "a", f.product.ID, "1.0.0", other.LicenseKey)
	requireSeatSuccess(t, err)

	fail := true
	requireSeatSuccess(t, f.db.Callback().Update().Before("gorm:update").Register("test:rollback", func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "license" {
			tx.AddError(errors.New("rollback after binding update"))
		}
	}))
	cmd := UnbindCommand{NodeID: a.NodeID, LicenseID: f.license.ID}
	if f.nodeService.UnbindByID(f.ctx, cmd) == nil {
		t.Fatal("expected rollback")
	}
	f.checkSeats(t, 1)
	assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
	fail = false
	requireSeatSuccess(t, f.beat("a"))
	requireSeatSuccess(t, f.nodeService.UnbindByID(f.ctx, cmd))
	f.checkSeats(t, 0)
	requireSeatSuccess(t, f.beat("b"))
	requireSeatSuccess(t, f.nodeService.UnbindByID(f.ctx, cmd))
	f.checkSeats(t, 1)
	if monitor.GlobalStat.CountByLicense(other.ID) != 1 || len(monitor.GlobalMonitor.GetOnlineNodes()) != 2 {
		t.Fatal("unbinding one relation released an unrelated seat")
	}
	var stored model.License
	requireSeatSuccess(t, f.db.First(&stored, f.license.ID).Error)
	if stored.CurrentNodeCount != 1 {
		t.Fatalf("bound nodes = %d, want 1", stored.CurrentNodeCount)
	}
	requireSeatSuccess(t, f.nodeService.UnbindByID(f.ctx, UnbindCommand{NodeID: b.NodeID, LicenseID: f.license.ID}))
	f.checkSeats(t, 0)
	if f.beat("a") == nil {
		t.Fatal("old heartbeat reacquired a released seat")
	}
	f.register(t, "a")
	requireSeatSuccess(t, f.beat("a"))
	f.checkSeats(t, 1)
	requireSeatSuccess(t, f.licenseService.RemoveBindings(f.ctx, f.license.ID))
	f.checkSeats(t, 0)
	if monitor.GlobalStat.CountByLicense(other.ID) != 1 {
		t.Fatal("bulk unbind affected a different license")
	}
}

func TestSeatAdministrativeRelease(t *testing.T) {
	for _, op := range []string{"ban", "force offline", "delete node", "revoke", "delete license", "clean invalid"} {
		t.Run(op, func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			a := f.register(t, "a")
			requireSeatSuccess(t, f.beat("a"))
			cmd := UpdateNodeStatusCommand{NodeID: a.NodeID}
			switch op {
			case "ban":
				requireSeatSuccess(t, f.nodeService.BanNode(f.ctx, cmd))
			case "force offline":
				requireSeatSuccess(t, f.nodeService.ForceOfflineNode(f.ctx, cmd))
			case "delete node":
				requireSeatSuccess(t, f.nodeService.DeleteNode(f.ctx, a.NodeID))
			case "revoke":
				requireSeatSuccess(t, f.licenseService.RevokeLicense(f.ctx, f.license.ID))
			case "delete license":
				requireSeatSuccess(t, f.licenseService.DeleteLicense(f.ctx, f.license.ID))
			case "clean invalid":
				requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", time.Now().Add(-time.Hour)).Error)
				requireSeatSuccess(t, f.licenseService.CleanInvalidLicense(f.ctx))
			}
			if f.beat("a") == nil || len(monitor.GlobalMonitor.GetOnlineNodes()) != 0 {
				t.Fatal("administrative action left a live seat")
			}
			f.checkSeats(t, 0)
		})
	}
}
