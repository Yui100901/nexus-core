package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

type LicenseFilter struct {
	ProductID *uint
	Status    *int
	KeySuffix *string
	Page
}

func (s Store) LicensesAt(now time.Time, filter LicenseFilter) ([]model.License, error) {
	query := s.db.Model(&model.License{}).Order("id DESC")
	if filter.ProductID != nil {
		query = query.Where("product_id = ?", *filter.ProductID)
	}
	if filter.KeySuffix != nil {
		query = query.Where("license_key LIKE ?", "%"+*filter.KeySuffix)
	}
	return findLicensesAt(query, now, filter.Status, filter.Page)
}

// findLicensesAt mirrors License.CalculateStatus. Inactive and revoked are
// authoritative. For both other stored states expiry alone decides membership.
func findLicensesAt(query *gorm.DB, now time.Time, status *int, page Page) ([]model.License, error) {
	if status != nil {
		target := entity.LicenseStatus(*status)
		switch target {
		case entity.StatusActive, entity.StatusExpired:
			query = query.Where("status IN ?", []int{int(entity.StatusActive), int(entity.StatusExpired)})
			if query.Dialector.Name() == "sqlite" {
				return sqliteLicensesAt(query, now, target, page.Offset, page.Limit)
			}
			if target == entity.StatusExpired {
				query = query.Where("expired_at < ?", now)
			} else {
				query = query.Where("expired_at IS NULL OR expired_at >= ?", now)
			}
		default:
			query = query.Where("status = ?", *status)
		}
	}
	query = page.apply(query)
	var licenses []model.License
	err := query.Find(&licenses).Error
	return licenses, err
}

// SQLite stores timestamps as text with offsets. Lexical comparison can
// misorder instants and SQLite date functions lose sub-millisecond precision.
// Stream candidates through the same driver decoder used by detail reads.
// Count only matching rows toward the page and stop once the page is full.
func sqliteLicensesAt(query *gorm.DB, now time.Time, target entity.LicenseStatus, offset, limit int) ([]model.License, error) {
	rows, err := query.Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var licenses []model.License
	for rows.Next() {
		var row model.License
		if err := query.ScanRows(rows, &row); err != nil {
			return nil, err
		}
		if entity.LicenseStatus(row.Status).At(now, row.ExpiredAt) != target {
			continue
		}
		if offset > 0 {
			offset--
			continue
		}
		licenses = append(licenses, row)
		if limit > 0 && len(licenses) == limit {
			break
		}
	}
	return licenses, rows.Err()
}
