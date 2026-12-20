package service

import (
	"context"
	"hash/maphash"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	deviceEnrollments = newLifecycleSlots()
	deviceSeed        = maphash.MakeSeed()
)

// A device can first register for two licenses at once. Hold the device slot
// across lookup, creation/restoration and commit to give both the same node ID.
func enrollmentTransaction(ctx context.Context, id uint, deviceCode string, change func(*gorm.DB) error) error {
	unlock, err := lockLicense(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	release, err := deviceEnrollments.acquire(ctx, uint(maphash.String(deviceSeed, deviceCode)))
	if err != nil {
		return err
	}
	defer release()
	return commitSeatChange(ctx, nil, change)
}

// The device code stays unique after a soft delete. Only inspect the fields
// needed for admission and archiving, including when a prior node is hidden.
func enrollmentNode(tx *gorm.DB, code string) (model.Node, error) {
	var prior model.Node
	err := tx.Unscoped().Select("id", "device_code", "status", "deleted_at").
		Where("device_code = ?", code).Limit(1).Find(&prior).Error
	if err != nil {
		return prior, WrapInternal("check prior node failed", err)
	}
	return prior, nil
}

func createFreshNode(ctx context.Context, tx *gorm.DB, node *model.Node) error {
	prior, err := enrollmentNode(tx, node.DeviceCode)
	if err != nil {
		return err
	}
	return insertFreshNode(ctx, tx, node, prior)
}

// Only a soft-deleted row may give up its unique code. The replacement is a
// new node, so no old bindings, metadata or control commands follow the code.
func insertFreshNode(ctx context.Context, tx *gorm.DB, node *model.Node, prior model.Node) error {
	if prior.ID != 0 {
		if !prior.DeletedAt.Valid {
			return ErrConflict("device code is already registered")
		}
		result := tx.Unscoped().Model(&model.Node{}).
			Where("id = ? AND deleted_at IS NOT NULL AND device_code = ?", prior.ID, prior.DeviceCode).
			UpdateColumn("device_code", "deleted-"+uuid.NewString())
		if result.Error != nil {
			return WrapInternal("archive prior device code failed", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrConflict("device code changed, retry registration")
		}
	}
	if err := nodeRepo.Create(ctx, tx, node); err != nil {
		return WrapInternal("create node failed", err)
	}
	if prior.ID != 0 {
		return recordAuditLog(ctx, tx, "node", prior.ID, "device_code_reused", map[string]interface{}{
			"device_code": prior.DeviceCode, "new_node_id": node.ID,
		})
	}
	return nil
}

// Only for a newly inserted node. There is no prior binding to rotate
// or recover. The unique (node, license) constraint must reject a collision,
// never upsert over a live session or a tombstone.
func bindNewRegistration(ctx context.Context, tx *gorm.DB, license *entity.License, r *RegisterResult, requestSession bool) error {
	if err := incrementLicenseNodeCount(ctx, tx, r.LicenseID); err != nil {
		return err
	}
	b := newBinding(r.NodeID, r.LicenseID, r.ProductID, time.Now())
	if p := proofOf(ctx); p != nil {
		if err := p.prepareDevice(r, &b, false); err != nil {
			return err
		}
	}
	if requestSession {
		if _, err := prepareAccessSession(r); err != nil {
			return err
		}
		b.SessionTokenHash = sessionDigest(r.SessionToken)
		b.SessionExpiresNS = r.SessionExpiresAt.UnixNano()
	}
	if err := tx.Create(&b).Error; err != nil {
		return WrapInternal("create binding failed", err)
	}
	license.CurrentNodeCount++
	r.BindingEstablished = true
	return nil
}

func unbindFields() map[string]interface{} {
	return map[string]interface{}{
		"status": entity.BindingStatusUnbound, "is_bound": false,
		"unbound_at": time.Now(), "control_token_hash": "",
		"device_public": "", "device_serial": "", "recovery_hash": "", "recovery_until": 0,
		"session_token_hash": "", "session_expires_ns": 0,
		"seat_until_ns": 0,
	}
}

func (s *NodeService) CleanUnboundNode(ctx context.Context) error {
	_, err := s.CleanUnboundNodeCount(ctx)
	return err
}

func (s *NodeService) CleanUnboundNodeCount(ctx context.Context) (int64, error) {
	removed := make(map[uint]bool)
	match := func(key *monitor.OnlineNodeKey) bool { return removed[key.NodeID] }
	var deleted int64
	err := releaseAfterCommit(ctx, match, func(tx *gorm.DB) error {
		// GORM filters deleted bindings in the subquery. Repeat the condition
		// on the write, so a stale candidate cannot delete a newly bound node.
		bound := tx.Model(&model.NodeLicenseBinding{}).Select("1").
			Where("node_id = node.id AND status = ?", entity.BindingStatusBound)
		for {
			var ids []uint
			if err := tx.Model(&model.Node{}).Where("NOT EXISTS (?)", bound).
				Order("id").Limit(400).Pluck("id", &ids).Error; err != nil {
				return WrapInternal("find unbound nodes failed", err)
			}
			if len(ids) == 0 {
				break
			}
			result := tx.Where("id IN ? AND NOT EXISTS (?)", ids, bound).Delete(&model.Node{})
			if result.Error != nil {
				return WrapInternal("clean unbound nodes failed", result.Error)
			}
			if result.RowsAffected != int64(len(ids)) {
				return ErrConflict("node bindings changed, retry cleanup")
			}
			if err := invalidateControlCommands(tx, "node_id IN ?", ids); err != nil {
				return err
			}
			if err := tx.Where("node_id IN ? AND status = ?", ids, entity.BindingStatusUnbound).
				Delete(&model.NodeLicenseBinding{}).Error; err != nil {
				return WrapInternal("clean inactive bindings failed", err)
			}
			for _, id := range ids {
				removed[id] = true
			}
			deleted += result.RowsAffected
		}
		return recordAuditLog(ctx, tx, "node", 0, "clean_unbound", map[string]interface{}{"deleted": deleted})
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
