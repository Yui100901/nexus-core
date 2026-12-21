package secureaccess

import "time"

// MaxGrace is measured from the last successful heartbeat request, never
// from detection of an outage. The server also caps it at the seat timeout.
const MaxGrace = 120 * time.Second

// Grace is optional data inside a signed online heartbeat reply. It is not
// a bearer token. Never accept it from any other source.
type Grace struct {
	IssuedAt time.Time `json:"issued_at"`
	Until    time.Time `json:"until"`
}

// GraceWindow belongs to one running client and one validated binding.
// Discard it on any rejection, identity/session change or untrusted response.
type GraceWindow struct {
	sent time.Time
	ttl  time.Duration
}

// Window is called only after opening and fully validating a successful
// heartbeat. Pass time.Now() captured BEFORE the request and a local opt-in
// duration. Using that start time charges network delay against the allowance.
func (g *Grace) Window(sent, sessionExpires time.Time, expiry *time.Time, limit time.Duration) GraceWindow {
	if g == nil || limit <= 0 || limit > MaxGrace || sent.IsZero() || g.IssuedAt.IsZero() ||
		g.Until.After(sessionExpires) || (expiry != nil && g.Until.After(*expiry)) {
		return GraceWindow{}
	}
	ttl := g.Until.Sub(g.IssuedAt)
	const skew = ClockSkewSeconds * time.Second
	if diff := g.IssuedAt.Sub(sent.UTC()); diff < -skew || diff > skew || ttl <= 0 || ttl > MaxGrace {
		return GraceWindow{}
	}
	// A slow local clock must never extend the signed duration. A fast
	// clock may only shorten it due to the absolute expiration.
	ttl = min(ttl, limit, g.Until.Sub(sent.UTC()))
	if ttl <= 0 {
		return GraceWindow{}
	}
	return GraceWindow{sent: sent, ttl: ttl}
}

// Remaining may only be used on a known transport outage. A zero result
// requires immediate suspension. Repeated failures cannot reset the start.
func (w GraceWindow) Remaining(now time.Time) time.Duration {
	if w.ttl <= 0 {
		return 0
	}
	// Go uses the monotonic clock for the first subtraction. Compare wall
	// time independently to detect clock resets and suspended machines.
	elapsed, wall := now.Sub(w.sent), now.UTC().Sub(w.sent.UTC())
	if elapsed < 0 || wall < 0 || elapsed >= w.ttl || wall >= w.ttl ||
		wall-elapsed > time.Second || elapsed-wall > time.Second {
		return 0
	}
	return w.ttl - max(elapsed, wall)
}
