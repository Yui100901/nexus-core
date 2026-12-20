package api

import (
	"context"
	"testing"
	"time"
)

// Contention leaves all but the active worker waiting on a single bounded slot.
// Use -cpu=3 to reproduce the mixed traffic test's Go scheduler limit.
func BenchmarkAccessGateContended(b *testing.B) {
	g := &accessGate{active: make(chan struct{}, 1), waiting: make(chan struct{}, 1024), wait: 5 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.ReportAllocs()
	b.SetParallelism(4)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if !g.acquire(ctx) {
				b.Error("timeout")
				return
			}
			<-g.active
		}
	})
}

// A previous caller's timeout must not reject the next live waiter. Also
// exercise cancellation racing transfer of the active slot.
func TestAccessQueueDeadlineReuse(t *testing.T) {
	g := &accessGate{active: make(chan struct{}, 1), waiting: make(chan struct{}, 1), wait: 2 * time.Second}
	for i := 0; i < 15; i++ {
		g.active <- struct{}{}
		parent, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		if g.acquire(parent) {
			t.Fatal("parent deadline ignored")
		}
		cancel()
		if len(g.waiting) != 0 || len(g.active) != 1 {
			t.Fatal("timeout leaked a slot")
		}
		ctx, stop := context.WithCancel(t.Context())
		result := make(chan bool, 1)
		go func() { result <- g.acquire(ctx) }()
		deadline := time.Now().Add(time.Second)
		for len(g.waiting) == 0 {
			if time.Now().After(deadline) {
				stop()
				t.Fatal("request never entered queue")
			}
			time.Sleep(time.Millisecond)
		}
		cancelBeforeHandoff := i%2 == 0
		if cancelBeforeHandoff {
			stop()
		}
		<-g.active
		admitted := <-result
		stop()
		if admitted == cancelBeforeHandoff {
			t.Fatal("stale timer or cancelled admission")
		}
		if admitted {
			<-g.active
		}
		checkGateRecovery(t, g)
	}
}
