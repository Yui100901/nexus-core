package repository

import (
	"errors"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// LicenseRenewalSnapshot carries only the columns used in a renewal. A single
// indexed read covers both the current grant and a possible replay.
type LicenseRenewalSnapshot struct {
	model.License
	PreviousHours *int
}

func (s Store) LicenseForRenewal(id uint, operationID string) (*LicenseRenewalSnapshot, error) {
	var row LicenseRenewalSnapshot
	const fields = "license.id, license.lifecycle_version, license.status, license.validity_hours, license.expired_at"
	query := s.db.Model(&model.License{}).Where("license.id = ?", id)
	if operationID == "" {
		query = query.Select(fields)
	} else {
		query = query.Select(fields+", r.extra_hours AS previous_hours").
			Joins("LEFT JOIN license_renewal AS r ON r.license_id = license.id AND r.operation_id = ?", operationID)
	}
	result := query.Find(&row)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	return &row, nil
}

// ApplyRenewal compares both the captured lifecycle version and stored status.
// Leave the status index alone unless renewal actually changes that state.
func (s Store) ApplyRenewal(before *LicenseRenewalSnapshot, after *entity.License) (bool, error) {
	changes := map[string]any{
		"validity_hours": after.ValidityHours, "expired_at": after.ExpiredAt,
		"lifecycle_version": gorm.Expr("lifecycle_version + 1"),
	}
	if int(after.Status) != before.Status {
		changes["status"] = int(after.Status)
	}
	result := s.db.Model(&model.License{}).
		Where("id = ? AND lifecycle_version = ? AND status = ?", before.ID, before.LifecycleVersion, before.Status).
		Updates(changes)
	return result.RowsAffected == 1, result.Error
}

func (s Store) RecordRenewal(id uint, operationID string, hours int) error {
	return s.db.Create(&model.LicenseRenewal{LicenseID: id, OperationID: operationID, ExtraHours: hours}).Error
}

// SQLiteContention detects BUSY and LOCKED, including their extended codes.
func (s Store) SQLiteContention(err error) bool {
	var coded interface{ Code() int }
	if err == nil || s.db.Dialector.Name() != "sqlite" || !errors.As(err, &coded) {
		return false
	}
	code := coded.Code() & 0xff
	return code == 5 || code == 6
}
