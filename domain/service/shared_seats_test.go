package service

import (
	"errors"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestSharedSeatMode(t *testing.T) {
	for _, mode := range []string{"", "memory", "database", "databsae"} {
		t.Setenv("NEXUS_SEAT_MODE", mode)
		if (global.ValidateSeatMode() != nil) != (mode == "databsae") || global.DatabaseSeatsEnabled() != (mode == "database") {
			t.Fatalf("incorrect validation for %q", mode)
		}
	}
}

func newSharedFixture(t *testing.T) *flowFixture {
	t.Helper()
	t.Setenv("NEXUS_SEAT_MODE", "database")
	f := newFlowFixture(t, 2, 1, 24)
	f.register(t, "a")
	f.register(t, "b")
	return f
}

func (f *flowFixture) sharedSeat(t *testing.T, code string) model.NodeLicenseBinding {
	t.Helper()
	var binding model.NodeLicenseBinding
	requireSeatSuccess(t, f.db.Where("node_id = (?) AND license_id = ?",
		f.db.Model(&model.Node{}).Select("id").Where("device_code = ?", code), f.license.ID).Take(&binding).Error)
	return binding
}

func (f *flowFixture) checkSharedSeat(t *testing.T, code string) {
	t.Helper()
	s, err := NewMonitorService().GetOnlineSummary(f.ctx)
	requireSeatSuccess(t, err)
	if len(monitor.GlobalMonitor.GetOnlineNodes()) != 0 {
		t.Fatal("shared seat published to the local monitor")
	}
	if code == "" {
		if s.TotalOnline != 0 || len(s.Nodes)+len(s.ByProduct)+len(s.ByLicense) != 0 {
			t.Fatalf("expected an empty summary, got %+v", s)
		}
	} else if s.TotalOnline != 1 || len(s.Nodes) != 1 || s.Nodes[0].DeviceCode != code ||
		len(s.ByLicense) != 1 || s.ByLicense[0].Count != 1 || len(s.ByProduct) != 1 || s.ByProduct[0].Count != 1 {
		t.Fatalf("expected one seat held by %s, got %+v", code, s)
	}
}

func TestSharedSeatInvalidation(t *testing.T) {
	for _, action := range []string{"unbind", "clear", "ban", "force offline", "license force offline", "rename device", "delete node", "revoke", "delete license", "disable product"} {
		t.Run(action, func(t *testing.T) {
			f := newSharedFixture(t)
			requireSeatSuccess(t, f.beat("a"))
			stale := f.sharedSeat(t, "a")
			initial, err := GetLicenseEntityByID(f.ctx, f.db, f.license.ID)
			requireSeatSuccess(t, err)
			node := UpdateNodeStatusCommand{NodeID: stale.NodeID}
			switch action {
			case "unbind":
				requireSeatSuccess(t, f.nodeService.UnbindByID(f.ctx, UnbindCommand{NodeID: stale.NodeID, LicenseID: stale.LicenseID}))
				f.register(t, "a")
			case "clear":
				requireSeatSuccess(t, f.licenseService.RemoveBindings(f.ctx, stale.LicenseID))
				f.register(t, "a")
				f.register(t, "b")
			case "ban":
				requireSeatSuccess(t, f.nodeService.BanNode(f.ctx, node))
				requireSeatSuccess(t, f.nodeService.UnbanNode(f.ctx, node))
			case "force offline":
				requireSeatSuccess(t, f.nodeService.ForceOfflineNode(f.ctx, node))
				f.register(t, "a")
			case "license force offline":
				requireSeatSuccess(t, f.licenseService.ForceOfflineLicense(f.ctx, stale.LicenseID))
				f.register(t, "a")
				f.register(t, "b")
			case "rename device":
				replacement := "new-code"
				_, err := f.nodeService.UpdateNode(f.ctx, UpdateNodeCommand{ID: stale.NodeID, DeviceCode: &replacement})
				requireSeatSuccess(t, err)
			case "delete node":
				requireSeatSuccess(t, f.nodeService.DeleteNode(f.ctx, stale.NodeID))
			case "revoke":
				requireSeatSuccess(t, f.licenseService.RevokeLicense(f.ctx, stale.LicenseID))
				_, err := f.licenseService.RestoreLicense(f.ctx, RestoreLicenseCommand{ID: stale.LicenseID})
				requireSeatSuccess(t, err)
			case "delete license":
				requireSeatSuccess(t, f.licenseService.DeleteLicense(f.ctx, stale.LicenseID))
			case "disable product":
				f.setProductStatus(t, entity.ProductStatusDisabled)
				f.setProductStatus(t, entity.ProductStatusEnabled)
			}
			f.checkSharedSeat(t, "")
			// Resume a preflight paused before the other instance committed.
			err = f.licenseService.rt.commitSharedHeartbeat(f.db, initial, &stale, "", func(*gorm.DB) error {
				t.Fatal("stale heartbeat reached node write")
				return nil
			})
			assertAppErrorKind(t, err, ErrorKindConflict)
			if action != "delete license" {
				requireSeatSuccess(t, f.beat("b"))
				f.checkSharedSeat(t, "b")
			}
		})
	}
}

func TestSharedSeatFailureAndTimeout(t *testing.T) {
	f := newSharedFixture(t)
	failNode := "CREATE TRIGGER fail_beat BEFORE UPDATE OF last_seen_at ON node BEGIN SELECT RAISE(ABORT,'write failed'); END"
	requireSeatSuccess(t, f.db.Exec(failNode).Error)
	assertAppErrorKind(t, f.beat("a"), ErrorKindInternal)
	f.checkSharedSeat(t, "")
	requireSeatSuccess(t, f.db.Exec("DROP TRIGGER fail_beat").Error)
	earliest := time.Now().Add(seatTimeout)
	requireSeatSuccess(t, f.beat("a"))
	original := f.sharedSeat(t, "a")
	if original.SeatUntilNS < earliest.UnixNano() || original.SeatUntilNS > time.Now().Add(seatTimeout).UnixNano() {
		t.Fatal("incorrect lease deadline")
	}
	requireSeatSuccess(t, f.db.Exec(failNode).Error)
	assertAppErrorKind(t, f.beat("a"), ErrorKindInternal)
	requireSeatSuccess(t, f.db.Exec("DROP TRIGGER fail_beat").Error)
	requireSeatSuccess(t, f.db.Exec("CREATE TRIGGER fail_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'write failed'); END").Error)
	if f.licenseService.RevokeLicense(f.ctx, f.license.ID) == nil {
		t.Fatal("revoke should roll back")
	}
	requireSeatSuccess(t, f.db.Exec("DROP TRIGGER fail_audit").Error)
	if f.sharedSeat(t, "a").SeatUntilNS != original.SeatUntilNS {
		t.Fatal("rollback changed the lease")
	}
	f.checkSharedSeat(t, "a")
	assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)

	requireSeatSuccess(t, f.db.Exec("ALTER TABLE node_license_binding RENAME TO unavailable").Error)
	assertAppErrorKind(t, f.beat("b"), ErrorKindInternal)
	if _, err := NewMonitorService().GetOnlineSummary(f.ctx); err == nil {
		t.Fatal("storage outage returned an empty local snapshot")
	}
	requireSeatSuccess(t, f.db.Exec("ALTER TABLE unavailable RENAME TO node_license_binding").Error)
	f.checkSharedSeat(t, "a")
	requireSeatSuccess(t, f.db.Model(&original).UpdateColumn("seat_until_ns", time.Now().Add(-time.Second).UnixNano()).Error)
	f.checkSharedSeat(t, "")
	requireSeatSuccess(t, f.beat("b"))
	f.checkSharedSeat(t, "b")
}

func TestSharedSeatRenewal(t *testing.T) {
	f := newSharedFixture(t)
	renew := func(hours int) {
		t.Helper()
		requireSeatSuccess(t, f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{ID: f.license.ID, ExtraHours: hours}))
	}
	requireSeatSuccess(t, f.beat("a"))
	original := f.sharedSeat(t, "a")
	renew(1)
	if f.sharedSeat(t, "a").SeatUntilNS != original.SeatUntilNS {
		t.Fatal("renewal changed the idle timeout")
	}
	assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
	renew(-26)
	f.checkSharedSeat(t, "")
	if f.sharedSeat(t, "a").SeatUntilNS != 0 {
		t.Fatal("shortening past the deadline retained an old lease")
	}
	renew(1)
	requireSeatSuccess(t, f.beat("b"))
	requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", time.Now().Add(-time.Second)).Error)
	f.checkSharedSeat(t, "")
	assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
	renew(1)
	f.checkSharedSeat(t, "")
	requireSeatSuccess(t, f.beat("a"))
	f.checkSharedSeat(t, "a")
}

func (f *flowFixture) sharedSession(t *testing.T, previous string) string {
	t.Helper()
	result, err := f.accessService.Register(f.ctx, AccessCommand{
		DeviceCode: "a", LicenseKey: f.license.LicenseKey, ProductID: f.product.ID,
		VersionCode: "1.0.0", RequestSession: true, PreviousSession: previous,
	})
	requireSeatSuccess(t, err)
	return result.SessionToken
}

func TestSharedHeartbeatSingleBindingWrite(t *testing.T) {
	f := newSharedFixture(t)
	token := f.sharedSession(t, "")
	beat := func() (*HeartbeatResult, error) {
		return f.accessService.HeartbeatSession(f.ctx, "a", f.product.ID, "1.0.0", token)
	}
	// Count actual writes, including UPDATE ... RETURNING, independently of
	// the driver's choice of ExecContext or QueryContext.
	requireSeatSuccess(t, f.db.Exec("CREATE TABLE binding_writes (id INTEGER)").Error)
	requireSeatSuccess(t, f.db.Exec(`CREATE TRIGGER count_updates AFTER UPDATE ON node_license_binding
		BEGIN INSERT INTO binding_writes VALUES (NEW.id); END`).Error)
	var firstStart int64
	for i := 1; i <= 2; i++ {
		earliest := time.Now().Add(sessionIdleTimeout).UnixNano()
		result, err := beat()
		requireSeatSuccess(t, err)
		row := f.sharedSeat(t, "a")
		if result.SessionExpiresAt == nil || result.SessionExpiresAt.UnixNano() != row.SessionExpiresNS ||
			row.SessionExpiresNS < earliest || row.SessionExpiresNS > time.Now().Add(sessionIdleTimeout).UnixNano() {
			t.Fatal("response and durable session deadline must agree")
		}
		if i == 1 {
			firstStart = row.SeatStartedNS
		}
		if firstStart == 0 || row.SeatStartedNS != firstStart || row.SeatUntilNS <= time.Now().UnixNano() {
			t.Fatal("refresh did not preserve the original seat")
		}
		var writes int64
		requireSeatSuccess(t, f.db.Table("binding_writes").Count(&writes).Error)
		if writes != int64(i) {
			t.Fatalf("got %d binding writes for %d heartbeats", writes, i)
		}
	}
	original := f.sharedSeat(t, "a")
	requireSeatSuccess(t, f.db.Exec(`CREATE TRIGGER reject_node BEFORE UPDATE OF last_seen_at ON node
		BEGIN SELECT RAISE(ABORT,'write failed'); END`).Error)
	_, err := beat()
	assertAppErrorKind(t, err, ErrorKindInternal)
	row := f.sharedSeat(t, "a")
	if row.SessionExpiresNS != original.SessionExpiresNS || row.SeatUntilNS != original.SeatUntilNS {
		t.Fatal("node write failure committed session or lease")
	}
	requireSeatSuccess(t, f.db.Exec("DROP TRIGGER reject_node").Error)
	requireSeatSuccess(t, f.beat("a"))
	if f.sharedSeat(t, "a").SessionExpiresNS != original.SessionExpiresNS {
		t.Fatal("key-only heartbeat extended a bearer")
	}
}

func TestSharedHeartbeatSessionRace(t *testing.T) {
	for _, change := range []string{"rotate", "expire", "revoke", "advance"} {
		t.Run(change, func(t *testing.T) {
			f := newSharedFixture(t)
			token := f.sharedSession(t, "")
			grant, err := GetLicenseEntityByID(f.ctx, f.db, f.license.ID)
			requireSeatSuccess(t, err)
			stale := f.sharedSeat(t, "a")
			// Another instance changes this binding after preflight but before
			// admission. Only revocation also changes the enrollment epoch.
			switch change {
			case "rotate":
				f.sharedSession(t, token)
			case "expire":
				requireSeatSuccess(t, f.db.Model(&model.NodeLicenseBinding{}).Where("id = ?", stale.ID).UpdateColumn("session_expires_ns", time.Now().Add(-time.Second).UnixNano()).Error)
			case "revoke":
				requireSeatSuccess(t, f.accessService.RevokeSession(f.ctx, stale.NodeID, stale.LicenseID))
			case "advance":
				requireSeatSuccess(t, f.db.Model(&model.NodeLicenseBinding{}).Where("id = ?", stale.ID).UpdateColumn("session_expires_ns", time.Now().Add(time.Hour).UnixNano()).Error)
			}
			before := f.sharedSeat(t, "a")
			applied := false
			err = f.licenseService.rt.commitSharedHeartbeat(f.db, grant, &stale, token, func(*gorm.DB) error {
				applied = true
				return nil
			})
			after := f.sharedSeat(t, "a")
			if after.SessionExpiresNS != before.SessionExpiresNS || after.SessionTokenHash != before.SessionTokenHash {
				t.Fatal("stale request overwrote a newer session state")
			}
			if change == "advance" {
				requireSeatSuccess(t, err)
				if !applied || stale.SessionExpiresNS != before.SessionExpiresNS {
					t.Fatal("did not return the deadline from the locked row")
				}
				return
			}
			want := "session_invalid"
			if change == "revoke" {
				want = "registration_changed"
			}
			var appErr *AppError
			if !errors.As(err, &appErr) || appErr.Reason != want {
				t.Fatalf("expected %s, got %v", want, err)
			}
			if applied || after.SeatUntilNS != 0 || after.SeatStartedNS != 0 {
				t.Fatal("invalidated bearer wrote a node or occupied a seat")
			}
		})
	}
}
