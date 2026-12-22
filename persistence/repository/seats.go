package repository

import (
	"database/sql"
	"slices"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Use the writer's wall clock across hosts. SQLite processes run on one host.
// Do not use PostgreSQL CURRENT_TIMESTAMP: it predates any lock wait.
func (s Store) SeatTime() (time.Time, error) {
	var sql string
	switch s.db.Dialector.Name() {
	case "mysql":
		sql = "SELECT CAST(UNIX_TIMESTAMP(NOW(6)) * 1000000 AS SIGNED)"
	case "postgres":
		sql = "SELECT CAST(EXTRACT(EPOCH FROM clock_timestamp()) * 1000000 AS BIGINT)"
	default:
		return time.Now(), nil
	}
	var micros int64
	if err := s.db.Raw(sql).Scan(&micros).Error; err != nil {
		return time.Time{}, err
	}
	return time.UnixMicro(micros), nil
}

// SeatTxOptions lets a count observe the previous holder's commit even
// after waiting for the license lock. A repeatable snapshot taken before
// that wait could miss the lease on PostgreSQL.
func (s Store) SeatTxOptions() *sql.TxOptions {
	opts := &sql.TxOptions{}
	if !s.IsSQLite() {
		opts.Isolation = sql.LevelReadCommitted
	}
	return opts
}

// AcquireSeatWriter is the first statement in the transaction on SQLite.
// It acquires the writer lock before any read snapshot, as FOR UPDATE is ignored.
func (s Store) AcquireSeatWriter(licenseID uint) error {
	if !s.IsSQLite() {
		return nil
	}
	return s.db.Exec("UPDATE license SET lifecycle_version = lifecycle_version WHERE id = ?", licenseID).Error
}

func (s Store) LockSeatLicense(licenseID, productID uint) (*model.License, error) {
	var row model.License
	err := s.db.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND product_id = ?", licenseID, productID).Take(&row).Error
	return &row, err
}

func (s Store) LockSeatProduct(productID uint) (entity.ProductStatus, error) {
	var row model.Product
	err := s.db.Clauses(clause.Locking{Strength: "SHARE"}).Select("status").Where("id = ?", productID).Take(&row).Error
	return entity.ProductStatus(row.Status), err
}

func (s Store) CountOtherSeats(licenseID, bindingID uint, now time.Time) (int64, error) {
	var other int64
	err := s.db.Model(&model.NodeLicenseBinding{}).
		Where("license_id = ? AND seat_until_ns > ? AND id <> ? AND status = ?",
			licenseID, now.UnixNano(), bindingID, entity.BindingStatusBound).Count(&other).Error
	return other, err
}

// SeatClaim fences unbind/rebind and suspend/restore races since preflight.
type SeatClaim struct {
	BindingID, NodeID, ProductID, LicenseID uint
	Epoch                                   uint64
}

func (s Store) seatEnrollment(stored *model.NodeLicenseBinding, claim SeatClaim) *gorm.DB {
	return s.db.Model(stored).
		Where("id = ? AND node_id = ? AND product_id = ? AND license_id = ?", claim.BindingID, claim.NodeID, claim.ProductID, claim.LicenseID).
		Where("status = ? AND seat_epoch = ?", entity.BindingStatusBound, claim.Epoch)
}

func (s Store) HasSeatEnrollment(claim SeatClaim) (bool, error) {
	var same int64
	err := s.seatEnrollment(&model.NodeLicenseBinding{}, claim).Count(&same).Error
	return same == 1, err
}

type SeatResult struct {
	Written          bool
	SessionExpiresNS int64
}

// WriteSeatLease preserves the start time of an active lease and places
// expired seats at the back. On SQLite a supplied digest also requires
// and refreshes that same live session in this single statement.
func (s Store) WriteSeatLease(claim SeatClaim, now, until time.Time, sessionHash string, idleTimeout time.Duration) (SeatResult, error) {
	var stored model.NodeLicenseBinding
	enrollment := s.seatEnrollment(&stored, claim)
	fields := map[string]any{
		"seat_started_ns": gorm.Expr("CASE WHEN seat_until_ns > ? THEN seat_started_ns ELSE ? END", now.UnixNano(), now.UnixNano()),
		"seat_until_ns":   until.UnixNano(),
	}

	var result *gorm.DB
	if sessionHash != "" {
		// A concurrent refresh can have advanced the deadline since preflight.
		// Return the exact persisted value without an extra query.
		query := enrollment.Clauses(clause.Returning{Columns: []clause.Column{{Name: "session_expires_ns"}}})
		refresh := time.Now()
		result = updateLiveSession(query, fields, sessionHash, refresh.UnixNano(), refresh.Add(idleTimeout).UnixNano())
	} else {
		result = enrollment.UpdateColumns(fields)
	}
	return SeatResult{Written: result.RowsAffected == 1, SessionExpiresNS: stored.SessionExpiresNS}, result.Error
}

// Rows upgraded with a live lease and no start time precede new arrivals.
func (s Store) ExcessSeatIDs(licenseID uint, limit int, now time.Time) ([]uint, error) {
	var excess []uint
	err := s.db.Model(&model.NodeLicenseBinding{}).
		Where("license_id = ? AND status = ? AND seat_until_ns > ?", licenseID, entity.BindingStatusBound, now.UnixNano()).
		Order("seat_started_ns, node_id").Offset(limit).Pluck("id", &excess).Error
	return excess, err
}

func (s Store) ReleaseExcessSeats(excess []uint) error {
	for ids := range slices.Chunk(excess, 400) {
		// Fence in-flight refreshes but leave the bindings and credentials
		// usable for a fresh heartbeat once there is room.
		err := s.db.Model(&model.NodeLicenseBinding{}).Where("id IN ?", ids).
			UpdateColumns(map[string]any{"seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch + 1")}).Error
		if err != nil {
			return err
		}
	}
	return nil
}

type OnlineSeat struct {
	ProductID, LicenseID, NodeID uint
	DeviceCode                   string
	ExpiredAt                    *time.Time
}

// OnlineSeats builds all counters from one joined snapshot. Expired leases
// need no cleanup because the next heartbeat reuses the binding row.
func (s Store) OnlineSeats(now time.Time) ([]OnlineSeat, error) {
	var rows []OnlineSeat
	err := s.db.Table("node_license_binding AS b").
		Select("b.product_id, b.license_id, b.node_id, n.device_code, l.expired_at").
		Joins("JOIN node n ON n.id = b.node_id AND n.deleted_at IS NULL AND n.status = ?", entity.NodeStatusNormal).
		Joins("JOIN product p ON p.id = b.product_id AND p.deleted_at IS NULL AND p.status = ?", entity.ProductStatusEnabled).
		Joins("JOIN license l ON l.id = b.license_id AND l.product_id = b.product_id AND l.deleted_at IS NULL AND l.status IN (?, ?)", entity.StatusActive, entity.StatusExpired).
		Where("b.deleted_at IS NULL AND b.status = ? AND b.seat_until_ns > ?", entity.BindingStatusBound, now.UnixNano()).
		Order("b.license_id, b.node_id").Find(&rows).Error
	return rows, err
}
