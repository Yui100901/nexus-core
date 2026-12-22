package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"nexus-core/internal/totp"
	"nexus-core/persistence/repository"
)

// PoolStats is the subset of database metrics exposed by the API.
type PoolStats struct {
	InUse        int
	WaitCount    int64
	WaitDuration time.Duration
}

func (r *Runtime) PoolStats() (PoolStats, bool) {
	stats, ok := repository.Use(r.db()).PoolStats()
	return PoolStats{InUse: stats.InUse, WaitCount: stats.WaitCount, WaitDuration: stats.WaitDuration}, ok
}

func (r *Runtime) CheckReady(ctx context.Context) error {
	return repository.Use(r.db()).CheckReady(ctx)
}

type OTPResult uint8

const (
	OTPRejected OTPResult = iota
	OTPThrottled
	OTPVerified
)

// VerifyAdminOTP charges the attempt before verifying the code. The attempt
// and the accepted step must persist even if the subsequent admin write fails.
func (r *Runtime) VerifyAdminOTP(ctx context.Context, seed []byte, code string, now time.Time) (OTPResult, error) {
	if len(seed) == 0 || len(code) != 6 {
		return OTPRejected, nil
	}
	db := r.db()
	if db == nil {
		return OTPRejected, ErrInternal("missing administrator database")
	}
	store := repository.Use(db.WithContext(ctx))
	id := sha256.Sum256(seed)
	key := hex.EncodeToString(id[:])
	allowed, err := store.ReserveOTPAttempt(key, now.Unix()/60, 5)
	if err != nil {
		return OTPRejected, err
	}
	if !allowed {
		return OTPThrottled, nil
	}
	step := totp.Match(seed, code, now)
	if step <= 0 {
		return OTPRejected, nil
	}
	claimed, err := store.ClaimOTP(key, step)
	if err != nil || !claimed {
		return OTPRejected, err
	}
	return OTPVerified, nil
}
