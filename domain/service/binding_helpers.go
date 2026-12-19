package service

import (
	"context"
	"errors"
	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"time"

	"gorm.io/gorm"
)

func bindNodeToLicense(ctx context.Context, tx *gorm.DB, nodeID uint, license *entity.License, productID uint) (bool, error) {
	var binding model.NodeLicenseBinding
	// The pair is unique even for legacy soft-deleted rows. Only a live,
	// bound row is an idempotent registration.
	err := tx.WithContext(ctx).Unscoped().
		Where("node_id = ? AND license_id = ?", nodeID, license.ID).
		First(&binding).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, WrapInternal("get binding failed", err)
	}
	if err == nil && !binding.DeletedAt.Valid && binding.Status == int(entity.BindingStatusBound) {
		return false, nil
	}

	if binding.DeletedAt.Valid {
		// Older versions could leave the cached count out of sync with a
		// hidden binding. Repair only this license before checking its limit.
		var live int64
		if err := tx.Model(&model.NodeLicenseBinding{}).
			Where("license_id = ? AND status = ?", license.ID, entity.BindingStatusBound).Count(&live).Error; err != nil {
			return false, WrapInternal("count active bindings failed", err)
		}
		if int(live) != license.CurrentNodeCount {
			if err := tx.Model(&model.License{}).Where("id = ?", license.ID).Update("current_node_count", live).Error; err != nil {
				return false, WrapInternal("repair license node count failed", err)
			}
			license.CurrentNodeCount = int(live)
		}
	}

	if err := incrementLicenseNodeCount(ctx, tx, license.ID); err != nil {
		return false, err
	}

	now := time.Now()
	if errors.Is(err, gorm.ErrRecordNotFound) {
		binding = model.NodeLicenseBinding{
			NodeID:    nodeID,
			LicenseID: license.ID,
			ProductID: productID,
			Status:    int(entity.BindingStatusBound),
			IsBound:   true,
			BoundAt:   &now,
		}
		if err := tx.WithContext(ctx).Create(&binding).Error; err != nil {
			return false, WrapInternal("create binding failed", err)
		}
	} else {
		// A new enrollment may reuse a binding row. Never inherit an old
		// endpoint or outstanding command from the previous enrollment.
		if err := tx.WithContext(ctx).Model(&model.NodeServiceCapability{}).Where("binding_id = ?", binding.ID).
			Updates(map[string]interface{}{"binding_id": 0, "status": NodeCapabilityStatusDisabled}).Error; err != nil {
			return false, WrapInternal("clear previous control capability failed", err)
		}
		if err := tx.WithContext(ctx).Model(&model.ControlCommand{}).
			Where("binding_id = ? AND status IN ?", binding.ID, []int{ControlCommandStatusPending, ControlCommandStatusSent, ControlCommandStatusRunning}).
			Update("binding_id", 0).Error; err != nil {
			return false, WrapInternal("clear previous control command failed", err)
		}
		result := tx.WithContext(ctx).Unscoped().Model(&model.NodeLicenseBinding{}).
			Where("id = ? AND (deleted_at IS NOT NULL OR status = ?)", binding.ID, entity.BindingStatusUnbound).
			Updates(map[string]interface{}{
				"deleted_at":         nil,
				"product_id":         productID,
				"status":             entity.BindingStatusBound,
				"is_bound":           true,
				"bound_at":           &now,
				"unbound_at":         nil,
				"seat_until_ns":      0,
				"seat_epoch":         gorm.Expr("seat_epoch + 1"),
				"control_token_hash": "",
				"session_token_hash": "",
				"session_expires_ns": 0,
				"updated_at":         now,
			})
		if result.Error != nil {
			return false, WrapInternal("update binding failed", result.Error)
		}
		if result.RowsAffected != 1 {
			return false, accessDenied(ErrorKindConflict, "registration_changed", "binding changed, retry registration")
		}
	}

	license.CurrentNodeCount++
	return true, nil
}

func incrementLicenseNodeCount(ctx context.Context, tx *gorm.DB, licenseID uint) error {
	result := tx.WithContext(ctx).Model(&model.License{}).
		Where("id = ? AND (max_nodes = 0 OR current_node_count < max_nodes)", licenseID).
		Update("current_node_count", gorm.Expr("current_node_count + ?", 1))
	if result.Error != nil {
		return WrapInternal("update license node count failed", result.Error)
	}
	if result.RowsAffected == 0 {
		return accessDenied(ErrorKindConflict, "binding_limit_reached", "license has reached max nodes")
	}
	return nil
}

func decrementLicenseNodeCount(ctx context.Context, tx *gorm.DB, licenseID uint) error {
	return tx.WithContext(ctx).Model(&model.License{}).
		Where("id = ?", licenseID).
		Update("current_node_count", gorm.Expr("CASE WHEN current_node_count > 0 THEN current_node_count - 1 ELSE 0 END")).Error
}

func resetLicenseNodeCount(ctx context.Context, tx *gorm.DB, licenseID uint) error {
	return tx.WithContext(ctx).Model(&model.License{}).
		Where("id = ?", licenseID).
		Update("current_node_count", 0).Error
}
