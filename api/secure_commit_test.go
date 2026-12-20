package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/secureaccess"

	"gorm.io/gorm"
)

// Force failures both before and after the session UPDATE. All failed requests
// must stay consumed, even once the cause of rejection is gone.
func TestSecureHeartbeatAtomicClaim(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "memory")
	s, ctrl := secureScenario(t)
	p, key := secureProfile(t, s, "enable"), secureSigner(t)
	send := secureSocket(t, s)
	r := secureCall(t, p, key, secureInput(s, "activate"), send, 200)
	req := secureBeat(t, s, p, key, r)
	seal := func(in secureaccess.Request) []byte {
		raw, _, err := secureaccess.SealRequest(p, key, in)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	run := func(ctx context.Context, raw []byte) error {
		ctx, opened, err := service.OpenSecure(ctx, p.AppKey, raw)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ctrl.runSecure(ctx, opened.Request)
		return err
	}
	assertReplay := func(raw []byte) {
		t.Helper()
		var app *service.AppError
		if err := run(t.Context(), raw); !errors.As(err, &app) || app.Reason != "request_replayed" {
			t.Fatalf("did not retain failed claim: %v", err)
		}
	}
	expiry := func() int64 {
		var n int64
		if err := global.DB.Raw("SELECT session_expires_ns FROM node_license_binding WHERE license_id=?", s.licenseID).Row().Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := expiry()
	bad := req
	bad.Token = "session_not-current"
	raw := seal(bad)
	if err := run(t.Context(), raw); service.ErrorKindOf(err) != service.ErrorKindForbidden {
		t.Fatalf("invalid token: %v", err)
	}
	assertReplay(raw)
	for _, failure := range []string{"ABORT", "ROLLBACK"} {
		if err := global.DB.Exec("CREATE TRIGGER deny_seen BEFORE UPDATE OF last_seen_at ON node BEGIN SELECT RAISE(" + failure + ", 'simulated node failure'); END").Error; err != nil {
			t.Fatal(err)
		}
		raw = seal(req)
		if err := run(t.Context(), raw); err == nil || service.ErrorKindOf(err) != service.ErrorKindInternal {
			t.Fatalf("expected node failure, got %v", err)
		}
		if err := global.DB.Exec("DROP TRIGGER deny_seen").Error; err != nil {
			t.Fatal(err)
		}
		assertReplay(raw)
	}
	raw = seal(req)
	wait, stop := context.WithCancel(t.Context())
	proofCtx, opened, err := service.OpenSecure(wait, p.AppKey, raw)
	stop()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ctrl.runSecure(proofCtx, opened.Request); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled before lock: %v", err)
	}
	assertReplay(raw)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := global.DB.Callback().Raw().After("gorm:raw").Register("test:cancel_claim", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "INSERT INTO access_nonce") {
			cancel()
		}
	}); err != nil {
		t.Fatal(err)
	}
	raw = seal(req)
	if err := run(ctx, raw); err == nil || ctx.Err() == nil {
		t.Fatalf("canceled request accepted: %v", err)
	}
	assertReplay(raw)
	if expiry() != before || monitor.GlobalStat.CountByLicense(s.licenseID) != 0 {
		t.Fatal("failed request refreshed session or occupied a seat")
	}
	secureCall(t, p, key, req, send, 200)
	if expiry() <= before || monitor.GlobalStat.CountByLicense(s.licenseID) != 1 {
		t.Fatal("fresh heartbeat did not commit")
	}
}
