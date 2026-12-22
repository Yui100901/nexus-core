package service

import (
	"context"
	"fmt"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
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
		store := repository.Use(tx)
		exists, err := store.ProductExists(cmd.ProductID)
		if err != nil {
			return err
		}
		if !exists {
			return ErrNotFound("product not found")
		}
		duplicate, err := store.ProductVersionCodeExists(cmd.ProductID, cmd.VersionCode)
		if err != nil {
			return err
		}
		if duplicate {
			return ErrConflict("version code already exists")
		}
		if err := store.CreateProductVersion(version); err != nil {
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
		store := repository.Use(tx)
		v, err := store.ProductVersionForUpdate(cmd.VersionID)
		if repository.IsNotFound(err) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		if v.ProductID != cmd.ProductID {
			return ErrBadRequest("version does not belong to product")
		}
		if !ToEntityVersion(v).IsDraft() {
			return ErrConflict("only unreleased versions can be published")
		}

		now := time.Now().UTC()
		if cmd.ReleaseDate == nil {
			return publishVersion(ctx, tx, v, now, "release_version")
		}
		date := cmd.ReleaseDate.UTC()
		if !date.After(now) {
			return publishVersion(ctx, tx, v, date, "release_version")
		}
		if err := store.ScheduleProductVersion(v.ID, date); err != nil {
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
	release := ToEntityVersion(v)
	if !release.PublishAt(date) {
		return ErrConflict("version no longer unreleased")
	}
	store := repository.Use(tx)
	changed, err := store.PublishProductVersion(v.ProductID, v.ID, date)
	if err != nil {
		return WrapInternal("release version failed", err)
	}
	if !changed {
		return ErrConflict("version no longer unreleased")
	}
	if err := store.InitializeProductMinimum(v.ProductID, v.ID); err != nil {
		return WrapInternal("update min supported version failed", err)
	}
	v.Status, v.ReleaseDate = release.Status, release.ReleaseDate
	return recordAuditLog(ctx, tx, "product", v.ProductID, action, map[string]any{
		"version_id": v.ID, "release_date": date,
	})
}

func (s *ProductService) ReleaseDueProductVersions(ctx context.Context) error {
	return s.releaseDueProductVersionsAt(ctx, time.Now().UTC())
}

func (s *ProductService) releaseDueProductVersionsAt(ctx context.Context, now time.Time) error {
	db := s.rt.db().WithContext(ctx)
	versions, err := repository.Use(db).ScheduledProductVersions(now)
	if err != nil {
		return WrapInternal("list due product versions failed", err)
	}
	for _, candidate := range entity.DueVersions(versions, now) {
		if err := db.Transaction(func(tx *gorm.DB) error {
			// A different worker or administrator may have published, removed
			// or rescheduled this version since the initial scan.
			v, err := repository.Use(tx).ProductVersionForUpdate(candidate.ID)
			if repository.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return WrapInternal("get scheduled version failed", err)
			}
			if !ToEntityVersion(v).ScheduledFor(*candidate.ReleaseDate) {
				return nil
			}
			return publishVersion(ctx, tx, v, *v.ReleaseDate, "release_due_version")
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
		store := repository.Use(tx)
		version, err := store.OwnedProductVersionForUpdate(cmd.ProductID, cmd.VersionID)
		if repository.IsNotFound(err) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		product, err := store.ProductForUpdate(cmd.ProductID)
		if repository.IsNotFound(err) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if ToEntityProduct(product, nil).IsMinimumVersion(cmd.VersionID) {
			return ErrConflict("min supported version cannot be deprecated")
		}
		if err := store.DeprecateProductVersion(version.ID); err != nil {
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
		store := repository.Use(tx)
		product, err := store.ProductByID(cmd.ProductID)
		if repository.IsNotFound(err) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if ToEntityProduct(product, nil).IsMinimumVersion(cmd.VersionID) {
			return ErrConflict("min supported version cannot be deleted")
		}

		version, err := store.ProductVersionByID(cmd.ProductID, cmd.VersionID)
		if repository.IsNotFound(err) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}

		if err := store.DeleteProductVersion(version); err != nil {
			return WrapInternal("delete product version failed", err)
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "delete_version", map[string]any{
			"version_id": cmd.VersionID, "previous_status": version.Status,
		})
	})
}
