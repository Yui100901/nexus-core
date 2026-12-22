package service

import (
	"context"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
)

func newBinding(nodeID, licenseID, productID uint, now time.Time) model.NodeLicenseBinding {
	return model.NodeLicenseBinding{
		NodeID: nodeID, LicenseID: licenseID, ProductID: productID,
		Status: int(entity.BindingStatusBound), IsBound: true, BoundAt: &now,
	}
}

func bindNodeToLicense(ctx context.Context, tx *gorm.DB, nodeID uint, license *entity.License, productID uint) (bool, error) {
	store := repository.Use(tx.WithContext(ctx))
	binding, err := store.EnrollmentBinding(nodeID, license.ID)
	if err != nil && !repository.IsNotFound(err) {
		return false, WrapInternal("get binding failed", err)
	}
	pair := entity.NodeLicenseBinding{ID: binding.ID, Status: entity.BindingStatus(binding.Status)}
	plan := pair.PlanEnrollment(binding.DeletedAt.Valid)
	switch plan {
	case entity.KeepBinding:
		return false, nil
	case entity.RestoreArchivedBinding:
		// Only repair this license before checking its limit.
		live, err := store.CountBoundNodes(license.ID)
		if err != nil {
			return false, WrapInternal("count active bindings failed", err)
		}
		if live != license.CurrentNodeCount {
			if err := store.SetBoundNodeCount(license.ID, live); err != nil {
				return false, WrapInternal("repair license node count failed", err)
			}
			license.CurrentNodeCount = live
		}
	}

	if err := incrementLicenseNodeCount(ctx, tx, license.ID); err != nil {
		return false, err
	}

	now := time.Now()
	if plan == entity.InsertBinding {
		binding = newBinding(nodeID, license.ID, productID, now)
		if err := store.InsertBinding(&binding); err != nil {
			return false, WrapInternal("create binding failed", err)
		}
	} else {
		// A new enrollment may reuse a binding row. Never inherit an old
		// endpoint or outstanding command from the previous enrollment.
		if err := store.DetachBindingCapabilities(binding.ID, NodeCapabilityStatusDisabled); err != nil {
			return false, WrapInternal("clear previous control capability failed", err)
		}
		if err := invalidateBindingCommands(tx, binding.ID); err != nil {
			return false, err
		}
		rebound, err := store.RebindDevice(binding.ID, productID, now)
		if err != nil {
			return false, WrapInternal("update binding failed", err)
		}
		if !rebound {
			return false, accessDenied(ErrorKindConflict, "registration_changed", "binding changed, retry registration")
		}
	}

	license.CurrentNodeCount++
	return true, nil
}

func incrementLicenseNodeCount(ctx context.Context, tx *gorm.DB, licenseID uint) error {
	reserved, err := repository.Use(tx.WithContext(ctx)).ReserveNodeSlot(licenseID)
	if err != nil {
		return WrapInternal("update license node count failed", err)
	}
	if !reserved {
		return accessDenied(ErrorKindConflict, "binding_limit_reached", "license has reached max nodes")
	}
	return nil
}

func decrementLicenseNodeCount(ctx context.Context, tx *gorm.DB, licenseID uint) error {
	return repository.Use(tx.WithContext(ctx)).ReleaseNodeSlot(licenseID)
}

func resetLicenseNodeCount(ctx context.Context, tx *gorm.DB, licenseID uint) error {
	return repository.Use(tx.WithContext(ctx)).SetBoundNodeCount(licenseID, 0)
}
