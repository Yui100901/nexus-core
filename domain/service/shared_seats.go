package service

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Use the writer's wall clock across hosts. SQLite processes run on one host.
// Do not use PostgreSQL CURRENT_TIMESTAMP: it predates any lock wait.
func seatTime(db *gorm.DB) (time.Time, error) {
	var sql string
	switch db.Dialector.Name() {
	case "mysql":
		sql = "SELECT CAST(UNIX_TIMESTAMP(NOW(6)) * 1000000 AS SIGNED)"
	case "postgres":
		sql = "SELECT CAST(EXTRACT(EPOCH FROM clock_timestamp()) * 1000000 AS BIGINT)"
	default:
		return time.Now(), nil
	}
	var micros int64
	if err := db.Raw(sql).Scan(&micros).Error; err != nil {
		return time.Time{}, WrapInternal("read seat clock failed", err)
	}
	return time.UnixMicro(micros), nil
}

func (r *Runtime) commitSharedHeartbeat(db *gorm.DB, license *entity.License, binding *model.NodeLicenseBinding, token string, apply func(*gorm.DB) error) error {
	// The count must see the previous holder's commit even when we waited
	// for the license lock. A repeatable snapshot taken before that wait
	// could miss the lease on PostgreSQL.
	opts := &sql.TxOptions{}
	if db.Dialector.Name() != "sqlite" {
		opts.Isolation = sql.LevelReadCommitted
	}
	return db.Transaction(func(tx *gorm.DB) error {
		// Serialize all applicants for a license before taking any read snapshot.
		// SQLite ignores FOR UPDATE. Take its writer lock as the first statement.
		if tx.Dialector.Name() == "sqlite" {
			if err := tx.Exec("UPDATE license SET lifecycle_version = lifecycle_version WHERE id = ?", license.ID).Error; err != nil {
				return WrapInternal("lock seat admission failed", err)
			}
		}
		var row model.License
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND product_id = ?", license.ID, license.ProductID).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return accessDenied(ErrorKindConflict, "registration_changed", "license no longer available")
		}
		if err != nil {
			return WrapInternal("lock license failed", err)
		}

		var product model.Product
		err = tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("status").Take(&product, license.ProductID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return accessDenied(ErrorKindForbidden, "product_unavailable", "product unavailable")
		}
		if err != nil {
			return WrapInternal("lock product failed", err)
		}
		if err := requireEnabledProduct(entity.ProductStatus(product.Status)); err != nil {
			return err
		}

		now, err := seatTime(tx)
		if err != nil {
			return err
		}
		live := ToEntityLicense(&row)
		if err := r.requireHeartbeatLicense(live, now); err != nil {
			return err
		}
		if live.MaxConcurrent > 0 {
			var other int64
			err = tx.Model(&model.NodeLicenseBinding{}).
				Where("license_id = ? AND seat_until_ns > ? AND id <> ? AND status = ?",
					license.ID, now.UnixNano(), binding.ID, entity.BindingStatusBound).Count(&other).Error
			if err != nil {
				return WrapInternal("count shared seats failed", err)
			}
			if !live.ValidateConcurrentLimit(int(other)) {
				return accessDenied(ErrorKindConflict, "seat_limit_reached", "maximum concurrent exceeded")
			}
		}

		if err := writeSharedLease(tx, live, binding, token, now); err != nil {
			return err
		}
		// The response must describe the grant used under lock, including
		// a renewal or feature change committed during preflight.
		*license = *live
		return apply(tx)
	}, opts)
}

func writeSharedLease(tx *gorm.DB, license *entity.License, binding *model.NodeLicenseBinding, token string, now time.Time) error {
	// Fence unbind/rebind and suspend/restore races since preflight. Use the
	// locked row to rejoin at the back if the previous lease has expired.
	var stored model.NodeLicenseBinding
	enrollment := tx.Model(&stored).
		Where("id = ? AND node_id = ? AND product_id = ? AND license_id = ?", binding.ID, binding.NodeID, license.ProductID, license.ID).
		Where("status = ? AND seat_epoch = ?", entity.BindingStatusBound, binding.SeatEpoch).
		Session(&gorm.Session{})
	fields := map[string]any{
		"seat_started_ns": gorm.Expr("CASE WHEN seat_until_ns > ? THEN seat_started_ns ELSE ? END", now.UnixNano(), now.UnixNano()),
		"seat_until_ns":   now.Add(seatTimeout).UnixNano(),
	}
	combined := token != "" && tx.Dialector.Name() == "sqlite"
	var result *gorm.DB
	if combined {
		// A concurrent refresh can have advanced the deadline since preflight.
		// Return the exact persisted value without an extra query.
		query := enrollment.Clauses(clause.Returning{Columns: []clause.Column{{Name: "session_expires_ns"}}})
		result = updateLiveSession(query, fields, token, time.Now())
	} else {
		result = enrollment.UpdateColumns(fields)
	}
	if result.Error != nil {
		return WrapInternal("write shared seat failed", result.Error)
	}
	if result.RowsAffected != 1 {
		if combined {
			// Preserve the old distinction between a stale enrollment (409)
			// and an expired or rotated bearer on the same enrollment (403).
			var same int64
			if err := enrollment.Count(&same).Error; err != nil {
				return WrapInternal("verify shared seat failed", err)
			}
			if same == 1 {
				return invalidAccessSession()
			}
		}
		return accessDenied(ErrorKindConflict, "registration_changed", "binding changed, retry heartbeat")
	}
	if combined {
		binding.SessionExpiresNS = stored.SessionExpiresNS
	} else if token != "" {
		return refreshAccessSession(tx, binding, token, time.Now())
	}
	return nil
}

// The license UPDATE already holds the admission write lock. Rows upgraded
// with a live lease and no start time (zero) precede new arrivals, tied by ID.
func enforceSharedSeatLimit(tx *gorm.DB, licenseID uint, limit int) error {
	now, err := seatTime(tx)
	if err != nil {
		return err
	}
	var excess []uint
	err = tx.Model(&model.NodeLicenseBinding{}).
		Where("license_id = ? AND status = ? AND seat_until_ns > ?", licenseID, entity.BindingStatusBound, now.UnixNano()).
		Order("seat_started_ns, node_id").Offset(limit).Pluck("id", &excess).Error
	if err != nil {
		return WrapInternal("get excess seats failed", err)
	}
	for ids := range slices.Chunk(excess, 400) {
		// Fence in-flight refreshes but leave the bindings and credentials
		// usable for a fresh heartbeat once there is room.
		err := tx.Model(&model.NodeLicenseBinding{}).Where("id IN ?", ids).
			UpdateColumns(map[string]any{"seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch + 1")}).Error
		if err != nil {
			return WrapInternal("release excess seats failed", err)
		}
	}
	return nil
}

// Build all counters from one joined snapshot. An expired lease never needs a
// cleaner: the index excludes it and its binding row is reused on the next beat.
func (s *MonitorService) databaseOnlineNodes(ctx context.Context) ([]OnlineNodeData, error) {
	db := s.rt.db().WithContext(ctx)
	now, err := seatTime(db)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		OnlineNodeData `gorm:"embedded"`
		ExpiredAt      *time.Time
	}
	err = db.Table("node_license_binding AS b").
		Select("b.product_id, b.license_id, b.node_id, n.device_code, l.expired_at").
		Joins("JOIN node n ON n.id = b.node_id AND n.deleted_at IS NULL AND n.status = ?", entity.NodeStatusNormal).
		Joins("JOIN product p ON p.id = b.product_id AND p.deleted_at IS NULL AND p.status = ?", entity.ProductStatusEnabled).
		Joins("JOIN license l ON l.id = b.license_id AND l.product_id = b.product_id AND l.deleted_at IS NULL AND l.status IN (?, ?)", entity.StatusActive, entity.StatusExpired).
		Where("b.deleted_at IS NULL AND b.status = ? AND b.seat_until_ns > ?", entity.BindingStatusBound, now.UnixNano()).
		Order("b.license_id, b.node_id").Find(&rows).Error
	if err != nil {
		return nil, WrapInternal("get shared seats failed", err)
	}
	nodes := make([]OnlineNodeData, 0, len(rows))
	for _, row := range rows {
		// SQLite timestamps may use different UTC offsets.
		if row.ExpiredAt == nil || !now.After(*row.ExpiredAt) {
			nodes = append(nodes, row.OnlineNodeData)
		}
	}
	return nodes, nil
}
