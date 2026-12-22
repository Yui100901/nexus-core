package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s Store) LockBindingLicense(id uint) (*model.License, error) {
	return firstByID[model.License](s.db.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}), id)
}

func (s Store) ActivateBoundLicense(license *entity.License) (bool, error) {
	res := s.db.Model(&model.License{}).
		Where("id = ? AND lifecycle_version = ? AND status = ?", license.ID, license.LifecycleVersion, entity.StatusInactive).
		Updates(map[string]any{
			"activated_at":      license.ActivatedAt,
			"expired_at":        license.ExpiredAt,
			"status":            int(license.Status),
			"lifecycle_version": gorm.Expr("lifecycle_version + 1"),
		})
	return res.RowsAffected == 1, res.Error
}

func (s Store) NodeBinding(nodeID, licenseID uint) (model.NodeLicenseBinding, error) {
	var row model.NodeLicenseBinding
	err := s.db.Where("node_id = ? AND license_id = ?", nodeID, licenseID).First(&row).Error
	return row, err
}

// EnrollmentBinding also sees an archived pair occupying the unique key.
func (s Store) EnrollmentBinding(nodeID, licenseID uint) (model.NodeLicenseBinding, error) {
	return Use(s.db.Unscoped()).NodeBinding(nodeID, licenseID)
}

func (s Store) InsertBinding(binding *model.NodeLicenseBinding) error {
	return s.db.Create(binding).Error
}

func (s Store) ActiveNodeBindings(nodeID uint) ([]model.NodeLicenseBinding, error) {
	var bindings []model.NodeLicenseBinding
	err := s.db.Where("node_id = ? AND status = ?", nodeID, entity.BindingStatusBound).Find(&bindings).Error
	return bindings, err
}

func (s Store) CountBoundNodes(licenseID uint) (int, error) {
	var n int64
	err := s.db.Model(&model.NodeLicenseBinding{}).Where("license_id = ? AND status = ?", licenseID, entity.BindingStatusBound).Count(&n).Error
	return int(n), err
}

func (s Store) SetBoundNodeCount(licenseID uint, n int) error {
	return s.db.Model(&model.License{}).Where("id = ?", licenseID).Update("current_node_count", n).Error
}

func (s Store) ReserveNodeSlot(licenseID uint) (bool, error) {
	res := s.db.Model(&model.License{}).
		Where("id = ? AND (max_nodes = 0 OR current_node_count < max_nodes)", licenseID).
		Update("current_node_count", gorm.Expr("current_node_count + ?", 1))
	return res.RowsAffected == 1, res.Error
}

func (s Store) ReleaseNodeSlot(licenseID uint) error {
	return s.db.Model(&model.License{}).Where("id = ?", licenseID).
		Update("current_node_count", gorm.Expr("CASE WHEN current_node_count > 0 THEN current_node_count - 1 ELSE 0 END")).Error
}

func (s Store) DetachBindingCapabilities(bindingID uint, disabled int) error {
	return s.db.Model(&model.NodeServiceCapability{}).Where("binding_id = ?", bindingID).
		Updates(map[string]any{"binding_id": 0, "status": disabled}).Error
}

// Unbind and re-enroll discard the previous device's credentials. The
// license-level sign-out flag may only be cleared by authorized recovery.
func clearedBindingAccess() map[string]any {
	return map[string]any{
		"control_token_hash": "",
		"device_public":      "",
		"device_serial":      "",
		"recovery_hash":      "",
		"recovery_until":     0,
		"session_token_hash": "",
		"session_expires_ns": 0,
		"seat_until_ns":      0,
	}
}

func (s Store) RebindDevice(bindingID, productID uint, at time.Time) (bool, error) {
	changes := clearedBindingAccess()
	changes["deleted_at"] = nil
	changes["product_id"] = productID
	changes["status"] = entity.BindingStatusBound
	changes["is_bound"] = true
	changes["bound_at"] = at
	changes["unbound_at"] = nil
	changes["seat_epoch"] = gorm.Expr("seat_epoch + 1")
	changes["updated_at"] = at
	res := s.db.Unscoped().Model(&model.NodeLicenseBinding{}).
		Where("id = ? AND (deleted_at IS NOT NULL OR status = ?)", bindingID, entity.BindingStatusUnbound).
		Updates(changes)
	return res.RowsAffected == 1, res.Error
}

func unbindFields(at time.Time) map[string]any {
	changes := clearedBindingAccess()
	changes["status"] = entity.BindingStatusUnbound
	changes["is_bound"] = false
	changes["unbound_at"] = at
	return changes
}

func (s Store) UnbindLicense(licenseID uint, at time.Time) error {
	return s.db.Model(&model.NodeLicenseBinding{}).
		Where("license_id = ? AND status = ?", licenseID, entity.BindingStatusBound).
		Updates(unbindFields(at)).Error
}

func (s Store) UnbindDevice(bindingID uint, at time.Time) error {
	return s.db.Model(&model.NodeLicenseBinding{}).Where("id = ?", bindingID).Updates(unbindFields(at)).Error
}

func (s Store) DeleteNodeBindings(nodeID uint) error {
	return s.db.Where("node_id = ?", nodeID).Delete(&model.NodeLicenseBinding{}).Error
}

func (s Store) DeleteInactiveNodeBindings(ids []uint) error {
	return s.db.Where("node_id IN ? AND status = ?", ids, entity.BindingStatusUnbound).Delete(&model.NodeLicenseBinding{}).Error
}
