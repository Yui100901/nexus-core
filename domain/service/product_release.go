package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Only scheduled drafts have a release date. An immediate release gets the
// server clock, and a held draft discards any stale value sent by a client.
func (s *ProductService) CreateProductVersion(ctx context.Context, cmd CreateProductVersionCommand) (*ProductVersionData, error) {
	version := &model.ProductVersion{
		ProductID:   cmd.ProductID,
		VersionCode: cmd.VersionCode,
		Description: cmd.Description,
		Status:      int(entity.VersionStatusUnreleased),
		IsEnabled:   true,
	}
	switch cmd.Method {
	case ReleaseScheduled:
		if cmd.ReleaseDate == nil || cmd.ReleaseDate.IsZero() {
			return nil, ErrBadRequest("release_date is required for scheduled release")
		}
		date := cmd.ReleaseDate.UTC()
		version.ReleaseDate = &date
	case ReleaseImmediate, ReleaseHold:
	default:
		return nil, ErrBadRequest("release_method must be 0, 1 or 2")
	}

	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		product, err := GetProductEntityByID(ctx, tx, cmd.ProductID)
		if err != nil {
			return err
		}
		if product == nil {
			return ErrNotFound("product not found")
		}
		if product.ExistsVersionCode(cmd.VersionCode) {
			return ErrConflict("version code already exists")
		}
		if err := productVersionRepo.Create(ctx, tx, version); err != nil {
			return err
		}

		now := time.Now().UTC()
		if cmd.Method == ReleaseImmediate {
			return publishVersion(ctx, tx, version, now, "release_version")
		}
		if cmd.Method == ReleaseScheduled && !version.ReleaseDate.After(now) {
			return publishVersion(ctx, tx, version, *version.ReleaseDate, "release_due_version")
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "create_version", map[string]any{
			"version_id": version.ID, "release_method": cmd.Method, "release_date": version.ReleaseDate,
		})
	})
	if err != nil {
		return nil, err
	}
	return toProductVersionData(version), nil
}

// ReleaseVersion publishes now or explicitly schedules an unreleased draft.
func (s *ProductService) ReleaseVersion(ctx context.Context, cmd ReleaseNewVersionCommand) error {
	if cmd.ProductID == 0 || cmd.VersionID == 0 {
		return ErrBadRequest("product_id and version_id are required")
	}
	if cmd.ReleaseDate != nil && cmd.ReleaseDate.IsZero() {
		return ErrBadRequest("invalid release_date")
	}
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var v model.ProductVersion
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", cmd.VersionID).First(&v).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		if v.ProductID != cmd.ProductID {
			return ErrBadRequest("version does not belong to product")
		}
		if v.Status != int(entity.VersionStatusUnreleased) {
			return ErrConflict("only unreleased versions can be published")
		}

		now := time.Now().UTC()
		if cmd.ReleaseDate == nil {
			return publishVersion(ctx, tx, &v, now, "release_version")
		}
		date := cmd.ReleaseDate.UTC()
		if !date.After(now) {
			return publishVersion(ctx, tx, &v, date, "release_version")
		}
		if err := tx.Model(&model.ProductVersion{}).
			Where("id = ? AND status = ?", v.ID, entity.VersionStatusUnreleased).
			Update("release_date", date).Error; err != nil {
			return WrapInternal("schedule version release failed", err)
		}
		return recordAuditLog(ctx, tx, "product", v.ProductID, "schedule_version_release", map[string]any{
			"version_id": v.ID, "release_date": date,
		})
	})
}

// The state transition, first minimum version and audit share one transaction.
func publishVersion(ctx context.Context, tx *gorm.DB, v *model.ProductVersion, date time.Time, action string) error {
	date = date.UTC()
	result := tx.Model(&model.ProductVersion{}).
		Where("id = ? AND product_id = ? AND status = ?", v.ID, v.ProductID, entity.VersionStatusUnreleased).
		Updates(map[string]any{"status": entity.VersionStatusAvailable, "release_date": date})
	if result.Error != nil {
		return WrapInternal("release version failed", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrConflict("version no longer unreleased")
	}
	if err := tx.Model(&model.Product{}).
		Where("id = ? AND min_supported_version_id IS NULL", v.ProductID).
		Update("min_supported_version_id", v.ID).Error; err != nil {
		return WrapInternal("update min supported version failed", err)
	}
	v.Status, v.ReleaseDate = int(entity.VersionStatusAvailable), &date
	return recordAuditLog(ctx, tx, "product", v.ProductID, action, map[string]any{
		"version_id": v.ID, "release_date": date,
	})
}

func (s *ProductService) ReleaseDueProductVersions(ctx context.Context) error {
	return s.releaseDueProductVersionsAt(ctx, time.Now().UTC())
}

func (s *ProductService) releaseDueProductVersionsAt(ctx context.Context, now time.Time) error {
	db := s.rt.db().WithContext(ctx)
	pending := db.Select("id", "release_date").
		Where("status = ? AND release_date IS NOT NULL", entity.VersionStatusUnreleased)
	// SQLite orders DATETIME text by wall clock, ignoring historical offsets.
	// Parse those rows before comparing instants and choosing the first minimum.
	if db.Dialector.Name() != "sqlite" {
		pending = pending.Where("release_date <= ?", now.UTC())
	}
	var versions []model.ProductVersion
	if err := pending.Find(&versions).Error; err != nil {
		return WrapInternal("list due product versions failed", err)
	}
	due := versions[:0]
	for _, v := range versions {
		if v.ReleaseDate != nil && !v.ReleaseDate.IsZero() && !v.ReleaseDate.After(now) {
			due = append(due, v)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		a, b := due[i], due[j]
		if a.ReleaseDate.Equal(*b.ReleaseDate) {
			return a.ID < b.ID
		}
		return a.ReleaseDate.Before(*b.ReleaseDate)
	})
	for _, candidate := range due {
		if err := db.Transaction(func(tx *gorm.DB) error {
			// A different worker or administrator may have published, removed
			// or rescheduled this version since the initial scan.
			var v model.ProductVersion
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", candidate.ID).First(&v).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return WrapInternal("get scheduled version failed", err)
			}
			if v.Status != int(entity.VersionStatusUnreleased) || v.ReleaseDate == nil || !v.ReleaseDate.Equal(*candidate.ReleaseDate) {
				return nil
			}
			return publishVersion(ctx, tx, &v, *v.ReleaseDate, "release_due_version")
		}); err != nil {
			return err
		}
	}
	return nil
}

// StartScheduledReleaseWorker retains the asynchronous entry point.
func (s *ProductService) StartScheduledReleaseWorker(ctx context.Context, interval time.Duration) {
	go s.RunScheduledReleaseWorker(ctx, interval)
}

// RunScheduledReleaseWorker performs an initial scan and runs until cancellation.
// The owner can join this loop before closing its database.
func (s *ProductService) RunScheduledReleaseWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.ReleaseDueProductVersions(ctx); err != nil && ctx.Err() == nil {
			fmt.Printf("release due product versions failed: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *ProductService) DeprecateVersion(ctx context.Context, cmd DeprecateVersionCommand) error {
	if cmd.ProductID == 0 || cmd.VersionID == 0 {
		return ErrBadRequest("product_id and version_id are required")
	}
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var version model.ProductVersion
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND product_id = ?", cmd.VersionID, cmd.ProductID).First(&version).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		var product model.Product
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&product, cmd.ProductID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if product.MinSupportedVersionID != nil && *product.MinSupportedVersionID == cmd.VersionID {
			return ErrConflict("min supported version cannot be deprecated")
		}
		if err := tx.Model(&model.ProductVersion{}).Where("id = ?", version.ID).Update("status", entity.VersionStatusDeprecated).Error; err != nil {
			return WrapInternal("deprecate version failed", err)
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "deprecate_version", map[string]any{
			"version_id": cmd.VersionID, "previous_status": version.Status, "status": entity.VersionStatusDeprecated,
		})
	})
}

func (s *ProductService) DeleteProductVersion(ctx context.Context, cmd DeleteProductVersionCommand) error {
	if cmd.ProductID == 0 || cmd.VersionID == 0 {
		return ErrBadRequest("product_id and version_id are required")
	}

	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var product model.Product
		err := tx.Where("id = ?", cmd.ProductID).First(&product).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if product.MinSupportedVersionID != nil && *product.MinSupportedVersionID == cmd.VersionID {
			return ErrConflict("min supported version cannot be deleted")
		}

		var version model.ProductVersion
		err = tx.Where("id = ? AND product_id = ?", cmd.VersionID, cmd.ProductID).First(&version).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}

		if err := tx.Delete(&version).Error; err != nil {
			return WrapInternal("delete product version failed", err)
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "delete_version", map[string]any{
			"version_id": cmd.VersionID, "previous_status": version.Status,
		})
	})
}
