package service

import (
	"context"
	"errors"
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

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
	if err := validateCreateLicenseCommand(cmd); err != nil {
		return nil, err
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
		rows[i] = model.License{
			ProductID:     cmd.ProductID,
			LicenseKey:    strings.ReplaceAll(uuid.New().String(), "-", ""),
			ValidityHours: cmd.ValidityHours,
			Status:        int(entity.StatusInactive),
			MaxNodes:      cmd.MaxNodes,
			MaxConcurrent: cmd.MaxConcurrent,
			FeatureMask:   cmd.FeatureMask,
			Remark:        cmd.Remark,
		}
	}
	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// DeleteProduct checks for issued licenses in its own transaction.
		// Keep the live product check and inserts together so a concurrent
		// deletion cannot leave licenses pointing to a removed product.
		var product model.Product
		if err := tx.Select("id").First(&product, cmd.ProductID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound("product not found")
			}
			return WrapInternal("get product failed", err)
		}

		if batch {
			if err := licenseRepo.BatchCreateLicense(ctx, tx, rows); err != nil {
				return WrapInternal("batch create licenses failed", err)
			}
		} else if err := licenseRepo.Create(ctx, tx, &rows[0]); err != nil {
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

func validateCreateLicenseCommand(cmd CreateLicenseCommand) error {
	if cmd.ProductID == 0 {
		return ErrBadRequest("product_id is required")
	}
	if cmd.ValidityHours <= 0 {
		return ErrBadRequest("validity_hours must be greater than 0")
	}
	if cmd.MaxNodes < 0 {
		return ErrBadRequest("max_nodes must be greater than or equal to 0")
	}
	if cmd.MaxConcurrent < 0 {
		return ErrBadRequest("max_concurrent must be greater than or equal to 0")
	}
	return validateFeatureMask(cmd.FeatureMask)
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
