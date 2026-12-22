package service

import (
	"context"
	"time"

	"nexus-core/monitor"

	"gorm.io/gorm"
)

const (
	heartbeatInterval = time.Minute
	seatTimeout       = 2 * heartbeatInterval
)

type seatMatch func(*monitor.OnlineNodeKey) bool

func licenseSeats(id uint) seatMatch {
	return func(key *monitor.OnlineNodeKey) bool { return key.LicenseID == id }
}

func nodeSeats(id uint) seatMatch {
	return func(key *monitor.OnlineNodeKey) bool { return key.NodeID == id }
}

func (r *Runtime) releaseAfterCommit(ctx context.Context, match seatMatch, change func(*gorm.DB) error) error {
	unlock := r.locks().LockExclusive()
	defer unlock()
	return r.commitSeatChange(ctx, match, change)
}

func (r *Runtime) changeLicenseSeats(ctx context.Context, id uint, match seatMatch, change func(*gorm.DB) error) error {
	unlock, err := r.locks().LockLicense(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	return r.commitSeatChange(ctx, match, change)
}

func (r *Runtime) commitSeatChange(ctx context.Context, match seatMatch, change func(*gorm.DB) error) error {
	if err := r.db().WithContext(ctx).Transaction(change); err != nil {
		return err
	}
	if match != nil {
		r.monitor().ReleaseMatching(match)
	}
	return nil
}
