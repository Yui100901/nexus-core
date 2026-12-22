package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/repository"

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
	db := s.rt.db().WithContext(ctx)
	for attempt := 1; attempt <= 12; attempt++ {
		err := s.renewOnce(ctx, db, cmd)
		if !errors.Is(err, errStaleLicense) && !repository.Use(db).SQLiteContention(err) {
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

func (s *LicenseService) renewOnce(ctx context.Context, db *gorm.DB, cmd RenewLicenseCommand) error {
	// Read both sides of an idempotent renewal in one snapshot, outside
	// the write transaction. Release the connection before waiting for the
	// license lock. A concurrent change still invalidates the CAS below.
	row, err := repository.Use(db).LicenseForRenewal(cmd.ID, cmd.OperationID)
	if repository.IsNotFound(err) {
		return ErrNotFound("license not found")
	}
	if err != nil {
		return WrapInternal("get license failed", err)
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

	unlock, err := s.rt.locks().LockLicense(ctx, cmd.ID)
	if err != nil {
		return err
	}
	defer unlock()
	now := time.Now()
	license := ToEntityLicense(&row.License)
	wasExpired := license.LeaseEnded(now)
	license.Renew(now, cmd.ExtraHours)
	err = db.Transaction(func(tx *gorm.DB) error {
		store := repository.Use(tx)
		changed, err := store.ApplyRenewal(row, license)
		if err != nil {
			return WrapInternal("renew license failed", err)
		}
		if !changed {
			return errStaleLicense
		}
		if wasExpired || license.Status == entity.StatusExpired {
			if err := s.rt.clearBindingSession(tx, repository.LicenseBindings(license.ID), false); err != nil {
				return err
			}
		}
		if cmd.OperationID != "" {
			if err := store.RecordRenewal(cmd.ID, cmd.OperationID, cmd.ExtraHours); err != nil {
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
		s.rt.monitor().ReleaseMatching(licenseSeats(row.ID))
	} else if (row.ExpiredAt != nil && row.ExpiredAt.Before(window)) ||
		(license.ExpiredAt != nil && license.ExpiredAt.Before(window)) {
		s.rt.monitor().UpdateLicenseDeadline(row.ID, license.ExpiredAt)
	}
	return nil
}
