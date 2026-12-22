package service

import (
	"context"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
)

func seatTime(store repository.Store) (time.Time, error) {
	now, err := store.SeatTime()
	if err != nil {
		return time.Time{}, WrapInternal("read seat clock failed", err)
	}
	return now, nil
}

func (r *Runtime) commitSharedHeartbeat(db *gorm.DB, license *entity.License, binding *model.NodeLicenseBinding, token string, apply func(*gorm.DB) error) error {
	opts := repository.Use(db).SeatTxOptions()
	return db.Transaction(func(tx *gorm.DB) error {
		store := repository.Use(tx)
		if err := store.AcquireSeatWriter(license.ID); err != nil {
			return WrapInternal("lock seat admission failed", err)
		}
		row, err := store.LockSeatLicense(license.ID, license.ProductID)
		if repository.IsNotFound(err) {
			return accessDenied(ErrorKindConflict, "registration_changed", "license no longer available")
		}
		if err != nil {
			return WrapInternal("lock license failed", err)
		}

		status, err := store.LockSeatProduct(license.ProductID)
		if repository.IsNotFound(err) {
			return accessDenied(ErrorKindForbidden, "product_unavailable", "product unavailable")
		}
		if err != nil {
			return WrapInternal("lock product failed", err)
		}
		if err := requireEnabledProduct(status); err != nil {
			return err
		}

		now, err := seatTime(store)
		if err != nil {
			return err
		}
		live := ToEntityLicense(row)
		if err := r.requireHeartbeatLicense(live, now); err != nil {
			return err
		}
		if live.MaxConcurrent > 0 {
			other, err := store.CountOtherSeats(license.ID, binding.ID, now)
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
	store := repository.Use(tx)
	claim := repository.SeatClaim{
		BindingID: binding.ID, NodeID: binding.NodeID, Epoch: binding.SeatEpoch,
		ProductID: license.ProductID, LicenseID: license.ID,
	}
	combined := token != "" && store.IsSQLite()
	var digest string
	if combined {
		digest = sessionDigest(token)
	}
	result, err := store.WriteSeatLease(claim, now, now.Add(seatTimeout), digest, sessionIdleTimeout)
	if err != nil {
		return WrapInternal("write shared seat failed", err)
	}
	if !result.Written {
		if combined {
			// Preserve the old distinction between a stale enrollment (409)
			// and an expired or rotated bearer on the same enrollment (403).
			same, err := store.HasSeatEnrollment(claim)
			if err != nil {
				return WrapInternal("verify shared seat failed", err)
			}
			if same {
				return invalidAccessSession()
			}
		}
		return accessDenied(ErrorKindConflict, "registration_changed", "binding changed, retry heartbeat")
	}
	if combined {
		binding.SessionExpiresNS = result.SessionExpiresNS
	} else if token != "" {
		return refreshAccessSession(tx, binding, token, time.Now())
	}
	return nil
}

// The license UPDATE already holds the admission write lock. Rows upgraded
// with a live lease and no start time (zero) precede new arrivals, tied by ID.
func enforceSharedSeatLimit(tx *gorm.DB, licenseID uint, limit int) error {
	store := repository.Use(tx)
	now, err := seatTime(store)
	if err != nil {
		return err
	}
	excess, err := store.ExcessSeatIDs(licenseID, limit, now)
	if err != nil {
		return WrapInternal("get excess seats failed", err)
	}
	if err := store.ReleaseExcessSeats(excess); err != nil {
		return WrapInternal("release excess seats failed", err)
	}
	return nil
}

func (s *MonitorService) databaseOnlineNodes(ctx context.Context) ([]OnlineNodeData, error) {
	store := repository.Use(s.rt.db().WithContext(ctx))
	now, err := seatTime(store)
	if err != nil {
		return nil, err
	}
	rows, err := store.OnlineSeats(now)
	if err != nil {
		return nil, WrapInternal("get shared seats failed", err)
	}
	nodes := make([]OnlineNodeData, 0, len(rows))
	for _, row := range rows {
		// SQLite timestamps may use different UTC offsets.
		if row.ExpiredAt == nil || !now.After(*row.ExpiredAt) {
			nodes = append(nodes, OnlineNodeData{
				ProductID: row.ProductID, DeviceCode: row.DeviceCode,
				NodeID: row.NodeID, LicenseID: row.LicenseID,
			})
		}
	}
	return nodes, nil
}
