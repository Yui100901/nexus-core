package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDemoSessionCredentials(t *testing.T) {
	t.Setenv("NEXUS_ADMIN_TOKEN", "test-admin")
	beats := 0
	transport := transportFunc(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		auth := r.Header.Get("Authorization")
		data := map[string]any{"id": 1}
		switch r.URL.Path {
		case "/products", "/products/versions", "/licenses":
			if auth != "Bearer test-admin" {
				t.Fatal("missing provisioning credentials")
			}
			if r.URL.Path == "/licenses" {
				data["license_key"] = "test-license"
			}
		case "/access/register", "/access/heartbeat":
			data = map[string]any{
				"node_id": 2, "license_id": 1, "product_id": 1,
				"session_expires_at": time.Now().Add(15 * time.Minute), "expired_at": time.Now().Add(time.Hour),
				"feature_mask": "", "entitlement_version": 1,
			}
			if r.URL.Path == "/access/register" {
				if auth != "" || body["license_key"] != "test-license" || body["request_session"] != true {
					t.Fatal("invalid activation request")
				}
				data["session_token"] = "test-session"
				data["heartbeat_interval"] = 60
			} else {
				if auth != "Bearer test-session" || len(body) != 3 || body["product_id"] != float64(1) || body["device_code"] != "test-device" || body["version_code"] != "1.0.0" {
					t.Fatal("runtime request must use only this session and device identity")
				}
				data["online"] = true
				beats++
			}
		default:
			t.Fatal("unexpected route")
		}
		raw, err := json.Marshal(map[string]any{"code": 200, "data": data})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	c := client{baseURL: "http://demo.invalid", http: &http.Client{Transport: transport}}
	if err := c.run("test", "1.0.0", "test-device", 3, time.Millisecond, 1, 1, 24); err != nil || beats != 3 {
		t.Fatalf("session heartbeat count=%d err=%v", beats, err)
	}
}

func TestSessionEntitlementOrderingAndIsolation(t *testing.T) {
	mask := "basic"
	now := time.Now()
	initial := entitlement{NodeID: 1, LicenseID: 2, ProductID: 3, FeatureMask: &mask, Version: 1, SessionExpiresAt: now.Add(time.Minute)}
	next := initial
	c := client{baseURL: "http://demo.invalid", sessionToken: "test", http: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		body, err := json.Marshal(heartbeatResult{Online: true, entitlement: next})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"code":200,"data":%s}`, body)))}, nil
	})}}
	s := accessSession{client: c, current: initial}
	pro, clear := "pro", ""
	next.Version, next.FeatureMask = 2, &pro
	if r, err := s.heartbeat(t.Context()); err != nil || *r.FeatureMask != pro {
		t.Fatalf("upgrade failed: %v", err)
	}
	next.Version, next.FeatureMask = 3, &clear
	if r, err := s.heartbeat(t.Context()); err != nil || *r.FeatureMask != "" {
		t.Fatalf("clear failed: %v", err)
	}
	next.SessionExpiresAt = now.Add(2 * time.Minute)
	if r, err := s.heartbeat(t.Context()); err != nil || !r.SessionExpiresAt.Equal(next.SessionExpiresAt) {
		t.Fatalf("session renewal failed: %v", err)
	}
	for _, alter := range []func(*entitlement){
		func(e *entitlement) { e.NodeID++ },
		func(e *entitlement) { e.ProductID++ },
		func(e *entitlement) { e.LicenseID++ },
		func(e *entitlement) { e.Version = 2 },
		func(e *entitlement) { e.SessionExpiresAt = now.Add(-time.Second) },
		func(e *entitlement) { e.FeatureMask = nil },
	} {
		next = s.current
		next.Version = 4
		next.FeatureMask = &pro
		alter(&next)
		if r, err := s.heartbeat(t.Context()); err == nil || r.Online || s.current.Version != 3 || *s.current.FeatureMask != "" {
			t.Fatal("invalid response replaced the confirmed snapshot")
		}
	}
}

func TestHeartbeatDeadlineOverridesRetryWindow(t *testing.T) {
	expired := time.Now().Add(-time.Second)
	valid := time.Now().Add(time.Minute)
	e := entitlement{ExpiredAt: &expired, SessionExpiresAt: valid}
	paused := false
	h := heartbeatLoop{
		interval: time.Minute, validUntil: e.deadline(), wait: waitFor,
		send: func(context.Context) (heartbeatResult, error) {
			t.Fatal("sent after expiry")
			return heartbeatResult{}, nil
		},
		onState: func(r heartbeatResult) { paused = !r.Online },
	}
	if err := h.run(t.Context(), 2); !errors.Is(err, context.DeadlineExceeded) || !paused {
		t.Fatalf("deadline ignored: %v", err)
	}
}
