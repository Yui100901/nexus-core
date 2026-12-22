package api

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"
)

func TestSecureAccessTiming(t *testing.T) {
	t.Setenv("NEXUS_ACCESS_TIMING", "0")
	if testAccessGate(t).timing != nil {
		t.Fatal("timing should be disabled")
	}
	t.Setenv("NEXUS_ACCESS_TIMING", "1")
	s, ctrl := secureScenario(t)
	p, k := secureProfile(t, s, "enable"), secureSigner(t)
	timing := ctrl.gate.timing
	if timing == nil || timing.stats == nil {
		t.Fatal("missing timing observer or connection pool")
	}
	if _, ok := timing.stats(); !ok {
		t.Fatal("timing observer cannot read pool statistics")
	}
	var logs []string
	timing.logf = func(format string, args ...any) {
		if len(ctrl.gate.active) != 0 {
			t.Error("logger called while holding active slot")
		}
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	for i := 0; i < timingWindow-2; i++ {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if res := ctrl.executeSecure(ctx, accessFrame{}); res.Code != 503 {
			t.Fatal("cancelled request admitted")
		}
	}
	if got := ctrl.executeSecure(t.Context(), accessFrame{AppKey: "invalid-sensitive-value"}); got.Code != 403 {
		t.Fatal("invalid application accepted")
	}
	if len(logs) != 0 {
		t.Fatal("logged partial window")
	}
	send := func(raw []byte) []byte {
		f, bad := parseAccessFrame(raw)
		if bad != nil {
			t.Fatal("unexpected invalid frame")
		}
		return ctrl.executeSecure(t.Context(), f).sealed
	}
	secureCall(t, p, k, secureInput(s, "activate"), send, 200)
	const summary = `^access_timing requests=1000 admitted=2 opened=1 processed=1 queue_us=[0-9]+ open_us=[0-9]+ business_us=[0-9]+ seal_us=[0-9]+ db_wait_count=[0-9]+ db_wait_us=[0-9]+$`
	if len(logs) != 1 || !regexp.MustCompile(summary).MatchString(logs[0]) {
		t.Fatal("invalid or non-numeric metric log")
	}
	if timing.totals != (accessTotals{}) {
		t.Fatal("metrics not reset")
	}
}

func TestSecureTimingConcurrent(t *testing.T) {
	start := time.Now()
	point := func(us time.Duration) time.Time { return start.Add(us * time.Microsecond) }
	s := accessSample{start: start, enter: point(7), open: point(17), business: point(30)}
	var mu sync.Mutex
	var n int
	a := &accessTiming{logf: func(format string, args ...any) {
		if got := fmt.Sprintf(format, args...); got != "access_timing requests=1000 admitted=1000 opened=1000 processed=1000 queue_us=7 open_us=10 business_us=13 seal_us=1 db_wait_count=0 db_wait_us=0" {
			t.Errorf("incorrect totals %s", got)
		}
		mu.Lock()
		n++
		mu.Unlock()
	}}
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range timingWindow {
				a.add(s, point(31))
			}
		}()
	}
	workers.Wait()
	if n != 4 || a.totals != (accessTotals{}) {
		t.Fatal("lost or duplicated measurements")
	}
}
