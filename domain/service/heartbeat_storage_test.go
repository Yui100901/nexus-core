package service

import (
	"testing"
	"time"

	"nexus-core/monitor"
	"nexus-core/persistence/model"
)

func TestRecentNodeHeartbeatWindow(t *testing.T) {
	now := time.Now()
	row := &model.Node{}
	if recentNodeHeartbeat(row, now) {
		t.Fatal("missing timestamps")
	}
	row.LastSeenAt = &now
	if recentNodeHeartbeat(row, now) {
		t.Fatal("no initial online timestamp")
	}
	row.OnlineAt = &now
	for _, tc := range []struct {
		age  time.Duration
		want bool
	}{
		{-time.Nanosecond, false}, {0, true}, {time.Second - time.Nanosecond, true}, {time.Second, false}, {time.Minute, false},
	} {
		if got := recentNodeHeartbeat(row, now.Add(tc.age)); got != tc.want {
			t.Errorf("age %s got %v", tc.age, got)
		}
	}
}

func TestSessionRetryCoalescesOnlyDeviceTime(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "memory")
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	f := newFlowFixture(t, 1, 1, 24)
	reg, err := f.accessService.Register(f.ctx, AccessCommand{
		DeviceCode: "a", LicenseKey: f.license.LicenseKey, ProductID: f.product.ID, VersionCode: "1.0.0", RequestSession: true,
	})
	requireSeatSuccess(t, err)
	device := func() model.Node {
		var n model.Node
		requireSeatSuccess(t, f.db.First(&n, reg.NodeID).Error)
		return n
	}
	deadline := func() int64 {
		var row model.NodeLicenseBinding
		requireSeatSuccess(t, f.db.Where("node_id = ? AND license_id = ?", reg.NodeID, f.license.ID).Take(&row).Error)
		return row.SessionExpiresNS
	}
	beat := func() (*HeartbeatResult, error) {
		return f.accessService.HeartbeatSession(f.ctx, "a", f.product.ID, "1.0.0", reg.SessionToken)
	}
	success := func() time.Time {
		t.Helper()
		sent := time.Now()
		res, err := beat()
		requireSeatSuccess(t, err)
		if !res.Online || res.SessionExpiresAt == nil || res.SessionExpiresAt.UnixNano() != deadline() ||
			res.SessionExpiresAt.Before(sent.Add(sessionIdleTimeout)) {
			t.Fatal("successful heartbeat failed to persist the sliding deadline")
		}
		return *res.SessionExpiresAt
	}
	before := device()
	expiry := success()
	first := device()
	if first.LastSeenAt == nil || first.OnlineAt == nil || !first.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatal("first heartbeat must persist device times only")
	}
	exec := func(sql string) { t.Helper(); requireSeatSuccess(t, f.db.Exec(sql).Error) }
	// A trigger also catches redundant writes of exactly the same values.
	exec("CREATE TRIGGER reject_duplicate BEFORE UPDATE OF last_seen_at ON node BEGIN SELECT RAISE(ABORT,'extra node write'); END")
	if !success().After(expiry) {
		t.Fatal("retry did not extend the session")
	}
	seat := monitor.GlobalMonitor.GetOnlineNodes()[0]
	old := deadline()
	exec("CREATE TRIGGER reject_refresh BEFORE UPDATE OF session_expires_ns ON node_license_binding BEGIN SELECT RAISE(ABORT,'refresh failed'); END")
	if _, err := beat(); err == nil {
		t.Fatal("failed session update reported success")
	}
	if deadline() != old || !monitor.GlobalMonitor.GetOnlineNodes()[0].ExpireTime().Equal(seat.ExpireTime()) {
		t.Fatal("failed retry advanced the session or seat")
	}
	exec("DROP TRIGGER reject_refresh")
	// Control presence and key-only callers always persist device activity.
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	if _, err := beat(); err == nil {
		t.Fatal("control heartbeat did not write the device")
	}
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	if err := f.beat("a"); err == nil {
		t.Fatal("key heartbeat did not write the device")
	}
	// Simulate a new process with the same durable session and no local seat.
	monitor.GlobalStat = monitor.NewOnlineStat()
	monitor.GlobalMonitor = monitor.NewMonitor(monitor.GlobalStat)
	if _, err := beat(); err == nil || deadline() != old {
		t.Fatal("first admission must update the device atomically")
	}
	f.checkSeats(t, 0)
	exec("DROP TRIGGER reject_duplicate")
	success()
	f.checkSeats(t, 1)
	requireSeatSuccess(t, f.accessService.RevokeSession(f.ctx, reg.NodeID, f.license.ID))
	if _, err := beat(); err == nil {
		t.Fatal("coalescing revived a revoked session")
	}
	f.checkSeats(t, 0)
}
