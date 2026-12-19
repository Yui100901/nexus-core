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

// Lock order: lifecycle barrier, license, optional device code, then transaction.
// A detached lookup may supply an ID, never the authorization snapshot. Node,
// product and bulk changes take the exclusive barrier because they span licenses.
// A single-license change and its monitor update need only the shared barrier
// plus the same license slot as heartbeat admission.
var seatLifecycle sync.RWMutex

// Fixed stripes bound memory even with untrusted device codes. Waiting for a
// busy slot can be cancelled without tying up a connection from the SQL pool.
type lifecycleSlots [256]chan struct{}

func newLifecycleSlots() *lifecycleSlots {
	slots := new(lifecycleSlots)
	for i := range slots {
		slots[i] = make(chan struct{}, 1)
	}
	return slots
}

func (s *lifecycleSlots) acquire(ctx context.Context, key uint) (func(), error) {
	slot := s[key%uint(len(s))]
	select {
	case slot <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-slot
			return nil, err
		}
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var seatAdmissions = newLifecycleSlots()

func lockLicense(ctx context.Context, id uint) (func(), error) {
	seatLifecycle.RLock()
	release, err := seatAdmissions.acquire(ctx, id)
	if err != nil {
		seatLifecycle.RUnlock()
		return nil, err
	}
	return func() {
		release()
		seatLifecycle.RUnlock()
	}, nil
}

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
	return commitSeatChange(ctx, match, change)
}

func changeLicenseSeats(ctx context.Context, id uint, match seatMatch, change func(*gorm.DB) error) error {
	unlock, err := lockLicense(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	return commitSeatChange(ctx, match, change)
}

func commitSeatChange(ctx context.Context, match seatMatch, change func(*gorm.DB) error) error {
	if err := global.DB.WithContext(ctx).Transaction(change); err != nil {
		return err
	}
	if match != nil {
		monitor.GlobalMonitor.ReleaseMatching(match)
	}
	return nil
}
