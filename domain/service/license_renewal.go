package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

var (
	renewalOperationID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	errStaleLicense    = errors.New("license version changed")
)

// RenewLicense 读取快照后用条件更新提交。冲突时重读最新状态与有效期，禁止重放旧结果。
func (s *LicenseService) RenewLicense(ctx context.Context, cmd RenewLicenseCommand) error {
	if cmd.ID == 0 {
		return ErrBadRequest("id is required")
	}
	if cmd.ExtraHours == 0 {
		return ErrBadRequest("extra_hours must not be 0")
	}
	if cmd.OperationID != "" && !renewalOperationID.MatchString(cmd.OperationID) {
		return ErrBadRequest("invalid operation_id")
	}
	// 对所有数据库使用相同的大小写规则。
	cmd.OperationID = strings.ToLower(cmd.OperationID)
	db := global.DB.WithContext(ctx)
	for attempt := 1; attempt <= 12; attempt++ {
		err := renewOnce(ctx, db, cmd)
		if !errors.Is(err, errStaleLicense) && !sqliteContention(db, err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Millisecond):
		}
	}
	return ErrConflict("license changed concurrently, retry renewal")
}

// SQLite 文件库允许多个连接时，写者竞争可能早于版本条件判断返回 BUSY 或 LOCKED。
func sqliteContention(db *gorm.DB, err error) bool {
	var coded interface{ Code() int }
	if err == nil || db.Dialector.Name() != "sqlite" || !errors.As(err, &coded) {
		return false
	}
	code := coded.Code() & 0xff
	return code == 5 || code == 6
}

func renewOnce(ctx context.Context, db *gorm.DB, cmd RenewLicenseCommand) error {
	// Read both sides of an idempotent renewal in one snapshot, outside
	// the write transaction. Release the connection before waiting for the
	// license lock. A concurrent change still invalidates the CAS below.
	var row struct {
		model.License
		PreviousHours *int
	}
	const fields = `license.id, license.lifecycle_version, license.status, license.validity_hours, license.expired_at`
	query := db.Model(&model.License{}).Where("license.id = ?", cmd.ID)
	if cmd.OperationID == "" {
		query = query.Select(fields)
	} else {
		query = query.Select(fields+", r.extra_hours AS previous_hours").
			Joins(`LEFT JOIN license_renewal AS r ON r.license_id = license.id AND r.operation_id = ?`, cmd.OperationID)
	}
	result := query.Find(&row)
	if result.Error != nil {
		return WrapInternal("get license failed", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound("license not found")
	}
	if row.Status == int(entity.StatusRevoked) {
		return ErrForbidden("revoked license must be restored before renew")
	}
	if row.PreviousHours != nil {
		if *row.PreviousHours != cmd.ExtraHours {
			return ErrConflict("operation_id already used with different extra_hours")
		}
		return nil
	}

	unlock, err := lockLicense(ctx, cmd.ID)
	if err != nil {
		return err
	}
	defer unlock()
	now := time.Now()
	license := ToEntityLicense(&row.License)
	wasExpired := row.ExpiredAt != nil && !row.ExpiredAt.After(now)
	license.Renew(now, cmd.ExtraHours)
	changes := map[string]any{
		"validity_hours":    license.ValidityHours,
		"expired_at":        license.ExpiredAt,
		"lifecycle_version": gorm.Expr("lifecycle_version + 1"),
	}
	// Avoid rewriting SQLite's status index for a normal extension.
	// Always include the original status in the update predicate.
	if int(license.Status) != row.Status {
		changes["status"] = int(license.Status)
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&model.License{}).
			Where("id = ? AND lifecycle_version = ? AND status = ?", row.ID, row.LifecycleVersion, row.Status).
			Updates(changes)
		if result.Error != nil {
			return WrapInternal("renew license failed", result.Error)
		}
		if result.RowsAffected != 1 {
			return errStaleLicense
		}
		if wasExpired || license.Status == entity.StatusExpired {
			if err := clearBindingSession(tx.Where("license_id = ?", license.ID), false); err != nil {
				return err
			}
		}
		if cmd.OperationID != "" {
			entry := model.LicenseRenewal{LicenseID: cmd.ID, OperationID: cmd.OperationID, ExtraHours: cmd.ExtraHours}
			if err := tx.Create(&entry).Error; err != nil {
				return WrapInternal("record renewal operation failed", err)
			}
		}
		return recordAuditLog(ctx, tx, "license", license.ID, "renew", map[string]any{
			"operation_id":            cmd.OperationID,
			"extra_hours":             cmd.ExtraHours,
			"previous_validity_hours": row.ValidityHours,
			"validity_hours":          license.ValidityHours,
			"previous_expired_at":     row.ExpiredAt,
			"expired_at":              license.ExpiredAt,
		})
	})
	if err != nil {
		return err
	}
	// A deadline more than one idle window away cannot cap any current seat.
	window := now.Add(seatTimeout)
	if wasExpired {
		monitor.GlobalMonitor.ReleaseMatching(licenseSeats(row.ID))
	} else if (row.ExpiredAt != nil && row.ExpiredAt.Before(window)) ||
		(license.ExpiredAt != nil && license.ExpiredAt.Before(window)) {
		monitor.GlobalMonitor.UpdateLicenseDeadline(row.ID, license.ExpiredAt)
	}
	return nil
}
