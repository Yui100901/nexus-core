package service

import (
	"context"
	"errors"
	"sync"

	"nexus-core/persistence/repository"
	"nexus-core/secureaccess"

	"gorm.io/gorm"
)

// Only requests waiting for the same SQLite connection can share this read.
// The key is removed BEFORE the SELECT, so a later request (including one
// following a key rotation) can never reuse an earlier snapshot.
type applicationReadKey struct {
	pool   repository.PoolIdentity
	appKey string
}

type applicationRead struct {
	done    chan struct{}
	profile secureaccess.Profile
	err     error
	retry   bool
}

var errLookupAborted = errors.New("application lookup aborted")

var pendingApplications sync.Map // applicationReadKey -> *applicationRead

func readApplication(ctx context.Context, db *gorm.DB, appKey string) (secureaccess.Profile, error) {
	store := repository.Use(db.WithContext(ctx))
	pool, ok := store.SingleSQLitePool()
	if !ok {
		app, err := store.ApplicationByKey(appKey)
		return applicationProfile(app), err
	}
	key := applicationReadKey{pool, appKey}
	for {
		if err := ctx.Err(); err != nil {
			return secureaccess.Profile{}, err
		}
		read := &applicationRead{done: make(chan struct{})}
		other, waiting := pendingApplications.LoadOrStore(key, read)
		if !waiting {
			return read.execute(ctx, store, key)
		}
		read = other.(*applicationRead)
		select {
		case <-ctx.Done():
			return secureaccess.Profile{}, ctx.Err()
		case <-read.done:
			if err := ctx.Err(); err != nil {
				return secureaccess.Profile{}, err
			}
			// Cancellation of the request acquiring the connection must
			// not cancel other callers. Only the public lookup is retried.
			if read.retry {
				continue
			}
			return read.profile, read.err
		}
	}
}

func (r *applicationRead) execute(ctx context.Context, store repository.Store, key applicationReadKey) (secureaccess.Profile, error) {
	// Use the existing caller and its deadline, never a background worker.
	// Wake peers even if the pool cannot supply a connection.
	defer close(r.done)
	defer pendingApplications.CompareAndDelete(key, r)
	r.err = errLookupAborted
	app, err := store.QueuedApplicationByKey(key.appKey, func() { pendingApplications.Delete(key) })
	r.profile, r.err = applicationProfile(app), err
	if err := ctx.Err(); err != nil {
		r.retry = r.err != nil
		return secureaccess.Profile{}, err
	}
	return r.profile, r.err
}
