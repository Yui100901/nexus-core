// Package repository implements the query and mutation boundary. A Store
// borrows either a request-scoped database handle or the current transaction.
// It never opens another connection pool or commits its caller's transaction.
package repository

import (
	"context"
	"database/sql"
	"errors"

	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// Store is a small value, safe to pass along with the operation it belongs to.
// Do not retain a transaction-backed Store beyond its transaction callback.
type Store struct {
	db *gorm.DB
}

// Use binds the exact handle including its context, transaction and plugins.
// Use db.WithContext(ctx) at the request boundary and Use(tx) inside a transaction.
func Use(db *gorm.DB) Store { return Store{db: db} }

// Context returns the request context already attached to this transaction.
func (s Store) Context() context.Context { return s.db.Statement.Context }

func (s Store) IsSQLite() bool { return s.db.Dialector.Name() == "sqlite" }

// LicenseKeyHint works for both historical keys and protected rows. Only
// the persistence layer needs to know how hints are encoded at rest.
func LicenseKeyHint(key string) string { return licensekey.Hint(key) }

// Page is applied after service-specific defaults and upper bounds.
type Page struct{ Limit, Offset int }

func (p Page) apply(db *gorm.DB) *gorm.DB {
	if p.Limit > 0 {
		db = db.Limit(p.Limit)
	}
	if p.Offset > 0 {
		db = db.Offset(p.Offset)
	}
	return db
}

// IsNotFound covers both ORM lookups and optimized single-row projections.
func IsNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, sql.ErrNoRows)
}

// Lookups return gorm.ErrRecordNotFound for a missing or soft-deleted row.
// Even zero must be a predicate, never an unconstrained First.
func firstByID[T any](db *gorm.DB, id uint) (*T, error) {
	var row T
	if err := db.Where("id = ?", id).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (s Store) LicenseByID(id uint) (*model.License, error) {
	return firstByID[model.License](s.db, id)
}

func (s Store) LicenseByKey(key string) (*model.License, error) {
	var row model.License
	if err := s.db.Where("license_key = ?", licensekey.Storage(s.db, key)).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (s Store) NodeByID(id uint) (*model.Node, error) {
	return firstByID[model.Node](s.db, id)
}

func (s Store) NodeByDeviceCode(code string) (*model.Node, error) {
	var row model.Node
	if err := s.db.Where("device_code = ?", code).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (s Store) ProductByID(id uint) (*model.Product, error) {
	return firstByID[model.Product](s.db, id)
}

func (s Store) ProductExists(id uint) (bool, error) {
	_, err := firstByID[model.Product](s.db.Select("id"), id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s Store) CreateNode(node *model.Node) error {
	return s.db.Create(node).Error
}

func (s Store) CreateLicense(row *model.License) error {
	raw := row.LicenseKey
	row.LicenseKey = licensekey.Storage(s.db, raw)
	defer func() { row.LicenseKey = raw }()
	return s.db.Create(row).Error
}

func (s Store) CreateLicenses(rows []model.License) error {
	raw := make([]string, len(rows))
	for i := range rows {
		raw[i] = rows[i].LicenseKey
		rows[i].LicenseKey = licensekey.Storage(s.db, raw[i])
	}
	defer func() {
		for i := range rows {
			rows[i].LicenseKey = raw[i]
		}
	}()
	return s.db.CreateInBatches(&rows, 100).Error
}
