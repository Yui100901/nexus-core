package service

import (
	"context"
	"time"

	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
)

// Call inside the transaction that permanently retires a binding. Keep the
// original binding ID for the audit and use a single timestamp for the batch.
func invalidateCommand(tx *gorm.DB) func(*model.ControlCommand) error {
	now := time.Now()
	store := repository.Use(tx)
	return func(command *model.ControlCommand) error {
		changed, err := store.InvalidateControlCommand(command.ID, command.BindingID, now)
		if err != nil {
			return WrapInternal("invalidate control command failed", err)
		}
		if !changed {
			return nil
		}
		return recordCommandEvent(store.Context(), tx, command, "invalidate", "invalidated", ControlCommandStatusInvalidated)
	}
}

func invalidateBindingCommands(tx *gorm.DB, id uint) error {
	return repository.Use(tx).PendingCommandsForBinding(id, invalidateCommand(tx))
}

func invalidateNodeCommands(tx *gorm.DB, ids ...uint) error {
	return repository.Use(tx).PendingCommandsForNodes(ids, invalidateCommand(tx))
}

func invalidateLicenseCommands(tx *gorm.DB, ids []uint) error {
	return repository.Use(tx).PendingCommandsForLicenses(ids, invalidateCommand(tx))
}

// ReconcileControlCommands retires legacy commands that cannot receive a
// receipt. Disabling a service or changing an entitlement is reversible and
// must never invalidate commands on a live binding.
func ReconcileControlCommands(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return repository.Use(tx).OrphanedControlCommands(invalidateCommand(tx))
	})
}
