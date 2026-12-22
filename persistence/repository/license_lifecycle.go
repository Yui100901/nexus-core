package repository

import (
	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// RequireLicense checks the live row without reading its key or entitlement.
func (s Store) RequireLicense(id uint) error {
	return s.db.Select("id").Where("id = ?", id).Take(&model.License{}).Error
}

// ForceLicenseOffline also fences heartbeats which passed preflight before
// this transaction and might commit after a later registration.
func (s Store) ForceLicenseOffline(id uint) (int64, error) {
	result := s.db.Model(&model.NodeLicenseBinding{}).
		Where("license_id = ? AND status = ? AND (license_forced_offline = ? OR recovery_until > 0)", id, entity.BindingStatusBound, false).
		UpdateColumns(map[string]any{
			"license_forced_offline": true, "device_serial": "", "recovery_hash": "", "recovery_until": 0,
			"session_token_hash": "", "session_expires_ns": 0,
			"seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch + 1"),
		})
	return result.RowsAffected, result.Error
}

// RevokeLicense updates only the lifecycle fields, preserving committed renewals.
func (s Store) RevokeLicense(id uint) (bool, error) {
	result := s.db.Model(&model.License{}).Where("id = ? AND status <> ?", id, entity.StatusRevoked).
		Updates(map[string]any{"status": entity.StatusRevoked, "lifecycle_version": gorm.Expr("lifecycle_version + 1")})
	return result.RowsAffected == 1, result.Error
}

func (s Store) RestoreLicense(id uint, version uint64, status entity.LicenseStatus) (bool, error) {
	result := s.db.Model(&model.License{}).
		Where("id = ? AND lifecycle_version = ? AND status = ?", id, version, entity.StatusRevoked).
		Updates(map[string]any{"status": status, "lifecycle_version": gorm.Expr("lifecycle_version + 1")})
	return result.RowsAffected == 1, result.Error
}

func (s Store) PatchLicense(id uint, patch entity.LicensePatch) (bool, error) {
	changes := make(map[string]any)
	if patch.MaxNodes != nil {
		changes["max_nodes"] = *patch.MaxNodes
	}
	if patch.MaxConcurrent != nil {
		changes["max_concurrent"] = *patch.MaxConcurrent
	}
	if patch.FeatureMask != nil {
		changes["feature_mask"] = *patch.FeatureMask
		// Entitlements and expiry are published under one version.
		changes["lifecycle_version"] = gorm.Expr("lifecycle_version + 1")
	}
	if patch.ClearRemark {
		changes["remark"] = nil
	} else if patch.Remark != nil {
		changes["remark"] = *patch.Remark
	}
	result := s.db.Model(&model.License{}).Where("id = ?", id).Updates(changes)
	return result.RowsAffected == 1, result.Error
}
