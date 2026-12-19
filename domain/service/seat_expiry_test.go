package service

import (
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
)

func TestSeatExpiresWithLicenseWithoutAnotherHeartbeat(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	a := f.register(t, "a")
	f.register(t, "b")
	deadline := time.Now().Add(450 * time.Millisecond).UTC()
	requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", deadline).Error)
	monitor.GlobalMonitor.Start()
	defer monitor.GlobalMonitor.Stop()
	requireSeatSuccess(t, f.beat("a"))
	seats := monitor.GlobalMonitor.GetOnlineNodes()
	if len(seats) != 1 || !seats[0].ExpireTime().Equal(deadline) {
		t.Fatalf("expected seat capped at %v, got %v", deadline, seats)
	}
	var before, after model.Node
	requireSeatSuccess(t, f.db.First(&before, a.NodeID).Error)
	// Read the collector directly. No heartbeat or summary query drives expiry.
	for time.Now().Before(deadline.Add(2*time.Second)) && monitor.GlobalStat.CountByLicense(f.license.ID) != 0 {
		time.Sleep(5 * time.Millisecond)
	}
	f.checkSeats(t, 0)
	assertAppErrorKind(t, f.beat("a"), ErrorKindConflict)
	requireSeatSuccess(t, f.db.First(&after, a.NodeID).Error)
	if before.LastSeenAt == nil || after.LastSeenAt == nil || !after.LastSeenAt.Equal(*before.LastSeenAt) {
		t.Fatal("expired heartbeat updated last_seen_at")
	}
	renew := RenewLicenseCommand{ID: f.license.ID, ExtraHours: 24, OperationID: "repurchase"}
	requireSeatSuccess(t, f.licenseService.RenewLicense(f.ctx, renew))
	requireSeatSuccess(t, f.beat("b"))
	requireSeatSuccess(t, f.licenseService.RenewLicense(f.ctx, renew))
	assertAppErrorKind(t, f.beat("a"), ErrorKindConflict)
	f.checkSeats(t, 1)
}

func TestSeatRenewalAdjustsOnlyCommittedDeadline(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	f.register(t, "a")
	f.register(t, "b")
	due := time.Now().UTC().Add(30 * time.Second)
	requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", due).Error)
	earliest := time.Now().Add(seatTimeout)
	requireSeatSuccess(t, f.beat("a"))
	latest := time.Now().Add(seatTimeout)
	renew := func(hours int) error {
		return f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{ID: f.license.ID, ExtraHours: hours})
	}
	requireSeatSuccess(t, renew(1))
	extended := monitor.GlobalMonitor.GetOnlineNodes()[0].ExpireTime()
	if extended.Before(earliest) || extended.After(latest) {
		t.Fatal("early renewal lost or refreshed a seat")
	}
	requireSeatSuccess(t, renew(-1))
	if !monitor.GlobalMonitor.GetOnlineNodes()[0].ExpireTime().Equal(due) {
		t.Fatal("shortened license did not cap seat")
	}
	fail := true
	requireSeatSuccess(t, f.db.Callback().Create().Before("gorm:create").Register("test:fail_renewal_audit", func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "audit_log" {
			tx.AddError(errors.New("audit unavailable"))
		}
	}))
	if renew(-1) == nil {
		t.Fatal("expected rollback")
	}
	f.checkSeats(t, 1)
	assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
	fail = false
	requireSeatSuccess(t, renew(-1))
	f.checkSeats(t, 0)
	requireSeatSuccess(t, renew(24))
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, device := range []string{"a", "b"} {
		go func() { <-start; results <- f.beat(device) }()
	}
	close(start)
	first, second := <-results, <-results
	if first == nil {
		first, second = second, first
	}
	requireSeatSuccess(t, second)
	assertAppErrorKind(t, first, ErrorKindConflict)
	f.checkSeats(t, 1)
}
