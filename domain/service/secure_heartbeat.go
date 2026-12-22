package service

import (
	"context"
	"time"

	"nexus-core/persistence/repository"

	"gorm.io/gorm"
)

// SecureHeartbeat consumes the proof exactly once. Shared seats keep their own
// writer lock and the original independent replay claim.
func (s *AccessService) SecureHeartbeat(ctx context.Context, device string, product uint, version string) (*HeartbeatResult, error) {
	p := proofOf(ctx)
	if p == nil || p.opened.Request.Op != "heartbeat" {
		return nil, invalidDevice()
	}
	token := p.opened.Request.Token
	if token == "" || s.rt.databaseSeatsEnabled() || !repository.Use(s.rt.db()).IsSQLite() {
		if err := s.AcceptProof(ctx, product, device); err != nil {
			return nil, err
		}
		return s.HeartbeatSession(ctx, device, product, version, token)
	}
	if err := s.verifyDeviceProof(ctx, product, device); err != nil {
		return nil, err
	}
	b, err := s.confirmSignedHeartbeat(ctx, p, device, product, version)
	if err != nil {
		return nil, err
	}
	return s.heartbeatResult(ctx, b, token)
}

func (s *AccessService) confirmSignedHeartbeat(ctx context.Context, p *deviceProof, device string, product uint, version string) (*confirmedHeartbeat, error) {
	// A verified certificate supplies the lock identity only. No database
	// connection is held while waiting. Re-read the live product, session and
	// grant in the transaction, and demand the same license under that lock.
	req := p.opened.Request
	// Cancellation while waiting for the slot and an SQLite transaction-wide
	// rollback must consume the ID as well. Retry only the claim, never writes
	// to the session or the seat. A storage outage still fails closed.
	consumeOnFailure := func(original error) error {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := s.claimProof(s.rt.db().WithContext(saveCtx), req); err != nil && ErrorKindOf(err) != ErrorKindConflict {
			return err
		}
		return original
	}
	unlock, err := s.rt.locks().LockLicense(ctx, p.cert.LicenseID)
	if err != nil {
		return nil, consumeOnFailure(err)
	}
	defer unlock()
	claimed := false
	var b *confirmedHeartbeat
	var denied error
	// A client disconnect must not roll back the request ID after admission.
	// Bound the independent commit, and stop business writes on cancellation.
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	err = s.rt.db().WithContext(commitCtx).Transaction(func(tx *gorm.DB) error {
		if err := s.claimProof(tx, req); err != nil {
			return err
		}
		claimed = true
		if denied = ctx.Err(); denied != nil {
			return nil
		}
		lookup, snapshot, err := readSignedHeartbeat(commitCtx, tx, product, version, device, req.Token)
		if err != nil {
			denied = WrapInternal("read signed heartbeat", err)
			return nil
		}
		id, err := validateHeartbeatLookup(commitCtx, tx, lookup, version, "", req.Token)
		if err != nil {
			denied = err
			return nil
		}
		if id != p.cert.LicenseID {
			denied = invalidDevice()
			return nil
		}
		// Persist the replay claim even for rejected requests. A later node
		// failure must undo the session update without undoing the claim.
		store := repository.Use(tx)
		if err := store.MarkHeartbeatWrites(); err != nil {
			return err
		}
		b, denied = s.admitHeartbeatSnapshot(ctx, tx, snapshot, product, device, "", req.Token, true)
		if denied == nil {
			denied = ctx.Err()
		}
		if denied != nil {
			return store.RollbackHeartbeatWrites()
		}
		return nil // COMMIT releases the SQLite savepoint.
	})
	if err != nil && claimed {
		return nil, consumeOnFailure(err)
	}
	if err != nil {
		return nil, err
	}
	if denied != nil {
		return nil, denied
	}
	s.publishSeat(b)
	return b, nil
}
