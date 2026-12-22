package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// Visit a bounded batch at a time. The caller invalidates each command and
// writes its event and audit in the same transaction as the binding change.
func visitControlCommands(query *gorm.DB, visit func(*model.ControlCommand) error) error {
	var commands []model.ControlCommand
	return query.Select("id", "node_id", "binding_id", "service_identifier").
		FindInBatches(&commands, 200, func(_ *gorm.DB, _ int) error {
			for i := range commands {
				if err := visit(&commands[i]); err != nil {
					return err
				}
			}
			return nil
		}).Error
}

func (s Store) PendingCommandsForBinding(id uint, visit func(*model.ControlCommand) error) error {
	return visitControlCommands(s.inFlightCommands().Where("binding_id = ?", id), visit)
}

func (s Store) PendingCommandsForNodes(ids []uint, visit func(*model.ControlCommand) error) error {
	if len(ids) == 0 {
		return nil
	}
	return visitControlCommands(s.inFlightCommands().Where("node_id IN ?", ids), visit)
}

func (s Store) PendingCommandsForLicenses(ids []uint, visit func(*model.ControlCommand) error) error {
	if len(ids) == 0 {
		return nil
	}
	// Include previously soft-deleted bindings when retiring a license.
	bindings := s.db.Unscoped().Model(&model.NodeLicenseBinding{}).Select("id").Where("license_id IN ?", ids)
	return visitControlCommands(s.inFlightCommands().Where("binding_id IN (?)", bindings), visit)
}

func (s Store) OrphanedControlCommands(visit func(*model.ControlCommand) error) error {
	live := s.db.Model(&model.NodeLicenseBinding{}).Select("1").
		Joins("JOIN node ON node.id = node_license_binding.node_id AND node.deleted_at IS NULL").
		Joins("JOIN license ON license.id = node_license_binding.license_id AND license.deleted_at IS NULL").
		Where("node_license_binding.id = control_command.binding_id AND node_license_binding.node_id = control_command.node_id").
		Where("node_license_binding.status = ?", entity.BindingStatusBound)
	return visitControlCommands(s.inFlightCommands().Where("NOT EXISTS (?)", live), visit)
}

// InvalidateControlCommand checks the observed binding and pending state
// again so an already committed terminal receipt always wins.
func (s Store) InvalidateControlCommand(id, bindingID uint, now time.Time) (bool, error) {
	res := s.inFlightCommands().Where("id = ? AND binding_id = ?", id, bindingID).
		Updates(map[string]any{"binding_id": 0, "status": entity.ControlCommandInvalidated, "completed_at": now})
	return res.RowsAffected > 0, res.Error
}
