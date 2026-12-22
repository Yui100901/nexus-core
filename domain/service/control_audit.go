package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"nexus-core/persistence/model"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Command and execution history are committed together. Keep user-supplied
// payloads, schemas, endpoint URLs and device error text out of both logs.
func recordCommandEvent(ctx context.Context, tx *gorm.DB, command *model.ControlCommand, action, event string, status int) error {
	entry := model.ControlCommandLog{CommandID: command.ID, NodeID: command.NodeID, Event: event, Status: status, Data: normalizeJSON(nil)}
	if err := tx.Create(&entry).Error; err != nil {
		return WrapInternal("record control event failed", err)
	}
	fields := map[string]any{
		"node_id": command.NodeID, "command_id": command.ID, "service": command.ServiceIdentifier, "status": status,
	}
	if status == ControlCommandStatusInvalidated {
		fields["previous_binding_id"] = command.BindingID
	}
	return recordAuditLog(ctx, tx, "control_command", command.ID, action, fields)
}

// Persist intent before any external I/O. Sent means "dispatch started", not
// proof of device execution. An early MQTT receipt must already see this state.
func (s *ControlService) beginControlDispatch(ctx context.Context, command *model.ControlCommand, capability *model.NodeServiceCapability, retry bool) error {
	now := time.Now()
	if err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Resolve authorization inside the write transaction. An unbind
		// between selection and dispatch must not leave a new orphan. A
		// re-enrollment may even reuse the same binding and capability IDs.
		serviceDef, err := enabledControlService(tx, command.ServiceIdentifier)
		if err != nil {
			return err
		}
		if err := s.validateControlBindingIn(ctx, tx, command.NodeID, command.BindingID, "", serviceDef); err != nil {
			return err
		}
		var current model.NodeServiceCapability
		err = tx.Select("updated_at").Where("binding_id = ? AND status = ?", command.BindingID, NodeCapabilityStatusEnabled).
			First(&current, capability.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && !current.UpdatedAt.Equal(capability.UpdatedAt) {
			return ErrConflict("control capability changed, refresh before dispatch")
		}
		if err != nil {
			return WrapInternal("check current control capability failed", err)
		}
		event := "sent"
		if !retry {
			if err := tx.Create(command).Error; err != nil {
				return WrapInternal("create control command failed", err)
			}
			if err := recordCommandEvent(ctx, tx, command, "create", "created", ControlCommandStatusPending); err != nil {
				return err
			}
		} else {
			event = "retry"
		}
		update := tx.Model(&model.ControlCommand{}).
			Where("id = ? AND binding_id = ? AND status = ?", command.ID, command.BindingID, command.Status).
			Updates(map[string]any{"status": ControlCommandStatusSent, "sent_at": now})
		if update.Error != nil {
			return WrapInternal("mark command sent failed", update.Error)
		}
		if update.RowsAffected == 0 {
			return ErrConflict("control command is no longer pending")
		}
		return recordCommandEvent(ctx, tx, command, "dispatch", event, ControlCommandStatusSent)
	}); err != nil {
		return err
	}
	command.Status = ControlCommandStatusSent
	command.SentAt = &now
	return nil
}

// A failed receipt commit is not a transport failure. A node can resubmit
// the receipt by ID. Never send the same command again for this condition.
type receiptPendingError struct{ error }

func afterDispatch(err error) error {
	if err == nil {
		return nil
	}
	return &receiptPendingError{err}
}

func pendingReceipt(err error) bool {
	var pending *receiptPendingError
	return errors.As(err, &pending)
}

func sameJSON(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var x, y any
	left, right := json.NewDecoder(bytes.NewReader(a)), json.NewDecoder(bytes.NewReader(b))
	left.UseNumber()
	right.UseNumber()
	return left.Decode(&x) == nil && right.Decode(&y) == nil && reflect.DeepEqual(x, y)
}

func (s *ControlService) saveControlResult(ctx context.Context, command *model.ControlCommand, action, event string, status int, message *string, data []byte, completedAt *time.Time) error {
	var saved model.ControlCommand
	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if action == "receipt" {
			serviceDef, err := enabledControlService(tx, command.ServiceIdentifier)
			if err != nil {
				return err
			}
			if err := s.validateControlBindingIn(ctx, tx, command.NodeID, command.BindingID, nodeFromContext(ctx).digest, serviceDef); err != nil {
				return err
			}
		}
		q := tx.Model(&model.ControlCommand{}).
			Where("id = ? AND binding_id = ?", command.ID, command.BindingID)
		if action == "dispatch_failed" {
			q = q.Where("status = ?", ControlCommandStatusSent)
		} else {
			q = q.Where("status IN ?", []int{ControlCommandStatusSent, ControlCommandStatusRunning})
		}
		update := q.Updates(map[string]any{
			"status": status, "result": datatypes.JSON(data), "error_message": message, "completed_at": completedAt,
		})
		if update.Error != nil {
			return WrapInternal("update control command result failed", update.Error)
		}
		if err := tx.First(&saved, command.ID).Error; err != nil {
			return WrapInternal("read control command result failed", err)
		}
		if update.RowsAffected == 0 {
			// A parallel receipt or HTTP retry must not overwrite a terminal
			// result, nor generate a second success event.
			if saved.BindingID == command.BindingID && (action == "dispatch_failed" || (saved.Status == status && reflect.DeepEqual(saved.ErrorMessage, message) && sameJSON(saved.Result, data))) {
				return nil
			}
			return ErrConflict("control command no longer accepts receipts")
		}
		return recordCommandEvent(ctx, tx, command, action, event, status)
	})
	if err == nil {
		*command = saved
	}
	return err
}
