package service

import (
	"context"
	"database/sql"
	"sync"

	"nexus-core/secureaccess"

	"gorm.io/gorm"
)

// Only requests waiting for the same SQLite connection can share this read.
// The key is removed BEFORE the SELECT, so a later request (including one
// following a key rotation) can never reuse an earlier snapshot.
type applicationReadKey struct {
	pool   *sql.DB
	appKey string
}

type applicationRead struct {
	done    chan struct{}
	profile secureaccess.Profile
	err     error
	retry   bool
}

var pendingApplications sync.Map // applicationReadKey -> *applicationRead

func queryApplication(db *gorm.DB, key string) (secureaccess.Profile, error) {
	var p secureaccess.Profile
	err := db.Raw("SELECT product_id, app_key, signing_key, encryption_key FROM access_application WHERE app_key = ? LIMIT 1", key).
		Row().Scan(&p.ProductID, &p.AppKey, &p.SigningKey, &p.EncryptionKey)
	return p, err
}

func readApplication(ctx context.Context, db *gorm.DB, appKey string) (secureaccess.Profile, error) {
	db = db.WithContext(ctx)
	pool, ok := db.Statement.ConnPool.(*sql.DB)
	if !ok || db.Dialector.Name() != "sqlite" || pool.Stats().MaxOpenConnections != 1 {
		return queryApplication(db, appKey)
	}
	key := applicationReadKey{pool, appKey}
	for {
		if err := ctx.Err(); err != nil {
			return secureaccess.Profile{}, err
		}
		read := &applicationRead{done: make(chan struct{})}
		other, waiting := pendingApplications.LoadOrStore(key, read)
		if !waiting {
			return read.execute(db, key)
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

func (r *applicationRead) execute(db *gorm.DB, key applicationReadKey) (secureaccess.Profile, error) {
	// Use the existing caller and its deadline, never a background worker.
	// Wake peers even if the pool cannot supply a connection.
	defer close(r.done)
	defer pendingApplications.CompareAndDelete(key, r)
	r.err = sql.ErrConnDone
	r.err = db.Connection(func(tx *gorm.DB) error {
		pendingApplications.Delete(key)
		var err error
		r.profile, err = queryApplication(tx, key.appKey)
		return err
	})
	if err := db.Statement.Context.Err(); err != nil {
		r.retry = r.err != nil
		return secureaccess.Profile{}, err
	}
	return r.profile, r.err
}
