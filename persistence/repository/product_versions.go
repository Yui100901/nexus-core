package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm/clause"
)

func (s Store) CreateProductVersion(row *model.ProductVersion) error {
	return s.db.Create(row).Error
}

func (s Store) ProductVersions(productID uint) ([]model.ProductVersion, error) {
	var rows []model.ProductVersion
	err := s.db.Where("product_id = ?", productID).Find(&rows).Error
	return rows, err
}

// ProductVersionsByProducts loads a whole page in one query, with stable
// display order for each product. An empty selection must not scan all rows.
func (s Store) ProductVersionsByProducts(productIDs []uint) ([]model.ProductVersion, error) {
	if len(productIDs) == 0 {
		return nil, nil
	}
	var rows []model.ProductVersion
	err := s.db.Where("product_id IN ?", productIDs).
		Order("product_id ASC, release_date ASC, id ASC").Find(&rows).Error
	return rows, err
}

func (s Store) ProductVersionCodeExists(productID uint, code string) (bool, error) {
	// Limit the duplicate check to the unique product/version index.
	var row model.ProductVersion
	result := s.db.Select("id").Where("product_id = ? AND version_code = ?", productID, code).Limit(1).Find(&row)
	return result.RowsAffected > 0, result.Error
}

func (s Store) ProductVersionForUpdate(id uint) (*model.ProductVersion, error) {
	return firstByID[model.ProductVersion](s.db.Clauses(clause.Locking{Strength: "UPDATE"}), id)
}

func (s Store) OwnedProductVersionForUpdate(productID, id uint) (*model.ProductVersion, error) {
	return firstByID[model.ProductVersion](s.db.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("product_id = ?", productID), id)
}

func (s Store) ProductVersionByID(productID, id uint) (*model.ProductVersion, error) {
	return firstByID[model.ProductVersion](s.db.Where("product_id = ?", productID), id)
}

func (s Store) ScheduleProductVersion(id uint, at time.Time) error {
	return s.db.Model(&model.ProductVersion{}).
		Where("id = ? AND status = ?", id, entity.VersionStatusUnreleased).
		Update("release_date", at.UTC()).Error
}

// PublishProductVersion reports whether this transaction won the transition.
func (s Store) PublishProductVersion(productID, id uint, at time.Time) (bool, error) {
	result := s.db.Model(&model.ProductVersion{}).
		Where("id = ? AND product_id = ? AND status = ?", id, productID, entity.VersionStatusUnreleased).
		Updates(map[string]any{"status": entity.VersionStatusAvailable, "release_date": at.UTC()})
	return result.RowsAffected == 1, result.Error
}

// SQLite orders historical offset DATETIME text by wall clock. Project only
// the schedule metadata, and let the domain compare instants in Go.
func (s Store) ScheduledProductVersions(now time.Time) ([]entity.Version, error) {
	query := s.db.Model(&model.ProductVersion{}).Select("id", "release_date", "status").
		Where("status = ? AND release_date IS NOT NULL", entity.VersionStatusUnreleased)
	if s.db.Dialector.Name() != "sqlite" {
		query = query.Where("release_date <= ?", now.UTC())
	}
	var versions []entity.Version
	err := query.Find(&versions).Error
	return versions, err
}

func (s Store) DeprecateProductVersion(id uint) error {
	return s.db.Model(&model.ProductVersion{}).Where("id = ?", id).
		Update("status", entity.VersionStatusDeprecated).Error
}

func (s Store) DeleteProductVersion(version *model.ProductVersion) error {
	return s.db.Delete(version).Error
}

func (s Store) DeleteProductVersions(productID uint) error {
	return s.db.Where("product_id = ?", productID).Delete(&model.ProductVersion{}).Error
}
