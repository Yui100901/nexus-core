package repository

import (
	"context"
	"database/sql"
	"errors"

	"nexus-core/persistence/model"
)

func (s Store) pool() (*sql.DB, error) {
	if s.db == nil {
		return nil, errors.New("missing application database")
	}
	return s.db.DB()
}

func (s Store) PoolStats() (sql.DBStats, bool) {
	pool, err := s.pool()
	if err != nil {
		return sql.DBStats{}, false
	}
	return pool.Stats(), true
}

// A probe must not race changes to business data or depend on issued licenses.
// Even an empty installation has all of these tables. The no-op write acquires
// SQLite's writer lock and fails on a read-only connection. Never commit it.
func (s Store) CheckReady(ctx context.Context) error {
	db, err := s.pool()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE license SET id = id WHERE 0"); err != nil {
		return err
	}
	var rows int
	err = tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT id FROM product) +
 EXISTS(SELECT id FROM node_license_binding) +
 EXISTS(SELECT product_id FROM access_application) +
 EXISTS(SELECT id FROM access_nonce)`).Scan(&rows)
	if err != nil {
		return err
	}
	return tx.Rollback()
}

// ReserveOTPAttempt updates the per-seed attempt budget in a single statement.
// Never refund a failed attempt, including across process restarts.
func (s Store) ReserveOTPAttempt(key string, window int64, maxAttempts int) (bool, error) {
	res := s.db.Exec(`INSERT INTO admin_otp (key_id, window, attempts) VALUES (?, ?, 1)
		ON CONFLICT(key_id) DO UPDATE SET
		    attempts = CASE WHEN window < excluded.window THEN 1 ELSE attempts + 1 END,
		    window = excluded.window
		WHERE window < excluded.window OR (window = excluded.window AND attempts < ?)`, key, window, maxAttempts)
	return res.RowsAffected == 1, res.Error
}

func (s Store) ClaimOTP(key string, step int64) (bool, error) {
	res := s.db.Model(&model.AdminOTP{}).Where("key_id = ? AND last_step < ?", key, step).Update("last_step", step)
	return res.RowsAffected == 1, res.Error
}
