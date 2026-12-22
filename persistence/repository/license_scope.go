package repository

import (
	"nexus-core/persistence/model"

	"gorm.io/gorm/clause"
)

type LicenseScopeRow struct {
	ProductID  uint
	Mode       string
	Identifier *string
	Status     int
}

// Read the mode and its members in one snapshot. Splitting these reads
// could grant all services when the legacy allowlist is concurrently cleared.
func (s Store) LicenseScope(licenseID uint) ([]LicenseScopeRow, error) {
	var rows []LicenseScopeRow
	err := s.db.Model(&model.License{}).
		Select("license.product_id, license.service_scope_mode AS mode, scope_row.service_identifier AS identifier, scope_row.status").
		Joins("LEFT JOIN license_service_scope AS scope_row ON scope_row.license_id=license.id AND scope_row.deleted_at IS NULL").
		Where("license.id = ?", licenseID).Order("scope_row.service_identifier").Find(&rows).Error
	return rows, err
}

func (s Store) HasApplicableService(productID uint, status int, identifiers []string) (bool, error) {
	var count int64
	err := s.db.Model(&model.ControlService{}).Where("product_id IS NULL OR product_id = ?", productID).
		Where("status = ? AND identifier IN ?", status, identifiers).Count(&count).Error
	return count > 0, err
}

func (s Store) ApplicableServices(productID uint) ([]model.ControlService, error) {
	var rows []model.ControlService
	err := s.db.Select("identifier", "name", "product_id", "status").
		Where("product_id IS NULL OR product_id = ?", productID).Order("identifier").Find(&rows).Error
	return rows, err
}

func (s Store) LockLicenseForScope(id uint) error {
	return s.db.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("id = ?", id).First(&model.License{}).Error
}

func (s Store) SetLicenseScopeMode(id uint, mode string) error {
	return s.db.Model(&model.License{}).Where("id = ?", id).Update("service_scope_mode", mode).Error
}

// Soft-deleted rows still participate in the unique index.
func (s Store) ClearLicenseScopeMembers(id uint) error {
	return s.db.Unscoped().Where("license_id = ?", id).Delete(&model.LicenseServiceScope{}).Error
}

func (s Store) AddLicenseScopeMembers(members []model.LicenseServiceScope) error {
	return s.db.CreateInBatches(&members, 100).Error
}
