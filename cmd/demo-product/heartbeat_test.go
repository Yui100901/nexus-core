package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHeartbeatOutageAndRecovery(t *testing.T) {
	var attempt int
	transport := transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/access/heartbeat" {
			t.Fatal("must not register again on outage")
		}
		attempt++
		status, body := 200, `{"code":200,"data":{"online":true}}`
		switch attempt {
		case 1:
			return nil, context.DeadlineExceeded
		case 2:
			return nil, io.EOF
		case 3:
			status, body = 503, "temporarily unavailable"
		case 5:
			status, body = 500, `{"code":500,"reason":"service_unavailable","retryable":true}`
		case 6:
			status, body = 409, `{"code":409,"message":"changed text","reason":"seat_limit_reached","retryable":true}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	c := client{sessionToken: "test-session", baseURL: "http://demo.invalid", http: &http.Client{Transport: transport}}
	var delays []time.Duration
	var states []bool
	const interval = 60 * time.Second
	loop := heartbeatLoop{interval: interval,
		send: func(ctx context.Context) (heartbeatResult, error) {
			return postJSONContext[heartbeatResult](ctx, c, "/access/heartbeat", nil)
		},
		wait:    func(_ context.Context, delay time.Duration) error { delays = append(delays, delay); return nil },
		onState: func(result heartbeatResult) { states = append(states, result.Online) },
	}
	if err := loop.run(t.Context(), 3); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(states, []bool{false, false, false, true, false, false, true, true}) {
		t.Fatalf("state changes %v", states)
	}
	limits := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, interval, time.Second, 2 * time.Second, interval}
	if len(delays) != len(limits) {
		t.Fatalf("delays %v", delays)
	}
	for n, d := range delays {
		if d < limits[n]/2 || d > limits[n] || (n == len(delays)-1 && d != interval) {
			t.Fatalf("delay %d was %v", n, d)
		}
	}
}

func TestHeartbeatPersistentOutageIsBounded(t *testing.T) {
	var attempts, waits int
	loop := heartbeatLoop{
		interval: time.Minute,
		send: func(context.Context) (heartbeatResult, error) {
			attempts++
			return heartbeatResult{}, &requestError{reason: "no_response", retry: true}
		},
		wait: func(_ context.Context, d time.Duration) error {
			if d <= 0 || d > 16*time.Second {
				t.Fatalf("delay out of range %v", d)
			}
			waits++
			return nil
		},
		onState: func(r heartbeatResult) {
			if r.Online {
				t.Fatal("offline grace not permitted")
			}
		},
	}
	if err := loop.run(t.Context(), 1); err == nil || attempts != maxHeartbeatRetries+1 || waits != maxHeartbeatRetries {
		t.Fatalf("requests=%d waits=%d err=%v", attempts, waits, err)
	}
}

func TestHeartbeatRejectThenExplicitRecovery(t *testing.T) {
	for _, reason := range []string{"license_expired", "binding_unbound", "license_revoked", "node_banned", "product_disabled", "version_unsupported", "session_invalid", "license_forced_offline", "future_reason"} {
		t.Run(reason, func(t *testing.T) {
			var accepted atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if accepted.Load() {
					fmt.Fprint(w, `{"code":200,"data":{"online":true}}`)
					return
				}
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintf(w, `{"code":409,"reason":%q,"message":"temporary outage","retryable":true}`, reason)
			}))
			defer server.Close()
			c := client{sessionToken: "test-session", baseURL: server.URL, http: server.Client()}
			var states []bool
			loop := heartbeatLoop{
				interval: time.Minute,
				send: func(ctx context.Context) (heartbeatResult, error) {
					return postJSONContext[heartbeatResult](ctx, c, "/access/heartbeat", nil)
				},
				wait:    func(context.Context, time.Duration) error { t.Fatal("must not retry a denial"); return nil },
				onState: func(r heartbeatResult) { states = append(states, r.Online) },
			}
			var rejection *requestError
			err := loop.run(t.Context(), 1)
			if !errors.As(err, &rejection) || rejection.reason != reason || !slices.Equal(states, []bool{false}) {
				t.Fatalf("reason=%v states=%v", err, states)
			}
			// An explicit new attempt is permitted after renewal or rebinding.
			accepted.Store(true)
			if err := loop.run(t.Context(), 1); err != nil || !slices.Equal(states, []bool{false, true}) {
				t.Fatalf("recovery: %v, %v", states, err)
			}
		})
	}
}

func TestHeartbeatPhaseSpreadOnce(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		beats := 0
		var waits []time.Duration
		loop := heartbeatLoop{
			interval: time.Minute, fixedInterval: fixed,
			send: func(context.Context) (heartbeatResult, error) {
				if beats != len(waits) {
					t.Fatal("expected immediate first heartbeat and one wait per subsequent heartbeat")
				}
				beats++
				return heartbeatResult{Online: true}, nil
			},
			wait: func(_ context.Context, d time.Duration) error {
				waits = append(waits, d)
				return nil
			},
			onState: func(heartbeatResult) {},
		}
		if err := loop.run(t.Context(), 5); err != nil || beats != 5 || len(waits) != 4 {
			t.Fatalf("beats=%d waits=%v err=%v", beats, waits, err)
		}
		for i, d := range waits {
			if i == 0 && !fixed {
				if d < time.Minute/2 || d >= time.Minute {
					t.Fatalf("second heartbeat not staggered: %v", d)
				}
			} else if d != time.Minute {
				t.Fatalf("unexpected interval %v, fixed=%v", waits, fixed)
			}
		}
	}
}

func TestHeartbeatOverloadRespectsRetryAfter(t *testing.T) {
	requests := 0
	c := client{sessionToken: "test-session", baseURL: "http://demo.invalid", http: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/access/heartbeat" || r.Header.Get("Authorization") != "Bearer test-session" {
			t.Fatal("must retry the same session")
		}
		requests++
		if requests == 1 {
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"1"}},
				Body: io.NopCloser(strings.NewReader(`{"code":503,"reason":"service_overloaded","retryable":true}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":200,"data":{"online":true}}`))}, nil
	})}}
	var waits []time.Duration
	var states []bool
	loop := heartbeatLoop{
		interval: time.Minute,
		send: func(ctx context.Context) (heartbeatResult, error) {
			return postJSONContext[heartbeatResult](ctx, c, "/access/heartbeat", nil)
		},
		wait: func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		},
		onState: func(b heartbeatResult) { states = append(states, b.Online) },
	}
	if err := loop.run(t.Context(), 1); err != nil || requests != 2 || !slices.Equal(states, []bool{false, true}) {
		t.Fatalf("requests=%d states=%v err=%v", requests, states, err)
	}
	if len(waits) != 1 || waits[0] < time.Second || waits[0] > 2*time.Second {
		t.Fatalf("overload retry delay %v", waits)
	}
}

func TestHeartbeatOverloadFailClosed(t *testing.T) {
	for _, tc := range []struct {
		status, code int
		retryable    bool
		hint         string
	}{
		{403, 503, true, "1"},
		{503, 403, true, "1"},
		{503, 503, false, "1"},
		{503, 503, true, "17"},
		{503, 503, true, "-1"},
	} {
		resp := &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {tc.hint}}}
		err := responseError(resp, commonResponse{Code: tc.code, Reason: "service_overloaded", Retryable: &tc.retryable})
		var failure *requestError
		if !errors.As(err, &failure) || failure.retry {
			t.Fatalf("unexpected retry for %+v", tc)
		}
	}
}
