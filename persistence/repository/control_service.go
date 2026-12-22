package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/datatypes"
)

// ControlServicePatch excludes identity and historical fields. Nil fields
// leave existing values intact, including for the status-only endpoint.
type ControlServicePatch struct {
	ProductID                      *uint
	Name, Description, ServiceType *string
	InputSchema, OutputSchema      datatypes.JSON
	Status                         *int
}

func (p ControlServicePatch) Empty() bool {
	return p.ProductID == nil && p.Name == nil && p.Description == nil && p.ServiceType == nil &&
		len(p.InputSchema) == 0 && len(p.OutputSchema) == 0 && p.Status == nil
}

func (s Store) InsertControlService(row *model.ControlService) error {
	return s.db.Create(row).Error
}

func (s Store) ControlServiceByID(id uint) (*model.ControlService, error) {
	return firstByID[model.ControlService](s.db, id)
}

func (s Store) ControlServiceByIdentifier(identifier string, enabledOnly bool) (*model.ControlService, error) {
	query := s.db.Where("identifier = ?", identifier)
	if enabledOnly {
		query = query.Where("status = ?", entity.ServiceStatusEnabled)
	}
	var row model.ControlService
	err := query.First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (s Store) ControlServices(productID *uint, page Page) ([]model.ControlService, error) {
	query := s.db.Order("id DESC")
	if productID != nil {
		query = query.Where("product_id = ? OR product_id IS NULL", *productID)
	}
	var rows []model.ControlService
	err := page.apply(query).Find(&rows).Error
	return rows, err
}

func (s Store) UpdateControlService(id uint, patch ControlServicePatch) error {
	changes := map[string]any{}
	if patch.ProductID != nil {
		changes["product_id"] = *patch.ProductID
	}
	if patch.Name != nil {
		changes["name"] = *patch.Name
	}
	if patch.Description != nil {
		changes["description"] = *patch.Description
	}
	if patch.ServiceType != nil {
		changes["service_type"] = *patch.ServiceType
	}
	if len(patch.InputSchema) > 0 {
		changes["input_schema"] = patch.InputSchema
	}
	if len(patch.OutputSchema) > 0 {
		changes["output_schema"] = patch.OutputSchema
	}
	if patch.Status != nil {
		changes["status"] = *patch.Status
	}
	return s.db.Model(&model.ControlService{}).Where("id = ?", id).Updates(changes).Error
}

func (s Store) ControlCapabilityCount(identifier string) (int64, error) {
	var n int64
	err := s.db.Model(&model.NodeServiceCapability{}).Where("service_identifier = ?", identifier).Count(&n).Error
	return n, err
}

func (s Store) ControlCommandCount(identifier string) (int64, error) {
	var n int64
	err := s.db.Model(&model.ControlCommand{}).Where("service_identifier = ?", identifier).Count(&n).Error
	return n, err
}

func (s Store) DeleteControlService(row *model.ControlService) (bool, error) {
	res := s.db.Delete(row)
	return res.RowsAffected > 0, res.Error
}

func (s Store) ControlCapability(nodeID uint, identifier string, enabledOnly bool) (*model.NodeServiceCapability, error) {
	query := s.db.Where("node_id = ? AND service_identifier = ?", nodeID, identifier)
	if enabledOnly {
		query = query.Where("status = ?", entity.ServiceStatusEnabled)
	}
	var row model.NodeServiceCapability
	err := query.First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (s Store) ControlCapabilities(nodeID uint, page Page) ([]model.NodeServiceCapability, error) {
	query := s.db.Order("id DESC")
	if nodeID != 0 {
		query = query.Where("node_id = ?", nodeID)
	}
	var rows []model.NodeServiceCapability
	err := page.apply(query).Find(&rows).Error
	return rows, err
}

func (s Store) CapabilityOwnerBound(bindingID uint) (bool, error) {
	var count int64
	err := s.db.Model(&model.NodeLicenseBinding{}).
		Where("id = ? AND status = ?", bindingID, entity.BindingStatusBound).Count(&count).Error
	return count != 0, err
}

func (s Store) InsertControlCapability(row *model.NodeServiceCapability) error {
	return s.db.Create(row).Error
}

// ReplaceControlCapability makes the previously observed owner part of the
// update, so two re-enrollments cannot both take over a detached capability.
func (s Store) ReplaceControlCapability(oldBindingID uint, row *model.NodeServiceCapability, updated time.Time) (bool, error) {
	res := s.db.Model(&model.NodeServiceCapability{}).Where("id = ? AND binding_id = ?", row.ID, oldBindingID).
		Updates(map[string]any{
			"binding_id": row.BindingID, "schema": row.Schema, "protocol": row.Protocol,
			"endpoint": row.Endpoint, "status": row.Status, "updated_at": updated,
		})
	return res.RowsAffected > 0, res.Error
}

func (s Store) ControlCapabilityVersion(id, bindingID uint) (time.Time, error) {
	var row model.NodeServiceCapability
	err := s.db.Select("updated_at").Where("binding_id = ? AND status = ?", bindingID, entity.ServiceStatusEnabled).
		First(&row, id).Error
	return row.UpdatedAt, err
}
