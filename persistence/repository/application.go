package repository

import (
	"database/sql"

	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// ProductApplication returns a zero profile when a product has not enabled
// secure access. A missing application key on the wire instead fails closed.
func (s Store) ProductApplication(productID uint) (model.AccessApplication, error) {
	var app model.AccessApplication
	err := s.db.Where("product_id = ?", productID).Limit(1).Find(&app).Error
	return app, err
}

func (s Store) Applications() ([]model.AccessApplication, error) {
	var rows []model.AccessApplication
	err := s.db.Find(&rows).Error
	return rows, err
}

func (s Store) CreateApplication(app *model.AccessApplication) error {
	return s.db.Create(app).Error
}

// RotateApplication replaces a profile only while the previous key is current.
func (s Store) RotateApplication(previous string, replacement *model.AccessApplication) (bool, error) {
	res := s.db.Model(&model.AccessApplication{}).
		Where("product_id = ? AND app_key = ?", replacement.ProductID, previous).Updates(replacement)
	return res.RowsAffected == 1, res.Error
}

// ResetApplicationCredentials is part of the same transaction as a key change.
// All bindings, including those with no live session, need a new seat epoch.
func (s Store) ResetApplicationCredentials(productID uint) error {
	return s.db.Model(&model.NodeLicenseBinding{}).Where("product_id = ?", productID).
		UpdateColumns(map[string]any{"control_token_hash": "", "session_token_hash": "", "session_expires_ns": 0,
			"seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch+1"), "recovery_hash": "", "recovery_until": 0}).Error
}

// PoolIdentity is comparable, but gives the caller no access to a connection.
type PoolIdentity struct{ pool *sql.DB }

// SingleSQLitePool identifies exactly the pool eligible for coalescing key
// lookups. Transactions must use their current connection without coalescing.
func (s Store) SingleSQLitePool() (PoolIdentity, bool) {
	pool, ok := s.db.Statement.ConnPool.(*sql.DB)
	if !ok || !s.IsSQLite() || pool.Stats().MaxOpenConnections != 1 {
		return PoolIdentity{}, false
	}
	return PoolIdentity{pool}, true
}

func (s Store) ApplicationByKey(key string) (model.AccessApplication, error) {
	var app model.AccessApplication
	err := s.db.Raw("SELECT product_id, app_key, signing_key, encryption_key FROM access_application WHERE app_key = ? LIMIT 1", key).
		Row().Scan(&app.ProductID, &app.AppKey, &app.SigningKey, &app.EncryptionKey)
	return app, err
}

// QueuedApplicationByKey stops sharing as soon as the connection is acquired,
// before starting the SELECT. Requests after a rotation see the new profile.
func (s Store) QueuedApplicationByKey(key string, onAcquired func()) (model.AccessApplication, error) {
	var app model.AccessApplication
	err := s.db.Connection(func(tx *gorm.DB) error {
		onAcquired()
		var err error
		app, err = Use(tx).ApplicationByKey(key)
		return err
	})
	return app, err
}
