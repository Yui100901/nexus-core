package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"nexus-core/persistence/model"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	ControlServiceStatusEnabled  = 1
	ControlServiceStatusDisabled = 2
)

type ControlService struct {
	rt *Runtime
}

// Control binds commands, receipts and transports to the same runtime.
func (r *Runtime) Control() *ControlService {
	return &ControlService{rt: r}
}

func NewControlService() *ControlService {
	return &ControlService{}
}

func (s *ControlService) CreateControlService(ctx context.Context, cmd CreateControlServiceCommand) (*ControlServiceData, error) {
	if err := s.validateCreateControlServiceCommand(ctx, cmd); err != nil {
		return nil, err
	}

	control := &model.ControlService{
		ProductID:    cmd.ProductID,
		Identifier:   strings.TrimSpace(cmd.Identifier),
		Name:         strings.TrimSpace(cmd.Name),
		Description:  cmd.Description,
		ServiceType:  strings.TrimSpace(cmd.ServiceType),
		InputSchema:  normalizeJSON(cmd.InputSchema),
		OutputSchema: normalizeJSON(cmd.OutputSchema),
		Status:       ControlServiceStatusEnabled,
	}

	if err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(control).Error; err != nil {
			if isUniqueConstraintError(err) {
				return ErrConflict("control service identifier already exists")
			}
			return WrapInternal("create control service failed", err)
		}
		return auditControlService(ctx, tx, control, "create")
	}); err != nil {
		return nil, err
	}
	return toControlServiceData(control), nil
}

func (s *ControlService) GetControlServiceByID(ctx context.Context, id uint) (*ControlServiceData, error) {
	var control model.ControlService
	err := s.rt.db().WithContext(ctx).Where("id = ?", id).First(&control).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("control service not found")
	}
	if err != nil {
		return nil, WrapInternal("get control service failed", err)
	}
	return toControlServiceData(&control), nil
}

func (s *ControlService) ListControlServices(ctx context.Context, productID *uint) ([]ControlServiceData, error) {
	return s.ListControlServicesPage(ctx, ListControlServicesCommand{ProductID: productID})
}

func (s *ControlService) ListControlServicesPage(ctx context.Context, cmd ListControlServicesCommand) ([]ControlServiceData, error) {
	var controls []model.ControlService
	query := s.rt.db().WithContext(ctx).Order("id DESC")
	if cmd.ProductID != nil {
		query = query.Where("product_id = ? OR product_id IS NULL", *cmd.ProductID)
	}
	if cmd.Limit > 0 {
		query = query.Limit(cmd.Limit)
	}
	if cmd.Offset > 0 {
		query = query.Offset(cmd.Offset)
	}
	if err := query.Find(&controls).Error; err != nil {
		return nil, WrapInternal("list control services failed", err)
	}

	data := make([]ControlServiceData, 0, len(controls))
	for i := range controls {
		data = append(data, *toControlServiceData(&controls[i]))
	}
	return data, nil
}

func (s *ControlService) UpdateControlService(ctx context.Context, cmd UpdateControlServiceCommand) (*ControlServiceData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}

	updates := map[string]interface{}{}
	if cmd.ProductID != nil {
		product, err := productRepo.GetByID(ctx, s.rt.db().WithContext(ctx), *cmd.ProductID)
		if err != nil {
			return nil, WrapInternal("get product failed", err)
		}
		if product == nil {
			return nil, ErrNotFound("product not found")
		}
		updates["product_id"] = cmd.ProductID
	}
	if cmd.Name != nil {
		name := strings.TrimSpace(*cmd.Name)
		if name == "" {
			return nil, ErrBadRequest("name is required")
		}
		updates["name"] = name
	}
	if cmd.Description != nil {
		updates["description"] = cmd.Description
	}
	if cmd.ServiceType != nil {
		serviceType := strings.TrimSpace(*cmd.ServiceType)
		if !isValidControlServiceType(serviceType) {
			return nil, ErrBadRequest("invalid service_type")
		}
		updates["service_type"] = serviceType
	}
	if len(cmd.InputSchema) > 0 {
		if err := validateJSONSchema("input_schema", cmd.InputSchema); err != nil {
			return nil, err
		}
		updates["input_schema"] = normalizeJSON(cmd.InputSchema)
	}
	if len(cmd.OutputSchema) > 0 {
		if err := validateJSONSchema("output_schema", cmd.OutputSchema); err != nil {
			return nil, err
		}
		updates["output_schema"] = normalizeJSON(cmd.OutputSchema)
	}
	if len(updates) == 0 {
		return nil, ErrBadRequest("no control service fields to update")
	}

	return s.changeControlService(ctx, cmd.ID, "update", updates)
}

func (s *ControlService) UpdateControlServiceStatus(ctx context.Context, cmd UpdateControlServiceStatusCommand) (*ControlServiceData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}
	if cmd.Status != ControlServiceStatusEnabled && cmd.Status != ControlServiceStatusDisabled {
		return nil, ErrBadRequest("invalid status")
	}

	return s.changeControlService(ctx, cmd.ID, "status_update", map[string]any{"status": cmd.Status})
}

func auditControlService(ctx context.Context, tx *gorm.DB, row *model.ControlService, action string) error {
	return recordAuditLog(ctx, tx, "control_service", row.ID, action, map[string]any{
		"identifier": row.Identifier, "product_id": row.ProductID, "status": row.Status,
	})
}

func (s *ControlService) changeControlService(ctx context.Context, id uint, action string, updates map[string]any) (*ControlServiceData, error) {
	var row model.ControlService
	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.ControlService{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return WrapInternal("update control service failed", err)
		}
		if err := tx.First(&row, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound("control service not found")
			}
			return WrapInternal("get control service failed", err)
		}
		return auditControlService(ctx, tx, &row, action)
	})
	if err != nil {
		return nil, err
	}
	return toControlServiceData(&row), nil
}

func (s *ControlService) DeleteControlService(ctx context.Context, id uint) error {
	if id == 0 {
		return ErrBadRequest("id is required")
	}

	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var serviceDef model.ControlService
		err := tx.Where("id = ?", id).First(&serviceDef).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("control service not found")
		}
		if err != nil {
			return WrapInternal("get control service failed", err)
		}

		var capabilityCount int64
		if err := tx.Model(&model.NodeServiceCapability{}).
			Where("service_identifier = ?", serviceDef.Identifier).
			Count(&capabilityCount).Error; err != nil {
			return WrapInternal("count node capabilities failed", err)
		}
		if capabilityCount > 0 {
			return ErrConflict("control service has node capabilities")
		}

		var commandCount int64
		if err := tx.Model(&model.ControlCommand{}).
			Where("service_identifier = ?", serviceDef.Identifier).
			Count(&commandCount).Error; err != nil {
			return WrapInternal("count control commands failed", err)
		}
		if commandCount > 0 {
			return ErrConflict("control service has control commands")
		}

		result := tx.Delete(&serviceDef)
		if result.Error != nil {
			return WrapInternal("delete control service failed", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound("control service not found")
		}
		return auditControlService(ctx, tx, &serviceDef, "delete")
	})
}

func (s *ControlService) validateCreateControlServiceCommand(ctx context.Context, cmd CreateControlServiceCommand) error {
	if strings.TrimSpace(cmd.Identifier) == "" {
		return ErrBadRequest("identifier is required")
	}
	if strings.TrimSpace(cmd.Name) == "" {
		return ErrBadRequest("name is required")
	}
	if !isValidControlServiceType(strings.TrimSpace(cmd.ServiceType)) {
		return ErrBadRequest("invalid service_type")
	}
	if err := validateJSONSchema("input_schema", cmd.InputSchema); err != nil {
		return err
	}
	if err := validateJSONSchema("output_schema", cmd.OutputSchema); err != nil {
		return err
	}
	if cmd.ProductID != nil {
		product, err := productRepo.GetByID(ctx, s.rt.db().WithContext(ctx), *cmd.ProductID)
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if product == nil {
			return ErrNotFound("product not found")
		}
	}
	return nil
}

func isValidControlServiceType(serviceType string) bool {
	switch serviceType {
	case model.ControlServiceTypeCommand,
		model.ControlServiceTypeConfig,
		model.ControlServiceTypeQuery,
		model.ControlServiceTypeAction:
		return true
	default:
		return false
	}
}

func validateJSONSchema(field string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	if !json.Valid(raw) {
		return ErrBadRequest(field + " must be valid json")
	}
	return nil
}

func normalizeJSON(raw json.RawMessage) datatypes.JSON {
	if len(raw) == 0 {
		return datatypes.JSON([]byte("{}"))
	}
	return datatypes.JSON(raw)
}

func toControlServiceData(control *model.ControlService) *ControlServiceData {
	return &ControlServiceData{
		ID:           control.ID,
		ProductID:    control.ProductID,
		Identifier:   control.Identifier,
		Name:         control.Name,
		Description:  control.Description,
		ServiceType:  control.ServiceType,
		InputSchema:  json.RawMessage(control.InputSchema),
		OutputSchema: json.RawMessage(control.OutputSchema),
		Status:       control.Status,
	}
}

func isUniqueConstraintError(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique") || strings.Contains(message, "duplicate")
}
