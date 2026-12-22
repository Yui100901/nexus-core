package repository

import (
	"errors"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s Store) cleanupQuery() *gorm.DB {
	return s.db.Model(&model.License{}).
		Select("id", "product_id", "status", "lifecycle_version", "expired_at", "updated_at").
		Order("id")
}

// VisitCleanupBatches streams decoded, credential-free candidates to the
// retention policy. A zero product ID selects all products. Do not retain rows.
func (s Store) VisitCleanupBatches(productID uint, size int, visit func([]model.License)) error {
	query := s.cleanupQuery().Where("status IN ?", []entity.LicenseStatus{entity.StatusActive, entity.StatusExpired, entity.StatusRevoked})
	if productID != 0 {
		query = query.Where("product_id = ?", productID)
	}
	var rows []model.License
	return query.FindInBatches(&rows, size, func(*gorm.DB, int) error {
		visit(rows)
		return nil
	}).Error
}

func (s Store) RemoveExpiredCleanupPreviews(now time.Time) error {
	return s.db.Where("expires_at < ?", now).Delete(&model.LicenseCleanupPreview{}).Error
}

func (s Store) SaveCleanupPreview(p *model.LicenseCleanupPreview) error {
	return s.db.Create(p).Error
}

func (s Store) LockCleanupPreview(id string) (*model.LicenseCleanupPreview, error) {
	var p model.LicenseCleanupPreview
	err := s.db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).First(&p).Error
	return &p, err
}

func (s Store) MarkCleanupExecuted(p *model.LicenseCleanupPreview, now time.Time) error {
	return s.db.Model(p).Update("executed_at", now).Error
}

func (s Store) LockCleanupCandidates(ids []uint) ([]model.License, error) {
	var rows []model.License
	err := s.cleanupQuery().Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Find(&rows).Error
	return rows, err
}

func (s Store) LockLicenseForArchive(id uint) (*model.License, error) {
	var row model.License
	err := s.db.Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id", "product_id", "status", "expired_at", "current_node_count").Where("id = ?", id).First(&row).Error
	return &row, err
}

func (s Store) RemoveArchivedBindingSecrets(ids []uint) error {
	return s.db.Model(&model.NodeLicenseBinding{}).Where("license_id IN ?", ids).Updates(map[string]any{
		"control_token_hash": "", "device_public": "", "device_serial": "", "recovery_hash": "", "recovery_until": 0,
		"session_token_hash": "", "session_expires_ns": 0,
		"seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch + 1"),
	}).Error
}

// ArchiveLicenses runs after credential and command invalidation within the
// caller's transaction. A mismatch rolls back the entire batch.
func (s Store) ArchiveLicenses(ids []uint) error {
	for _, rel := range []any{&model.NodeLicenseBinding{}, &model.LicenseProductScope{}, &model.LicenseServiceScope{}} {
		if err := s.db.Where("license_id IN ?", ids).Delete(rel).Error; err != nil {
			return err
		}
	}
	deletion := s.db.Where("id IN ?", ids).Delete(&model.License{})
	if deletion.Error != nil {
		return deletion.Error
	}
	if deletion.RowsAffected != int64(len(ids)) {
		return errors.New("license cleanup affected an unexpected number of rows")
	}
	return nil
}

func (s Store) ArchivedLicenses(id uint, offset, limit int) ([]model.License, error) {
	query := s.db.Unscoped().Where("deleted_at IS NOT NULL")
	if id != 0 {
		query = query.Where("id = ?", id)
	}
	var rows []model.License
	err := query.Select("id", "product_id", "license_key", "status", "expired_at", "deleted_at").
		Order("deleted_at DESC, id DESC").Offset(offset).Limit(limit).Find(&rows).Error
	return rows, err
}

func (s Store) ArchivedLicenseRenewals(id uint, offset, limit int) ([]model.LicenseRenewal, error) {
	archived := s.db.Unscoped().Model(&model.License{}).Select("id").Where("id = ? AND deleted_at IS NOT NULL", id)
	var rows []model.LicenseRenewal
	err := s.db.Select("operation_id", "extra_hours", "created_at").Where("license_id IN (?)", archived).
		Order("created_at DESC, operation_id").Offset(offset).Limit(limit).Find(&rows).Error
	return rows, err
}
