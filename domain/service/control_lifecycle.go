package service

import (
	"context"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func inFlightCommands(db *gorm.DB) *gorm.DB {
	return db.Model(&model.ControlCommand{}).
		Where("status IN ? AND completed_at IS NULL", []int{
			ControlCommandStatusPending, ControlCommandStatusSent, ControlCommandStatusRunning,
		})
}

// Call inside the transaction that permanently retires the binding. Detach
// outstanding commands before its ID can be reused. Keep payloads, results,
// sent_at and execution history intact. A terminal receipt always wins if
// it committed first, even when the command was selected before that commit.
func invalidateControlCommands(tx *gorm.DB, condition string, args ...any) error {
	var commands []model.ControlCommand
	now := time.Now()
	return inFlightCommands(tx).Where(condition, args...).
		Select("id", "node_id", "binding_id", "service_identifier").
		FindInBatches(&commands, 200, func(_ *gorm.DB, _ int) error {
			for i := range commands {
				command := &commands[i]
				result := inFlightCommands(tx).
					Where("id = ? AND binding_id = ?", command.ID, command.BindingID).
					Updates(map[string]any{
						"binding_id": 0, "status": ControlCommandStatusInvalidated, "completed_at": now,
					})
				if result.Error != nil {
					return WrapInternal("invalidate control command failed", result.Error)
				}
				if result.RowsAffected == 0 {
					continue
				}
				if err := recordCommandEvent(tx.Statement.Context, tx, command, "invalidate", "invalidated", ControlCommandStatusInvalidated); err != nil {
					return err
				}
			}
			return nil
		}).Error
}

func invalidateLicenseCommands(tx *gorm.DB, ids []uint) error {
	bindings := tx.Unscoped().Model(&model.NodeLicenseBinding{}).Select("id").Where("license_id IN ?", ids)
	return invalidateControlCommands(tx, "binding_id IN (?)", bindings)
}

// ReconcileControlCommands retires legacy commands that cannot receive a
// receipt. Disabling a service or changing an entitlement is reversible and
// must never invalidate commands on a live binding.
func ReconcileControlCommands(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		live := tx.Model(&model.NodeLicenseBinding{}).Select("1").
			Joins("JOIN node ON node.id = node_license_binding.node_id AND node.deleted_at IS NULL").
			Joins("JOIN license ON license.id = node_license_binding.license_id AND license.deleted_at IS NULL").
			Where("node_license_binding.id = control_command.binding_id AND node_license_binding.node_id = control_command.node_id").
			Where("node_license_binding.status = ?", entity.BindingStatusBound)
		return invalidateControlCommands(tx, "NOT EXISTS (?)", live)
	})
}
