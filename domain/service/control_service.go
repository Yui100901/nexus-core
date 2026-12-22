package service

import (
	"context"
	"encoding/json"
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	ControlServiceStatusEnabled  = int(entity.ServiceStatusEnabled)
	ControlServiceStatusDisabled = int(entity.ServiceStatusDisabled)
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
	if err := validateCreateControlServiceCommand(cmd); err != nil {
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
		store := repository.Use(tx)
		if err := validateControlProduct(store, control.ProductID); err != nil {
			return err
		}
		if err := store.InsertControlService(control); err != nil {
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
	control, err := repository.Use(s.rt.db().WithContext(ctx)).ControlServiceByID(id)
	if repository.IsNotFound(err) {
		return nil, ErrNotFound("control service not found")
	}
	if err != nil {
		return nil, WrapInternal("get control service failed", err)
	}
	return toControlServiceData(control), nil
}

func (s *ControlService) ListControlServices(ctx context.Context, productID *uint) ([]ControlServiceData, error) {
	return s.ListControlServicesPage(ctx, ListControlServicesCommand{ProductID: productID})
}

func (s *ControlService) ListControlServicesPage(ctx context.Context, cmd ListControlServicesCommand) ([]ControlServiceData, error) {
	controls, err := repository.Use(s.rt.db().WithContext(ctx)).ControlServices(cmd.ProductID, repository.Page{Limit: cmd.Limit, Offset: cmd.Offset})
	if err != nil {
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

	patch := repository.ControlServicePatch{ProductID: cmd.ProductID, Description: cmd.Description}
	if cmd.Name != nil {
		name := strings.TrimSpace(*cmd.Name)
		if name == "" {
			return nil, ErrBadRequest("name is required")
		}
		patch.Name = &name
	}
	if cmd.ServiceType != nil {
		serviceType := strings.TrimSpace(*cmd.ServiceType)
		if !isValidControlServiceType(serviceType) {
			return nil, ErrBadRequest("invalid service_type")
		}
		patch.ServiceType = &serviceType
	}
	if len(cmd.InputSchema) > 0 {
		if err := validateJSONSchema("input_schema", cmd.InputSchema); err != nil {
			return nil, err
		}
		patch.InputSchema = normalizeJSON(cmd.InputSchema)
	}
	if len(cmd.OutputSchema) > 0 {
		if err := validateJSONSchema("output_schema", cmd.OutputSchema); err != nil {
			return nil, err
		}
		patch.OutputSchema = normalizeJSON(cmd.OutputSchema)
	}
	if patch.Empty() {
		return nil, ErrBadRequest("no control service fields to update")
	}

	return s.changeControlService(ctx, cmd.ID, "update", patch)
}

func (s *ControlService) UpdateControlServiceStatus(ctx context.Context, cmd UpdateControlServiceStatusCommand) (*ControlServiceData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}
	if !entity.ServiceStatus(cmd.Status).Valid() {
		return nil, ErrBadRequest("invalid status")
	}

	return s.changeControlService(ctx, cmd.ID, "status_update", repository.ControlServicePatch{Status: &cmd.Status})
}

func auditControlService(ctx context.Context, tx *gorm.DB, row *model.ControlService, action string) error {
	return recordAuditLog(ctx, tx, "control_service", row.ID, action, map[string]any{
		"identifier": row.Identifier, "product_id": row.ProductID, "status": row.Status,
	})
}

func (s *ControlService) changeControlService(ctx context.Context, id uint, action string, patch repository.ControlServicePatch) (*ControlServiceData, error) {
	var row *model.ControlService
	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := repository.Use(tx)
		if err := validateControlProduct(store, patch.ProductID); err != nil {
			return err
		}
		if err := store.UpdateControlService(id, patch); err != nil {
			return WrapInternal("update control service failed", err)
		}
		var err error
		row, err = store.ControlServiceByID(id)
		if err != nil {
			if repository.IsNotFound(err) {
				return ErrNotFound("control service not found")
			}
			return WrapInternal("get control service failed", err)
		}
		return auditControlService(ctx, tx, row, action)
	})
	if err != nil {
		return nil, err
	}
	return toControlServiceData(row), nil
}

func (s *ControlService) DeleteControlService(ctx context.Context, id uint) error {
	if id == 0 {
		return ErrBadRequest("id is required")
	}

	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := repository.Use(tx)
		serviceDef, err := store.ControlServiceByID(id)
		if repository.IsNotFound(err) {
			return ErrNotFound("control service not found")
		}
		if err != nil {
			return WrapInternal("get control service failed", err)
		}

		capabilityCount, err := store.ControlCapabilityCount(serviceDef.Identifier)
		if err != nil {
			return WrapInternal("count node capabilities failed", err)
		}
		if capabilityCount > 0 {
			return ErrConflict("control service has node capabilities")
		}

		commandCount, err := store.ControlCommandCount(serviceDef.Identifier)
		if err != nil {
			return WrapInternal("count control commands failed", err)
		}
		if commandCount > 0 {
			return ErrConflict("control service has control commands")
		}

		deleted, err := store.DeleteControlService(serviceDef)
		if err != nil {
			return WrapInternal("delete control service failed", err)
		}
		if !deleted {
			return ErrNotFound("control service not found")
		}
		return auditControlService(ctx, tx, serviceDef, "delete")
	})
}

func validateCreateControlServiceCommand(cmd CreateControlServiceCommand) error {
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
	return validateJSONSchema("output_schema", cmd.OutputSchema)
}

// Check the product in the same transaction as its new reference. Otherwise
// DeleteProduct could remove it after validation and before the write.
func validateControlProduct(store repository.Store, productID *uint) error {
	if productID == nil {
		return nil
	}
	exists, err := store.ProductExists(*productID)
	if err != nil {
		return WrapInternal("get product failed", err)
	}
	if !exists {
		return ErrNotFound("product not found")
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
