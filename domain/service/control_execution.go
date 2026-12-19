package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

const (
	NodeCapabilityStatusEnabled  = 1
	NodeCapabilityStatusDisabled = 2
)

const (
	ControlCommandStatusPending = iota
	ControlCommandStatusSent
	ControlCommandStatusRunning
	ControlCommandStatusSuccess
	ControlCommandStatusFailed
	ControlCommandStatusTimeout
)

func (s *ControlService) ReportNodeCapability(ctx context.Context, cmd ReportNodeCapabilityCommand) (*NodeCapabilityData, error) {
	if err := validateNodeCapabilityCommand(cmd); err != nil {
		return nil, err
	}

	serviceDef, err := s.getEnabledControlService(ctx, strings.TrimSpace(cmd.ServiceIdentifier))
	if err != nil {
		return nil, err
	}
	id := nodeFromContext(ctx)
	if err := id.authorize(ctx, cmd.NodeID, serviceDef); err != nil {
		return nil, err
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

	err = global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing model.NodeServiceCapability
		err := tx.Where("node_id = ? AND service_identifier = ?", cmd.NodeID, capability.ServiceIdentifier).First(&existing).Error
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
	query := global.DB.WithContext(ctx).Order("id DESC")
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

func (s *ControlService) CreateControlCommand(ctx context.Context, cmd CreateControlCommand) (*ControlCommandData, error) {
	if !ControlEnabled() {
		return nil, ErrForbidden("remote control is disabled")
	}
	if cmd.NodeID == 0 {
		return nil, ErrBadRequest("node_id is required")
	}
	if strings.TrimSpace(cmd.ServiceIdentifier) == "" {
		return nil, ErrBadRequest("service_identifier is required")
	}
	if len(cmd.Payload) == 0 || !json.Valid(cmd.Payload) {
		return nil, ErrBadRequest("payload must be valid json")
	}

	serviceDef, err := s.getEnabledControlService(ctx, strings.TrimSpace(cmd.ServiceIdentifier))
	if err != nil {
		return nil, err
	}
	capability, err := s.getEnabledNodeCapability(ctx, cmd.NodeID, serviceDef.Identifier)
	if err != nil {
		return nil, err
	}
	if err := validateControlBinding(ctx, cmd.NodeID, capability.BindingID, "", serviceDef); err != nil {
		return nil, err
	}
	if err := validateControlNodeOnline(ctx, cmd.NodeID, capability.BindingID, capability.Protocol); err != nil {
		return nil, err
	}

	convertedPayload, err := ConvertPayload(cmd.Payload, json.RawMessage(capability.Schema))
	if err != nil {
		return nil, err
	}

	command := &model.ControlCommand{
		BindingID:         capability.BindingID,
		NodeID:            cmd.NodeID,
		ServiceIdentifier: serviceDef.Identifier,
		Payload:           normalizeJSON(cmd.Payload),
		ConvertedPayload:  normalizeJSON(convertedPayload),
		Status:            ControlCommandStatusPending,
	}
	if err := s.dispatchControlCommand(ctx, command, capability); err != nil {
		if pendingReceipt(err) {
			// Return the durable command ID even if the receipt store is unavailable.
			data := toControlCommandData(command)
			data.ReceiptPending = true
			return data, nil
		}
		if command.Status == ControlCommandStatusPending {
			return nil, err
		}
		message := err.Error()
		now := time.Now()
		if err := saveControlResult(ctx, command, "dispatch_failed", "failed", ControlCommandStatusFailed, &message, []byte("{}"), &now); err != nil {
			return nil, err
		}
	}
	return toControlCommandData(command), nil
}

func (s *ControlService) GetControlCommandByID(ctx context.Context, id uint) (*ControlCommandData, error) {
	var command model.ControlCommand
	err := global.DB.WithContext(ctx).Where("id = ?", id).First(&command).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("control command not found")
	}
	if err != nil {
		return nil, WrapInternal("get control command failed", err)
	}
	return toControlCommandData(&command), nil
}

func (s *ControlService) ListControlCommandsPage(ctx context.Context, cmd ListControlCommandsCommand) ([]ControlCommandData, error) {
	query := global.DB.WithContext(ctx).Model(&model.ControlCommand{}).Order("id DESC")
	if cmd.NodeID != nil {
		query = query.Where("node_id = ?", *cmd.NodeID)
	}
	if cmd.ServiceIdentifier != nil && strings.TrimSpace(*cmd.ServiceIdentifier) != "" {
		query = query.Where("service_identifier LIKE ?", "%"+strings.TrimSpace(*cmd.ServiceIdentifier)+"%")
	}
	if cmd.Status != nil {
		query = query.Where("status = ?", *cmd.Status)
	}
	if cmd.Limit > 0 {
		query = query.Limit(cmd.Limit)
	}
	if cmd.Offset > 0 {
		query = query.Offset(cmd.Offset)
	}

	var commands []model.ControlCommand
	if err := query.Find(&commands).Error; err != nil {
		return nil, WrapInternal("list control commands failed", err)
	}
	data := make([]ControlCommandData, 0, len(commands))
	for i := range commands {
		data = append(data, *toControlCommandData(&commands[i]))
	}
	return data, nil
}

func (s *ControlService) CompleteControlCommand(ctx context.Context, cmd CompleteControlCommandCommand) (*ControlCommandData, error) {
	if cmd.CommandID == 0 {
		return nil, ErrBadRequest("command_id is required")
	}

	var command model.ControlCommand
	err := global.DB.WithContext(ctx).Where("id = ?", cmd.CommandID).First(&command).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("control command not found")
	}
	if err != nil {
		return nil, WrapInternal("get control command failed", err)
	}

	response := ControlCommandResponse{
		CommandID:    cmd.CommandID,
		Status:       cmd.Status,
		Result:       cmd.Result,
		ErrorMessage: cmd.ErrorMessage,
	}
	if err := applyControlCommandResponse(ctx, &command, response); err != nil {
		return nil, err
	}
	return toControlCommandData(&command), nil
}

func (s *ControlService) getEnabledControlService(ctx context.Context, identifier string) (*model.ControlService, error) {
	var serviceDef model.ControlService
	err := global.DB.WithContext(ctx).
		Where("identifier = ? AND status = ?", identifier, ControlServiceStatusEnabled).
		First(&serviceDef).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("control service not found")
	}
	if err != nil {
		return nil, WrapInternal("get control service failed", err)
	}
	return &serviceDef, nil
}

func (s *ControlService) getEnabledNodeCapability(ctx context.Context, nodeID uint, identifier string) (*model.NodeServiceCapability, error) {
	var capability model.NodeServiceCapability
	err := global.DB.WithContext(ctx).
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
	if !isSupportedControlProtocol(strings.TrimSpace(cmd.Protocol)) {
		return ErrBadRequest("invalid protocol")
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
	}
	return nil
}

func isSupportedControlProtocol(protocol string) bool {
	switch protocol {
	case "http", "mqtt", "websocket":
		return true
	default:
		return false
	}
}

func validateLicenseControlServiceScope(ctx context.Context, licenseID uint, serviceIdentifier string) error {
	var scopeCount int64
	if err := global.DB.WithContext(ctx).Model(&model.LicenseServiceScope{}).
		Where("license_id = ?", licenseID).
		Count(&scopeCount).Error; err != nil {
		return WrapInternal("count license service scopes failed", err)
	}
	if scopeCount == 0 {
		return nil
	}

	var allowedCount int64
	if err := global.DB.WithContext(ctx).Model(&model.LicenseServiceScope{}).
		Where("license_id = ? AND service_identifier = ? AND status = ?", licenseID, serviceIdentifier, 1).
		Count(&allowedCount).Error; err != nil {
		return WrapInternal("count license service scope failed", err)
	}
	if allowedCount == 0 {
		return ErrForbidden("license does not allow control service")
	}
	return nil
}

func validateControlNodeOnline(ctx context.Context, nodeID, bindingID uint, protocol string) error {
	if protocol == "websocket" && DefaultControlWebSocketHub.IsOnline(bindingID) {
		return nil
	}

	var node model.Node
	err := global.DB.WithContext(ctx).Where("id = ?", nodeID).First(&node).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound("node not found")
	}
	if err != nil {
		return WrapInternal("get node failed", err)
	}
	if node.LastSeenAt == nil {
		return ErrConflict("node is not online")
	}
	ttl := time.Duration(global.GetConfig().Control.NodeOnlineTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	if time.Since(*node.LastSeenAt) > ttl {
		return ErrConflict("node is not online")
	}
	return nil
}

func (s *ControlService) dispatchControlCommand(ctx context.Context, command *model.ControlCommand, capability *model.NodeServiceCapability) error {
	attempts := global.GetConfig().Control.DispatchMaxRetries + 1
	if attempts <= 0 {
		attempts = 1
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		serviceDef, err := s.getEnabledControlService(ctx, command.ServiceIdentifier)
		if err != nil {
			return err
		}
		if err := validateControlBinding(ctx, command.NodeID, command.BindingID, "", serviceDef); err != nil {
			return err
		}
		if err := beginControlDispatch(ctx, command, i > 0); err != nil {
			return err
		}
		switch capability.Protocol {
		case "http":
			lastErr = dispatchHTTPControlCommand(ctx, command, capability)
		case "mqtt":
			lastErr = dispatchMQTTControlCommand(ctx, command, capability)
		case "websocket":
			lastErr = DefaultControlWebSocketHub.Dispatch(ctx, command)
		default:
			return ErrBadRequest("invalid protocol")
		}
		if lastErr == nil || pendingReceipt(lastErr) || ErrorKindOf(lastErr) == ErrorKindConflict || ErrorKindOf(lastErr) == ErrorKindForbidden {
			return lastErr
		}
	}
	return lastErr
}

func dispatchHTTPControlCommand(ctx context.Context, command *model.ControlCommand, capability *model.NodeServiceCapability) error {
	if capability.Endpoint == nil || strings.TrimSpace(*capability.Endpoint) == "" {
		return ErrBadRequest("endpoint is required for http protocol")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, *capability.Endpoint, bytes.NewReader(command.ConvertedPayload))
	if err != nil {
		return WrapInternal("create control request failed", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Nexus-Command-ID", strconv.FormatUint(uint64(command.ID), 10))

	client := &http.Client{Timeout: controlDispatchTimeout()}
	resp, err := client.Do(req)
	if err != nil {
		return WrapInternal("send control command failed", err)
	}
	defer resp.Body.Close()

	result, err := io.ReadAll(resp.Body)
	if err != nil {
		return afterDispatch(WrapInternal("read control response failed", err))
	}
	if len(result) == 0 {
		result = []byte("{}")
	}
	if !json.Valid(result) {
		result = mustMarshalJSON(map[string]interface{}{
			"raw": string(result),
		})
	}

	completedAt := time.Now()
	status := ControlCommandStatusSuccess
	var errorMessage *string
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status = ControlCommandStatusFailed
		message := resp.Status
		errorMessage = &message
	}

	event := "succeeded"
	if status == ControlCommandStatusFailed {
		event = "failed"
	}
	return afterDispatch(completeControlCommand(WithAuditOperator(ctx, "node-http:"+strconv.FormatUint(uint64(command.NodeID), 10)), command, status, event, errorMessage, result, &completedAt))
}

func controlDispatchTimeout() time.Duration {
	timeout := time.Duration(global.GetConfig().Control.DispatchTimeoutSeconds) * time.Second
	if timeout <= 0 {
		return 5 * time.Second
	}
	return timeout
}

func completeControlCommand(ctx context.Context, command *model.ControlCommand, status int, event string, message *string, data []byte, completedAt *time.Time) error {
	if len(data) == 0 {
		data = []byte("{}")
	}
	if !json.Valid(data) {
		data = mustMarshalJSON(map[string]interface{}{
			"raw": string(data),
		})
	}
	if completedAt == nil {
		now := time.Now()
		completedAt = &now
	}
	converted, err := convertControlCommandResult(ctx, command.ServiceIdentifier, data)
	if err != nil {
		if ErrorKindOf(err) == ErrorKindInternal {
			return err
		}
		status = ControlCommandStatusFailed
		event = "failed"
		errMessage := err.Error()
		message = &errMessage
	} else {
		data = converted
	}

	if status == ControlCommandStatusRunning {
		completedAt = nil
	}
	return saveControlResult(ctx, command, "receipt", event, status, message, data, completedAt)
}

func convertControlCommandResult(ctx context.Context, serviceIdentifier string, data []byte) ([]byte, error) {
	if len(data) == 0 || !json.Valid(data) {
		return data, nil
	}
	var serviceDef model.ControlService
	err := global.DB.WithContext(ctx).
		Where("identifier = ?", serviceIdentifier).
		First(&serviceDef).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return data, nil
	}
	if err != nil {
		return nil, WrapInternal("get control service failed", err)
	}
	if len(serviceDef.OutputSchema) == 0 {
		return data, nil
	}
	converted, err := ConvertPayload(json.RawMessage(data), json.RawMessage(serviceDef.OutputSchema))
	if err != nil {
		return nil, err
	}
	return converted, nil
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

func toControlCommandData(command *model.ControlCommand) *ControlCommandData {
	return &ControlCommandData{
		ID:                command.ID,
		NodeID:            command.NodeID,
		ServiceIdentifier: command.ServiceIdentifier,
		Payload:           json.RawMessage(command.Payload),
		ConvertedPayload:  json.RawMessage(command.ConvertedPayload),
		Status:            command.Status,
		Result:            json.RawMessage(command.Result),
		ErrorMessage:      command.ErrorMessage,
	}
}

func mustMarshalJSON(value interface{}) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		return []byte("{}")
	}
	return data
}
