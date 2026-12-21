package service

import (
	"testing"
	"time"

	"nexus-core/secureaccess"
)

func TestGraceNeverExtendsEntitlements(t *testing.T) {
	start := time.Now().UTC()
	session := start.Add(15 * time.Minute)
	r := HeartbeatResult{Online: true, SessionExpiresAt: &session}
	expect := func(now, proof, deadline time.Time) {
		t.Helper()
		g := heartbeatGrace(&r, proof, start, now, secureaccess.MaxGrace)
		if deadline.IsZero() {
			if g != nil {
				t.Fatal("expected no offline grant")
			}
		} else if g == nil || !g.IssuedAt.Equal(start) || !g.Until.Equal(deadline) {
			t.Fatalf("grant %+v, expected deadline %v", g, deadline)
		}
	}
	var none time.Time
	expect(start, none, start.Add(seatTimeout))
	expiry := start.Add(40 * time.Second)
	r.ExpiredAt = &expiry
	expect(start, none, expiry)
	session = start.Add(25 * time.Second)
	expect(start, none, session)
	certExpiry := start.Add(10 * time.Second)
	expect(start, certExpiry, certExpiry)
	expect(certExpiry, certExpiry, none)
	expect(session, none, none)
	expect(start.Add(-time.Second), none, none)
	r.Online = false
	expect(start, none, none)
	r.Online = true
	r.SessionExpiresAt = nil
	expect(start, none, none)
}
