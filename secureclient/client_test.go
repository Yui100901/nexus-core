package secureclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"nexus-core/secureaccess"
)

// Use real device keys, signed request / response envelopes and sockets.
// The stub controls only the service's decisions and network interruptions.
type serviceStub struct {
	t *testing.T
	sync.Mutex
	keys                       secureaccess.Keys
	profile                    secureaccess.Profile
	ops                        []string
	device, token, certificate string
	last                       []byte
}

func newService(t *testing.T) *serviceStub {
	t.Helper()
	t.Setenv("NEXUS_TPM_HANDLE", "")
	os.Unsetenv("NEXUS_TPM_HANDLE")
	t.Setenv("NEXUS_DEVICE_ATTESTATION_FILE", "")
	k, err := secureaccess.NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	return &serviceStub{t: t, keys: k, profile: k.Profile(3, strings.Repeat("a", 32))}
}

func (f *serviceStub) reply(raw []byte, action string) []byte {
	f.Lock()
	defer f.Unlock()
	if bytes.Contains(raw, []byte("private-license")) || bytes.Contains(raw, []byte("session_a")) {
		f.t.Error("leaked credential")
	}
	o, err := secureaccess.OpenRequest(f.keys, f.profile, raw)
	if err != nil {
		f.t.Error(err)
		return nil
	}
	q := o.Request
	var data identity
	if json.Unmarshal(q.Data, &data) != nil || data.DeviceCode == "" {
		f.t.Error("missing identity")
		return nil
	}
	f.ops = append(f.ops, q.Op)
	r := reply{ID: q.RequestID, Op: q.Op, Code: 200}
	d := &r.Data
	d.LicenseID, d.NodeID, d.ProductID, d.Version = 4, 5, 3, 1
	d.SessionExpires = time.Now().Add(15 * time.Minute)
	if q.Op == "register" {
		if f.device != "" || data.LicenseKey != "private-license" || !data.RequestSession {
			f.t.Error("unexpected enrollment")
		}
		f.device = data.DeviceCode
		f.token = "session_a"
		f.certificate, err = secureaccess.SignCertificate(f.keys, secureaccess.Certificate{AppKey: f.profile.AppKey, ProductID: 3, LicenseID: 4, NodeID: 5, DevicePublic: o.DevicePublic, Serial: "first"})
		if err != nil {
			f.t.Error(err)
			return nil
		}
		d.Certificate, d.Token, d.Interval = f.certificate, f.token, 1
	} else {
		if q.Token != f.token || q.Certificate != f.certificate || data.LicenseKey != "" || q.Grant != "" || data.DeviceCode != f.device {
			f.t.Error("unexpected proof or repeated License Key")
		}
		if q.Op == "resume" {
			f.token = "session_b"
			d.Token = f.token
		} else {
			now := time.Now()
			features := "pro"
			d.Features, d.Online = &features, true
			d.Grace = &secureaccess.Grace{IssuedAt: now, Until: now.Add(120 * time.Second)}
			switch action {
			case "drop":
				return nil
			case "duplicate":
				return f.last
			case "deny":
				r.Code, r.Reason = 403, "session_invalid"
			case "overload":
				r.Code, r.Reason, r.Retryable = 503, "service_overloaded", true
			}
		}
	}
	payload, _ := json.Marshal(r)
	f.last, err = o.SealResponse(payload)
	if err != nil {
		f.t.Error(err)
	}
	return f.last
}

func (f *serviceStub) operations() string {
	f.Lock()
	defer f.Unlock()
	return strings.Join(f.ops, ",")
}

func TestWatchRestartAndDenial(t *testing.T) {
	f := newService(t)
	var mode sync.Mutex
	action := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mode.Lock()
		defer mode.Unlock()
		w.Write(f.reply(raw, action))
	}))
	defer server.Close()
	cfg := Options{Profile: f.profile, StateDir: filepath.Join(t.TempDir(), "state"), URL: server.URL + "/access/secure", Version: "1", LicenseKey: "private-license"}
	run := func(want bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		var last Status
		got := false
		err := Run(ctx, cfg, func(s Status) {
			last = s
			if s.Active() {
				got = true
				if s.FeatureMask != "pro" || s.Offline {
					t.Error("wrong features")
				}
				if err := Run(ctx, cfg, func(Status) {}); err == nil || !strings.Contains(err.Error(), "locked") {
					t.Error("duplicate stream accepted")
				}
				cancel()
			}
		})
		if want != got || last.Active() || err == nil || want != errors.Is(err, context.Canceled) {
			t.Fatalf("active %t want %t, %v", got, want, err)
		}
	}
	run(true)
	data, _ := os.ReadFile(filepath.Join(cfg.StateDir, "session.json"))
	if bytes.Contains(data, []byte("private-license")) || bytes.Contains(data, []byte("grace")) {
		t.Fatal("unexpected persisted credentials or authority")
	}
	cfg.LicenseKey = ""
	run(true)
	s, err := load(cfg.StateDir, false)
	if err != nil {
		t.Fatal(err)
	}
	s.SessionExpires = time.Now().Add(-time.Minute)
	if err = s.save(cfg.StateDir); err != nil {
		t.Fatal(err)
	}
	run(true)
	cfg.LicenseKey = "private-license"
	for _, m := range []string{"duplicate", "deny"} {
		mode.Lock()
		action = m
		mode.Unlock()
		run(false)
	}
	if got := f.operations(); got != "register,heartbeat,heartbeat,resume,heartbeat,heartbeat,heartbeat" {
		t.Fatal(got)
	}
}

func TestWatchReconnect(t *testing.T) {
	for _, ws := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP", true: "WS"}[ws], func(t *testing.T) {
			f := newService(t)
			var mu sync.Mutex
			actions := []string{"", "", "drop", "", "deny"}
			respond := func(raw []byte) []byte {
				mu.Lock()
				defer mu.Unlock()
				if len(actions) == 0 {
					t.Error("unexpected retry")
					return nil
				}
				a := actions[0]
				actions = actions[1:]
				return f.reply(raw, a)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ws {
					var u websocket.Upgrader
					conn, err := u.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					for {
						_, raw, err := conn.ReadMessage()
						if err != nil {
							return
						}
						data := respond(raw)
						if data == nil || conn.WriteMessage(websocket.TextMessage, data) != nil {
							return
						}
					}
				}
				raw, _ := io.ReadAll(r.Body)
				if data := respond(raw); data != nil {
					w.Write(data)
				} else {
					conn, _, _ := w.(http.Hijacker).Hijack()
					conn.Close()
				}
			}))
			defer server.Close()
			url := server.URL + "/access/secure"
			if ws {
				url = "ws" + strings.TrimPrefix(server.URL, "http") + "/access/ws"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			cfg := Options{Profile: f.profile, StateDir: filepath.Join(t.TempDir(), "state"), URL: url, Version: "1", LicenseKey: "private-license", Grace: 120 * time.Second}
			var modes []string
			err := Run(ctx, cfg, func(s Status) {
				switch {
				case !s.Active():
					modes = append(modes, "paused")
				case s.Offline:
					modes = append(modes, "grace")
				default:
					modes = append(modes, "online")
				}
			})
			if err == nil || !strings.Contains(err.Error(), "session_invalid") || strings.Join(modes, ",") != "paused,online,grace,online,paused" {
				t.Fatalf("unexpected transitions %v, %v", modes, err)
			}
			if got := f.operations(); got != "register,heartbeat,heartbeat,heartbeat,heartbeat" {
				t.Fatal(got)
			}
		})
	}
}

func TestDeadlineWhileAwaitingReply(t *testing.T) {
	release := make(chan struct{})
	h := stream{last: Status{until: time.Now().Add(30 * time.Millisecond)}, update: func(s Status) {
		if s.Active() {
			t.Fatal("deadline did not suspend")
		}
		close(release)
	}}
	_, _, err := h.next(t.Context(), 0, func() (reply, error) {
		select {
		case <-release:
			return reply{}, nil
		case <-time.After(time.Second):
			return reply{}, errors.New("late suspension")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRetryClassification(t *testing.T) {
	var transient *retry
	for _, err := range []error{
		transportError(&tls.CertificateVerificationError{Err: errors.New("bad certificate")}),
		refusal(reply{Code: 403, Reason: "session_invalid", Retryable: true}),
		refusal(reply{Code: 503, Reason: "service_overloaded", Retryable: false}),
		httpFailure(&http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"17"}}}),
	} {
		if errors.As(err, &transient) {
			t.Fatal("invalid retry", err)
		}
	}
	err := httpFailure(&http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"2"}}})
	if !errors.As(err, &transient) || transient.network {
		t.Fatal("overload grants grace")
	}
	for i := 0; i < maxRetries; i++ {
		if d := transient.delay(i); d < 2*time.Second || d > maxWait {
			t.Fatal(d)
		}
	}
}

func TestGraceBoundToLastConfirmedHeartbeat(t *testing.T) {
	sent := time.Now().Add(-time.Minute)
	expiry := sent.Add(15 * time.Minute)
	grant := &secureaccess.Grace{IssuedAt: sent.UTC(), Until: sent.Add(120 * time.Second).UTC()}
	h := stream{update: func(Status) {}}
	original := Status{until: sent.Add(75 * time.Second), window: grant.Window(sent, expiry, nil, 120*time.Second)}
	h.last = original
	var network *retry
	if !errors.As(transportError(&net.DNSError{IsTimeout: true}), &network) || !network.network {
		t.Fatal("timeout did not qualify for retry")
	}
	for range 5 {
		h.interrupt(h.last, time.Now(), network)
		if !h.last.Active() || !h.last.Offline || h.last.until.After(grant.Until) {
			t.Fatal("signed deadline extended or missing")
		}
	}
	h.interrupt(h.last, time.Now(), &retry{cause: "overloaded"})
	h.interrupt(h.last, time.Now(), network)
	if h.last.Active() {
		t.Fatal("grace resurrected after a rejection")
	}
	h.last = original
	h.last.window = grant.Window(sent, expiry, nil, 0)
	h.interrupt(h.last, time.Now(), network)
	if h.last.Active() {
		t.Fatal("disabled grace accepted")
	}
	h.last = original
	h.last.window = grant.Window(sent, expiry, nil, time.Minute)
	h.interrupt(h.last, time.Now(), network)
	if h.last.Active() {
		t.Fatal("expired local grace accepted")
	}
}

func TestFullReadTimeoutUsesOnlyOriginalSignedWindow(t *testing.T) {
	release := make(chan struct{})
	sent := time.Now().Add(-time.Minute)
	grant := &secureaccess.Grace{IssuedAt: sent.UTC(), Until: sent.Add(120 * time.Second).UTC()}
	prior := Status{until: time.Now().Add(100 * time.Millisecond), window: grant.Window(sent, sent.Add(time.Hour), nil, 120*time.Second)}
	h := stream{last: prior, update: func(s Status) {
		if !s.Active() {
			select {
			case <-release:
			default:
				close(release)
			}
		}
	}}
	start, _, err := h.next(t.Context(), 0, func() (reply, error) {
		select {
		case <-release:
			return reply{}, &retry{cause: "read timeout", network: true}
		case <-time.After(2 * time.Second):
			return reply{}, errors.New("late pause")
		}
	})
	var outage *retry
	if h.last.Active() || !errors.As(err, &outage) {
		t.Fatal("the pending request did not suspend")
	}
	h.interrupt(prior, start, outage)
	if !h.last.Active() || !h.last.Offline || h.last.until.After(grant.Until) {
		t.Fatal("timed-out read failed to use the remaining signed window")
	}
	h.interrupt(prior, prior.until, outage)
	if h.last.Active() {
		t.Fatal("expired at request start")
	}
}

type testAck struct {
	done chan struct{}
	qos  byte
}

func (a testAck) Done() <-chan struct{}   { return a.done }
func (a testAck) Error() error            { return nil }
func (a testAck) Result() map[string]byte { return map[string]byte{"alpha": a.qos} }

func TestSubscriptionTimeoutAndDenial(t *testing.T) {
	ack := testAck{done: make(chan struct{}), qos: 0x80}
	var failure *retry
	if err := subscription(t.Context(), ack, "alpha", nil, time.Millisecond); !errors.As(err, &failure) || !failure.network {
		t.Fatal("SUBACK timeout did not reconnect")
	}
	close(ack.done)
	if err := subscription(t.Context(), ack, "alpha", nil, time.Second); err == nil || errors.As(err, &failure) {
		t.Fatal("denied subscription must stop")
	}
	ack.qos = 1
	if err := subscription(t.Context(), ack, "alpha", nil, time.Second); err != nil {
		t.Fatal(err)
	}
}
