package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

const (
	NodeCapabilityStatusEnabled  = 1
	NodeCapabilityStatusDisabled = 2
)

func (s *ControlService) ReportNodeCapability(ctx context.Context, cmd ReportNodeCapabilityCommand) (*NodeCapabilityData, error) {
	if err := validateNodeCapabilityCommand(cmd); err != nil {
		return nil, err
	}

	id := nodeFromContext(ctx)
	if id.nodeID != cmd.NodeID || id.digest == "" {
		return nil, ErrForbidden("node identity mismatch")
	}

	capability := model.NodeServiceCapability{
		BindingID:         id.bindingID,
		NodeID:            cmd.NodeID,
		ServiceIdentifier: strings.TrimSpace(cmd.ServiceIdentifier),
		Schema:            normalizeJSON(cmd.Schema),
		Protocol:          strings.TrimSpace(cmd.Protocol),
		Endpoint:          cmd.Endpoint,
		Status:            NodeCapabilityStatusEnabled,
	}

	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		serviceDef, err := enabledControlService(tx, capability.ServiceIdentifier)
		if err != nil {
			return err
		}
		if err := s.validateControlBindingIn(ctx, tx, cmd.NodeID, id.bindingID, id.digest, serviceDef); err != nil {
			return err
		}
		var existing model.NodeServiceCapability
		err = tx.Where("node_id = ? AND service_identifier = ?", cmd.NodeID, capability.ServiceIdentifier).First(&existing).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			if err := tx.Create(&capability).Error; err != nil {
				return WrapInternal("create node capability failed", err)
			}
		case err != nil:
			return WrapInternal("get node capability failed", err)
		default:
			capability.ID = existing.ID
			// Only an unbound or legacy capability can be claimed by a different binding.
			if existing.BindingID != 0 && existing.BindingID != id.bindingID {
				var count int64
				if err := tx.Model(&model.NodeLicenseBinding{}).
					Where("id = ? AND status = ?", existing.BindingID, entity.BindingStatusBound).Count(&count).Error; err != nil {
					return WrapInternal("get capability owner failed", err)
				}
				if count != 0 {
					return ErrForbidden("capability belongs to another binding")
				}
			}
			update := tx.Model(&existing).Where("binding_id = ?", existing.BindingID).Updates(map[string]interface{}{
				"binding_id": id.bindingID,
				"schema":     capability.Schema,
				"protocol":   capability.Protocol,
				"endpoint":   capability.Endpoint,
				"status":     NodeCapabilityStatusEnabled,
				"updated_at": time.Now(),
			})
			if update.Error != nil {
				return WrapInternal("update node capability failed", update.Error)
			}
			if update.RowsAffected == 0 {
				return ErrConflict("capability binding changed")
			}
		}
		return recordAuditLog(ctx, tx, "node_capability", capability.ID, "report", map[string]any{
			"node_id": cmd.NodeID, "service": capability.ServiceIdentifier, "status": capability.Status,
		})
	})
	if err != nil {
		return nil, err
	}
	return toNodeCapabilityData(&capability), nil
}

func (s *ControlService) ListNodeCapabilities(ctx context.Context, nodeID uint) ([]NodeCapabilityData, error) {
	return s.ListNodeCapabilitiesPage(ctx, ListNodeCapabilitiesCommand{NodeID: nodeID})
}

func (s *ControlService) ListNodeCapabilitiesPage(ctx context.Context, cmd ListNodeCapabilitiesCommand) ([]NodeCapabilityData, error) {
	var capabilities []model.NodeServiceCapability
	query := s.rt.db().WithContext(ctx).Order("id DESC")
	if cmd.NodeID != 0 {
		query = query.Where("node_id = ?", cmd.NodeID)
	}
	if cmd.Limit > 0 {
		query = query.Limit(cmd.Limit)
	}
	if cmd.Offset > 0 {
		query = query.Offset(cmd.Offset)
	}
	if err := query.Find(&capabilities).Error; err != nil {
		return nil, WrapInternal("list node capabilities failed", err)
	}

	data := make([]NodeCapabilityData, 0, len(capabilities))
	for i := range capabilities {
		data = append(data, *toNodeCapabilityData(&capabilities[i]))
	}
	return data, nil
}

func (s *ControlService) getEnabledNodeCapability(ctx context.Context, nodeID uint, identifier string) (*model.NodeServiceCapability, error) {
	var capability model.NodeServiceCapability
	err := s.rt.db().WithContext(ctx).
		Where("node_id = ? AND service_identifier = ? AND status = ?", nodeID, identifier, NodeCapabilityStatusEnabled).
		First(&capability).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("node capability not found")
	}
	if err != nil {
		return nil, WrapInternal("get node capability failed", err)
	}
	return &capability, nil
}

func validateNodeCapabilityCommand(cmd ReportNodeCapabilityCommand) error {
	if cmd.NodeID == 0 {
		return ErrBadRequest("node_id is required")
	}
	if strings.TrimSpace(cmd.ServiceIdentifier) == "" {
		return ErrBadRequest("service_identifier is required")
	}
	if len(cmd.Schema) == 0 || !json.Valid(cmd.Schema) {
		return ErrBadRequest("schema must be valid json")
	}
	switch strings.TrimSpace(cmd.Protocol) {
	case "http":
		if cmd.Endpoint == nil || strings.TrimSpace(*cmd.Endpoint) == "" {
			return ErrBadRequest("endpoint is required for http protocol")
		}
	case "mqtt":
		if cmd.Endpoint == nil || strings.TrimSpace(*cmd.Endpoint) == "" {
			return ErrBadRequest("endpoint topic is required for mqtt protocol")
		}
	case "websocket":
		// The authenticated connection is the endpoint.
	default:
		return ErrBadRequest("invalid protocol")
	}
	return nil
}

func toNodeCapabilityData(capability *model.NodeServiceCapability) *NodeCapabilityData {
	return &NodeCapabilityData{
		ID:                capability.ID,
		NodeID:            capability.NodeID,
		ServiceIdentifier: capability.ServiceIdentifier,
		Schema:            json.RawMessage(capability.Schema),
		Protocol:          capability.Protocol,
		Endpoint:          capability.Endpoint,
		Status:            capability.Status,
	}
}
