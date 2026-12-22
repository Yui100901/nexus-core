package api

import (
	"database/sql"
	"log"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Only numeric, aggregate measurements. Never retain request IDs, credentials,
// messages, device identities or errors from the protocol or the database.
const timingWindow = 1000

type accessSample struct {
	start, enter, open, business time.Time
}

type accessTotals struct {
	requests, admitted, opened, processed int
	queue, open, business, seal           time.Duration
}

type accessTiming struct {
	mu       sync.Mutex
	totals   accessTotals
	db       *sql.DB
	previous sql.DBStats
	logf     func(string, ...any)
}

func newAccessTiming(database *gorm.DB) *accessTiming {
	t := &accessTiming{logf: log.Printf}
	if database != nil {
		if pool, err := database.DB(); err == nil {
			t.db = pool
			t.previous = pool.Stats()
		}
	}
	return t
}

func (t *accessTiming) add(sample accessSample, end time.Time) {
	t.mu.Lock()
	a := &t.totals
	a.requests++
	if !sample.enter.IsZero() {
		a.admitted++
		a.queue += sample.enter.Sub(sample.start)
	}
	if !sample.open.IsZero() {
		a.opened++
		a.open += sample.open.Sub(sample.enter)
	}
	if !sample.business.IsZero() {
		a.processed++
		a.business += sample.business.Sub(sample.open)
		a.seal += end.Sub(sample.business)
	}
	if a.requests < timingWindow {
		t.mu.Unlock()
		return
	}
	window := *a
	*a = accessTotals{}
	var waits int64
	var duration time.Duration
	if t.db != nil {
		current := t.db.Stats()
		waits = current.WaitCount - t.previous.WaitCount
		duration = current.WaitDuration - t.previous.WaitDuration
		t.previous = current
	}
	t.mu.Unlock()

	avg := func(total time.Duration, n int) int64 { return total.Microseconds() / int64(max(1, n)) }
	t.logf("access_timing requests=%d admitted=%d opened=%d processed=%d queue_us=%d open_us=%d business_us=%d seal_us=%d db_wait_count=%d db_wait_us=%d",
		window.requests, window.admitted, window.opened, window.processed,
		avg(window.queue, window.admitted), avg(window.open, window.opened),
		avg(window.business, window.processed), avg(window.seal, window.processed),
		waits, duration.Microseconds())
}
