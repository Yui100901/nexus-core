package service

import (
	"context"
	"sync"
	"time"

	"nexus-core/global"
	"nexus-core/monitor"

	"gorm.io/gorm"
)

const (
	heartbeatInterval = time.Minute
	seatTimeout       = 2 * heartbeatInterval
)

// Heartbeats share the read lock from authorization through admission. A
// revocation or unbind takes the write lock before opening its transaction,
// so a heartbeat using stale authorization cannot resurrect a released seat.
// Always acquire this lock before a database connection or an admission lock.
var seatLifecycle sync.RWMutex

// A bounded set of locks serializes the last-seat check, persistence and
// publication for each license without blocking unrelated timer processing.
var seatAdmissions [256]sync.Mutex

type seatMatch func(*monitor.OnlineNodeKey) bool

func licenseSeats(id uint) seatMatch {
	return func(key *monitor.OnlineNodeKey) bool { return key.LicenseID == id }
}

func nodeSeats(id uint) seatMatch {
	return func(key *monitor.OnlineNodeKey) bool { return key.NodeID == id }
}

func releaseAfterCommit(ctx context.Context, match seatMatch, change func(*gorm.DB) error) error {
	seatLifecycle.Lock()
	defer seatLifecycle.Unlock()
	if err := global.DB.WithContext(ctx).Transaction(change); err != nil {
		return err
	}
	if match != nil {
		monitor.GlobalMonitor.ReleaseMatching(match)
	}
	return nil
}
