package service

import (
	"context"
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// CreateLicense 创建单个许可证。
func (s *LicenseService) CreateLicense(ctx context.Context, cmd CreateLicenseCommand) (*IssuedLicenseData, error) {
	rows, err := s.issueLicenses(ctx, cmd, 1, false)
	if err != nil {
		return nil, err
	}
	return toIssuedLicenseData(&rows[0]), nil
}

func (s *LicenseService) BatchCreateLicenses(ctx context.Context, cmd BatchCreateLicenseCommand) ([]IssuedLicenseData, error) {
	rows, err := s.issueLicenses(ctx, CreateLicenseCommand{
		ProductID:     cmd.ProductID,
		ValidityHours: cmd.ValidityHours,
		MaxNodes:      cmd.MaxNodes,
		MaxConcurrent: cmd.MaxConcurrent,
		FeatureMask:   cmd.FeatureMask,
		Remark:        cmd.Remark,
	}, cmd.Count, true)
	if err != nil {
		return nil, err
	}
	data := make([]IssuedLicenseData, len(rows))
	for i := range rows {
		data[i] = *toIssuedLicenseData(&rows[i])
	}
	return data, nil
}

// Single and batch issuance must grant identical entitlements. The caller's
// operation determines the audit flag, even when a batch contains one key.
func (s *LicenseService) issueLicenses(ctx context.Context, cmd CreateLicenseCommand, count int, batch bool) ([]model.License, error) {
	terms := model.License{
		ProductID: cmd.ProductID, ValidityHours: cmd.ValidityHours, Status: int(entity.StatusInactive), Remark: cmd.Remark,
		MaxNodes: cmd.MaxNodes, MaxConcurrent: cmd.MaxConcurrent, FeatureMask: cmd.FeatureMask,
	}
	if err := ToEntityLicense(&terms).ValidateForIssue(); err != nil {
		return nil, ErrBadRequest(err.Error())
	}
	if count <= 0 {
		return nil, ErrBadRequest("count must be greater than 0")
	}
	if count > 1000 {
		return nil, ErrBadRequest("count must be less than or equal to 1000")
	}

	// Generate keys before taking SQLite's writer lock. Only return them after commit.
	rows := make([]model.License, count)
	for i := range rows {
		rows[i] = terms
		rows[i].LicenseKey = strings.ReplaceAll(uuid.New().String(), "-", "")
	}
	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// DeleteProduct checks for issued licenses in its own transaction.
		// Keep the live product check and inserts together so a concurrent
		// deletion cannot leave licenses pointing to a removed product.
		store := repository.Use(tx)
		exists, err := store.ProductExists(cmd.ProductID)
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if !exists {
			return ErrNotFound("product not found")
		}

		if batch {
			if err := store.CreateLicenses(rows); err != nil {
				return WrapInternal("batch create licenses failed", err)
			}
		} else if err := store.CreateLicense(&rows[0]); err != nil {
			return WrapInternal("create license failed", err)
		}
		for i := range rows {
			if err := auditIssuance(ctx, tx, &rows[i], batch); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// Only persist entitlement fields. The raw key and free-form notes stay out of the audit.
func auditIssuance(ctx context.Context, tx *gorm.DB, row *model.License, batch bool) error {
	return recordAuditLog(ctx, tx, "license", row.ID, "create", map[string]any{
		"product_id": row.ProductID, "batch_create": batch, "validity_hours": row.ValidityHours,
		"max_nodes": row.MaxNodes, "max_concurrent": row.MaxConcurrent, "status": row.Status,
		"feature_mask": row.FeatureMask,
	})
}

func toIssuedLicenseData(license *model.License) *IssuedLicenseData {
	return &IssuedLicenseData{
		LicenseData: *toLicenseData(ToEntityLicense(license)),
		LicenseKey:  license.LicenseKey,
	}
}
