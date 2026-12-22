package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

const (
	ControlCommandStatusPending = iota
	ControlCommandStatusSent
	ControlCommandStatusRunning
	ControlCommandStatusSuccess
	ControlCommandStatusFailed
	ControlCommandStatusTimeout
	ControlCommandStatusInvalidated
)

func (s *ControlService) CreateControlCommand(ctx context.Context, cmd CreateControlCommand) (*ControlCommandData, error) {
	if !s.rt.ControlEnabled() {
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
	if err := s.validateControlBinding(ctx, cmd.NodeID, capability.BindingID, "", serviceDef); err != nil {
		return nil, err
	}
	if err := s.validateControlNodeOnline(ctx, cmd.NodeID, capability.BindingID, capability.Protocol); err != nil {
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
			// A binding may have been removed while the device was running.
			// Do not ask it to retry a receipt for an invalidated command.
			if saved, readErr := s.GetControlCommandByID(ctx, command.ID); readErr == nil && saved.Status == ControlCommandStatusInvalidated {
				return saved, nil
			}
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
		if err := s.saveControlResult(ctx, command, "dispatch_failed", "failed", ControlCommandStatusFailed, &message, []byte("{}"), &now); err != nil {
			return nil, err
		}
	}
	return toControlCommandData(command), nil
}

func (s *ControlService) GetControlCommandByID(ctx context.Context, id uint) (*ControlCommandData, error) {
	var command model.ControlCommand
	err := s.rt.db().WithContext(ctx).Where("id = ?", id).First(&command).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("control command not found")
	}
	if err != nil {
		return nil, WrapInternal("get control command failed", err)
	}
	return toControlCommandData(&command), nil
}

func (s *ControlService) ListControlCommandsPage(ctx context.Context, cmd ListControlCommandsCommand) ([]ControlCommandData, error) {
	query := s.rt.db().WithContext(ctx).Model(&model.ControlCommand{}).Order("id DESC")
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
	err := s.rt.db().WithContext(ctx).Where("id = ?", cmd.CommandID).First(&command).Error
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
	if err := s.applyControlCommandResponse(ctx, &command, response); err != nil {
		return nil, err
	}
	return toControlCommandData(&command), nil
}

func (s *ControlService) getEnabledControlService(ctx context.Context, identifier string) (*model.ControlService, error) {
	return enabledControlService(s.rt.db().WithContext(ctx), identifier)
}

func enabledControlService(db *gorm.DB, identifier string) (*model.ControlService, error) {
	var serviceDef model.ControlService
	err := db.Where("identifier = ? AND status = ?", identifier, ControlServiceStatusEnabled).
		First(&serviceDef).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("control service not found")
	}
	if err != nil {
		return nil, WrapInternal("get control service failed", err)
	}
	return &serviceDef, nil
}

func (s *ControlService) validateControlNodeOnline(ctx context.Context, nodeID, bindingID uint, protocol string) error {
	if protocol == "websocket" && s.webSockets().IsOnline(bindingID) {
		return nil
	}

	var node model.Node
	err := s.rt.db().WithContext(ctx).Where("id = ?", nodeID).First(&node).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound("node not found")
	}
	if err != nil {
		return WrapInternal("get node failed", err)
	}
	if node.LastSeenAt == nil {
		return ErrConflict("node is not online")
	}
	ttl := time.Duration(s.rt.configOrDefault().Control.NodeOnlineTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	if time.Since(*node.LastSeenAt) > ttl {
		return ErrConflict("node is not online")
	}
	return nil
}

func (s *ControlService) dispatchControlCommand(ctx context.Context, command *model.ControlCommand, capability *model.NodeServiceCapability) error {
	attempts := s.rt.configOrDefault().Control.DispatchMaxRetries + 1
	if attempts <= 0 {
		attempts = 1
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := s.beginControlDispatch(ctx, command, capability, i > 0); err != nil {
			return err
		}
		switch capability.Protocol {
		case "http":
			lastErr = s.dispatchHTTPControlCommand(ctx, command, capability)
		case "mqtt":
			lastErr = s.dispatchMQTTControlCommand(ctx, command, capability)
		case "websocket":
			lastErr = s.webSockets().Dispatch(ctx, command)
		default:
			return ErrBadRequest("invalid protocol")
		}
		if lastErr == nil || pendingReceipt(lastErr) || ErrorKindOf(lastErr) == ErrorKindConflict || ErrorKindOf(lastErr) == ErrorKindForbidden {
			return lastErr
		}
	}
	return lastErr
}

func (s *ControlService) controlDispatchTimeout() time.Duration {
	timeout := time.Duration(s.rt.configOrDefault().Control.DispatchTimeoutSeconds) * time.Second
	if timeout <= 0 {
		return 5 * time.Second
	}
	return timeout
}

func (s *ControlService) completeControlCommand(ctx context.Context, command *model.ControlCommand, status int, event string, message *string, data []byte, completedAt *time.Time) error {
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
	converted, err := s.convertControlCommandResult(ctx, command.ServiceIdentifier, data)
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
	return s.saveControlResult(ctx, command, "receipt", event, status, message, data, completedAt)
}

func (s *ControlService) convertControlCommandResult(ctx context.Context, serviceIdentifier string, data []byte) ([]byte, error) {
	if len(data) == 0 || !json.Valid(data) {
		return data, nil
	}
	var serviceDef model.ControlService
	err := s.rt.db().WithContext(ctx).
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
