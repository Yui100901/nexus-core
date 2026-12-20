package api

import (
	"context"
	"encoding/json"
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

// A valid signature, certificate and token are insufficient when they refer
// to different devices, even if they share a license and have available seats.
func TestSignedHeartbeatRequiresSameDevice(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "memory")
	s, ctrl := secureScenario(t)
	p := secureProfile(t, s, "enable")
	send := secureSocket(t, s)
	a, b := secureSigner(t), secureSigner(t)
	first := secureWireCall(t, p, a, secureInput(s, "activate"), send, 200, true)
	body := sessionBody(s, "other-device")
	body["license_key"], body["request_session"] = s.licenseKey, true
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	second := secureWireCall(t, p, b, secureaccess.Request{Op: "activate", Data: data}, send, 200, true)
	s.nodes["other-device"] = uint(second["node_id"].(float64))
	before := sessionBinding(t, s, "other-device")
	own := secureBeat(t, s, p, a, first)
	swapped := own
	swapped.Token = second["session_token"].(string)
	for _, device := range []string{"secure-device", "other-device"} {
		swapped.Data, err = json.Marshal(sessionBody(s, device))
		if err != nil {
			t.Fatal(err)
		}
		raw, _, err := secureaccess.SealCompactRequest(p, a, swapped)
		if err != nil {
			t.Fatal(err)
		}
		for i, reason := range []string{"session_invalid", "request_replayed"} {
			if device == "other-device" && i == 0 {
				reason = "device_proof_invalid"
			}
			ctx, opened, err := service.OpenSecure(t.Context(), p.AppKey, raw)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ctrl.runSecure(ctx, opened.Request)
			var app *service.AppError
			if !errors.As(err, &app) || app.Reason != reason {
				t.Fatalf("step %d: expected %s, got %v", i, reason, err)
			}
		}
	}
	if sessionBinding(t, s, "other-device").SessionExpiresNS != before.SessionExpiresNS || monitor.GlobalStat.CountByLicense(s.licenseID) != 0 {
		t.Fatal("swapped token renewed a session or took a seat")
	}
	secureWireCall(t, p, a, own, send, 200, true)
}
