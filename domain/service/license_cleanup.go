package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const cleanupBatchSize = 500

type LicenseCleanupOptions struct {
	ProductID      uint      `json:"product_id"`
	AllProducts    bool      `json:"all_products"`
	Cutoff         time.Time `json:"cutoff" binding:"required"`
	IncludeRevoked bool      `json:"include_revoked"`
}

type LicenseCleanupPreview struct {
	LicenseCleanupOptions
	PreviewID string    `json:"preview_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Expired   int       `json:"expired"`  // Selected expired licenses
	Revoked   int       `json:"revoked"`  // Selected revoked licenses
	Deferred  int       `json:"deferred"` // Eligible beyond this batch
}

type LicenseCleanupCommand struct {
	PreviewID string `json:"preview_id" binding:"required"`
	Confirm   bool   `json:"confirm" binding:"required"`
}

type LicenseCleanupResult struct {
	Processed int `json:"processed"`
	Skipped   int `json:"skipped"`
	Failed    int `json:"failed"`
}

type cleanupCandidate struct {
	ID, ProductID uint
	Version       uint64
	Status        entity.LicenseStatus
	UpdatedAt     time.Time
}

type cleanupSnapshot struct {
	Options    LicenseCleanupOptions
	Candidates []cleanupCandidate
}

// Require a strict cutoff. There is no historical revoked_at column, so later
// edits to a revoked license conservatively extend its retention.
func (o LicenseCleanupOptions) eligible(row *model.License, now time.Time) (cleanupCandidate, bool) {
	if !o.AllProducts && o.ProductID != row.ProductID {
		return cleanupCandidate{}, false
	}
	status := ToEntityLicense(row).CalculateStatus(now)
	c := cleanupCandidate{row.ID, row.ProductID, row.LifecycleVersion, status, row.UpdatedAt}
	switch status {
	case entity.StatusExpired:
		return c, row.ExpiredAt.Before(o.Cutoff)
	case entity.StatusRevoked:
		return c, o.IncludeRevoked && !row.UpdatedAt.IsZero() && row.UpdatedAt.Before(o.Cutoff)
	}
	return cleanupCandidate{}, false
}

func cleanupQuery(db *gorm.DB) *gorm.DB {
	return db.Model(&model.License{}).Select("id", "product_id", "status", "lifecycle_version", "expired_at", "updated_at").Order("id")
}

func (s *LicenseService) PreviewLicenseCleanup(ctx context.Context, o LicenseCleanupOptions) (*LicenseCleanupPreview, error) {
	now := time.Now()
	if o.Cutoff.IsZero() || o.Cutoff.After(now) || o.AllProducts == (o.ProductID != 0) {
		return nil, ErrBadRequest("provide a past cutoff and either product_id or all_products=true")
	}
	db := global.DB.WithContext(ctx)
	query := cleanupQuery(db).Where("status IN ?", []entity.LicenseStatus{entity.StatusActive, entity.StatusExpired, entity.StatusRevoked})
	if !o.AllProducts {
		query = query.Where("product_id = ?", o.ProductID)
	}
	out := &LicenseCleanupPreview{LicenseCleanupOptions: o}
	snapshot := cleanupSnapshot{Options: o}
	var rows []model.License
	// Compare decoded instants, not SQLite's offset-bearing timestamp strings.
	err := query.FindInBatches(&rows, cleanupBatchSize, func(_ *gorm.DB, _ int) error {
		for i := range rows {
			c, ok := o.eligible(&rows[i], now)
			if !ok {
				continue
			}
			if len(snapshot.Candidates) == cleanupBatchSize {
				out.Deferred++
				continue
			}
			snapshot.Candidates = append(snapshot.Candidates, c)
			if c.Status == entity.StatusRevoked {
				out.Revoked++
			} else {
				out.Expired++
			}
		}
		return nil
	}).Error
	if err != nil {
		return nil, WrapInternal("preview license cleanup failed", err)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, WrapInternal("encode license cleanup preview failed", err)
	}
	now = time.Now().UTC()
	if err := db.Where("expires_at < ?", now).Delete(&model.LicenseCleanupPreview{}).Error; err != nil {
		return nil, WrapInternal("expire old previews failed", err)
	}
	out.PreviewID, out.ExpiresAt = uuid.NewString(), now.Add(15*time.Minute)
	if err := db.Create(&model.LicenseCleanupPreview{
		ID: out.PreviewID, Operator: auditOperator(ctx), ExpiresAt: out.ExpiresAt, Snapshot: raw,
	}).Error; err != nil {
		return nil, WrapInternal("save license cleanup preview failed", err)
	}
	return out, nil
}

func (s *LicenseService) CleanInvalidLicense(ctx context.Context, cmd LicenseCleanupCommand) (*LicenseCleanupResult, error) {
	if !cmd.Confirm || cmd.PreviewID == "" {
		return nil, ErrBadRequest("preview_id and confirm=true required")
	}
	selected := 0
	result := &LicenseCleanupResult{}
	removed := make(map[uint]bool)
	match := func(key *monitor.OnlineNodeKey) bool { return removed[key.LicenseID] }
	err := releaseAfterCommit(ctx, match, func(tx *gorm.DB) error {
		var p model.LicenseCleanupPreview
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", cmd.PreviewID).First(&p).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		now := time.Now()
		if err != nil || !now.Before(p.ExpiresAt) || p.Operator != auditOperator(ctx) {
			return ErrConflict("missing or expired cleanup preview, preview again")
		}
		var snapshot cleanupSnapshot
		if err := json.Unmarshal(p.Snapshot, &snapshot); err != nil {
			return err
		}
		selected = len(snapshot.Candidates)
		if p.ExecutedAt != nil {
			result.Skipped = selected
			return nil
		}
		if err := tx.Model(&p).Update("executed_at", now).Error; err != nil {
			return err
		}
		// Claim the preview before reading licenses. SQLite now holds the
		// writer lock. On other databases lock the candidate rows themselves.
		var ids []uint
		expected := make(map[uint]cleanupCandidate, selected)
		for _, c := range snapshot.Candidates {
			ids = append(ids, c.ID)
			expected[c.ID] = c
		}
		var rows []model.License
		if err := cleanupQuery(tx).Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Find(&rows).Error; err != nil {
			return err
		}
		ids = ids[:0]
		for i := range rows {
			c, ok := snapshot.Options.eligible(&rows[i], now)
			before := expected[rows[i].ID]
			if !ok || c.ProductID != before.ProductID || c.Status != before.Status || c.Version != before.Version || !c.UpdatedAt.Equal(before.UpdatedAt) {
				continue
			}
			ids = append(ids, c.ID)
			removed[c.ID] = true
		}
		result.Skipped = selected - len(ids)
		if len(ids) == 0 {
			return nil
		}
		if err := archiveLicenseRows(tx, ids); err != nil {
			return err
		}
		for _, id := range ids {
			before := expected[id]
			if err := recordAuditLog(ctx, tx, "license", id, "clean_invalid", map[string]any{
				"product_id": before.ProductID, "previous_status": before.Status,
				"cutoff": snapshot.Options.Cutoff, "all_products": snapshot.Options.AllProducts,
				"include_revoked": snapshot.Options.IncludeRevoked,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if selected == 0 {
			return nil, err
		}
		result.Failed = selected - result.Skipped
		return result, WrapInternal("license cleanup failed", err)
	}
	result.Processed = len(removed)
	return result, nil
}

// archiveLicenseRows runs under the license locks inside the caller's audit transaction.
func archiveLicenseRows(tx *gorm.DB, ids []uint) error {
	if err := tx.Model(&model.NodeLicenseBinding{}).Where("license_id IN ?", ids).Updates(map[string]any{
		"control_token_hash": "", "device_public": "", "device_serial": "", "recovery_hash": "", "recovery_until": 0,
		"session_token_hash": "", "session_expires_ns": 0,
		"seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch + 1"),
	}).Error; err != nil {
		return err
	}
	if err := invalidateLicenseCommands(tx, ids); err != nil {
		return err
	}
	for _, rel := range []any{&model.NodeLicenseBinding{}, &model.LicenseProductScope{}, &model.LicenseServiceScope{}} {
		if err := tx.Where("license_id IN ?", ids).Delete(rel).Error; err != nil {
			return err
		}
	}
	deletion := tx.Where("id IN ?", ids).Delete(&model.License{})
	if deletion.Error != nil {
		return deletion.Error
	}
	if deletion.RowsAffected != int64(len(ids)) {
		return errors.New("license cleanup affected an unexpected number of rows")
	}
	return nil
}

type ArchivedLicense struct {
	ID             uint                 `json:"id"`
	ProductID      uint                 `json:"product_id"`
	LicenseKeyHint string               `json:"license_key_hint"`
	Status         entity.LicenseStatus `json:"status"`
	ArchivedAt     time.Time            `json:"archived_at"`
}

func (s *LicenseService) ArchivedLicenses(ctx context.Context, id uint, offset, limit int) ([]ArchivedLicense, error) {
	query := global.DB.WithContext(ctx).Unscoped().Where("deleted_at IS NOT NULL")
	if id != 0 {
		query = query.Where("id = ?", id)
	}
	var rows []model.License
	if err := query.Select("id", "product_id", "license_key", "status", "expired_at", "deleted_at").Order("deleted_at DESC, id DESC").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, WrapInternal("read license archive failed", err)
	}
	out := make([]ArchivedLicense, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		out = append(out, ArchivedLicense{r.ID, r.ProductID, licenseKeyHint(r.LicenseKey), ToEntityLicense(r).CalculateStatus(r.DeletedAt.Time), r.DeletedAt.Time})
	}
	return out, nil
}

type ArchivedLicenseRenewal struct {
	OperationID string    `json:"operation_id"`
	ExtraHours  int       `json:"extra_hours"`
	CreatedAt   time.Time `json:"created_at"`
}

func (s *LicenseService) ArchivedLicenseRenewals(ctx context.Context, id uint, offset, limit int) ([]ArchivedLicenseRenewal, error) {
	var out []ArchivedLicenseRenewal
	db := global.DB.WithContext(ctx)
	archived := db.Unscoped().Model(&model.License{}).Select("id").Where("id = ? AND deleted_at IS NOT NULL", id)
	if err := db.Model(&model.LicenseRenewal{}).Where("license_id IN (?)", archived).
		Order("created_at DESC, operation_id").Offset(offset).Limit(limit).Find(&out).Error; err != nil {
		return nil, WrapInternal("read archived renewal events failed", err)
	}
	return out, nil
}
