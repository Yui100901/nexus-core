package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type NodeFilter struct {
	DeviceCode string
	Status     *int
	Page
}

func (s Store) ListNodes(filter NodeFilter) ([]model.Node, error) {
	query := s.db.Model(&model.Node{}).Order("id DESC")
	if filter.DeviceCode != "" {
		query = query.Where("device_code LIKE ?", "%"+filter.DeviceCode+"%")
	}
	if filter.Status != nil {
		query = query.Where("status = ?", *filter.Status)
	}
	query = filter.Page.apply(query)
	var rows []model.Node
	err := query.Find(&rows).Error
	return rows, err
}

// NodePatch permits only the fields directly editable by administrators.
type NodePatch struct {
	DeviceCode *string
	Metadata   datatypes.JSON
}

func (s Store) LockDeviceCode(id uint) (string, error) {
	var node model.Node
	err := s.db.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Select("id", "device_code").Where("id = ?", id).First(&node).Error
	return node.DeviceCode, err
}

func (s Store) UpdateNode(id uint, patch NodePatch) (bool, error) {
	updates := make(map[string]any, 2)
	if patch.DeviceCode != nil {
		updates["device_code"] = *patch.DeviceCode
	}
	if patch.Metadata != nil {
		updates["metadata"] = patch.Metadata
	}
	if len(updates) == 0 {
		return false, nil
	}
	res := s.db.Model(&model.Node{}).Where("id = ?", id).Updates(updates)
	return res.RowsAffected != 0, res.Error
}

func (s Store) LockNodeStatus(id uint) (int, error) {
	var node model.Node
	err := s.db.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Select("id", "status").Where("id = ?", id).First(&node).Error
	return node.Status, err
}

// ApplyNodeTransition verifies the source status at write time, including
// any ban committed between the read and the write.
func (s Store) ApplyNodeTransition(id uint, change entity.NodeTransition, now time.Time, reason *string) (bool, error) {
	if change.From() == change.To() {
		return false, nil
	}
	updates := map[string]any{"status": change.To()}
	if change.InvalidatesAccess() {
		updates["offline_at"] = now
	}
	if change.To() == entity.NodeStatusForcedOffline {
		updates["forced_offline_at"] = now
		updates["forced_offline_reason"] = reason
	} else {
		updates["forced_offline_at"] = nil
		updates["forced_offline_reason"] = nil
	}
	if change.To() == entity.NodeStatusBanned {
		updates["banned_at"] = now
		updates["ban_reason"] = reason
	}
	query := s.db.Model(&model.Node{}).Where("id = ? AND status = ?", id, change.From())
	if change.From() == entity.NodeStatusBanned {
		updates["banned_at"] = nil
		updates["ban_reason"] = nil
	} else {
		query = query.Where("banned_at IS NULL")
	}
	result := query.Updates(updates)
	return result.RowsAffected == 1, result.Error
}

func (s Store) DeleteNode(id uint) (bool, error) {
	result := s.db.Where("id = ?", id).Delete(&model.Node{})
	return result.RowsAffected == 1, result.Error
}

// EnrollmentNode includes archived rows since device codes remain unique.
func (s Store) EnrollmentNode(code string) (model.Node, error) {
	var prior model.Node
	err := s.db.Unscoped().Select("id", "device_code", "status", "deleted_at").Where("device_code = ?", code).Limit(1).Find(&prior).Error
	return prior, err
}

// Rename only an archived node still holding its original device code.
func (s Store) RenameArchivedNode(prior model.Node, replacement string) (bool, error) {
	res := s.db.Unscoped().Model(&model.Node{}).
		Where("id = ? AND deleted_at IS NOT NULL AND device_code = ?", prior.ID, prior.DeviceCode).
		UpdateColumn("device_code", replacement)
	return res.RowsAffected == 1, res.Error
}

// The correlated predicate includes only live bindings, using GORM's soft-
// delete scope. Check it on both selection and deletion.
func (s Store) liveNodeBindings() *gorm.DB {
	return s.db.Model(&model.NodeLicenseBinding{}).Select("1").
		Where("node_id = node.id AND status = ?", entity.BindingStatusBound)
}

func (s Store) UnboundNodeIDs(limit int) ([]uint, error) {
	var ids []uint
	err := s.db.Model(&model.Node{}).Where("NOT EXISTS (?)", s.liveNodeBindings()).
		Order("id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

func (s Store) DeleteUnboundNodes(ids []uint) (int64, error) {
	res := s.db.Where("id IN ? AND NOT EXISTS (?)", ids, s.liveNodeBindings()).Delete(&model.Node{})
	return res.RowsAffected, res.Error
}
