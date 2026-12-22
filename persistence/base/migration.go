package base

import (
	"errors"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// AutoMigrate preserves the original panic-on-failure contract.
// New startup code should call Migrate and release its pools on failure.
func AutoMigrate(db *gorm.DB) {
	if err := Migrate(db); err != nil {
		panic(err)
	}
}

// Migrate applies schema updates and repairs legacy state before serving requests.
func Migrate(db *gorm.DB) error {
	if db == nil {
		return errors.New("cannot migrate a nil database")
	}
	// 自动迁移模型，确保表存在
	if err := db.AutoMigrate(
		&model.License{},
		&model.LicenseRenewal{},
		&model.LicenseCleanupPreview{},
		&model.LicenseProductScope{},
		&model.LicenseServiceScope{},
		&model.Product{},
		&model.ProductVersion{},
		&model.Node{},
		&model.NodeLicenseBinding{},
		&model.AccessApplication{},
		&model.AccessNonce{},
		&model.AdminOTP{},
		&model.CommonFeature{},
		&model.ControlService{},
		&model.NodeServiceCapability{},
		&model.ControlCommand{},
		&model.ControlCommandLog{},
		&model.AuditLog{},
	); err != nil {
		return &databaseError{"failed to automigrate database", err}
	}

	// Older force-offline/restore writes changed status without removing
	// banned_at. Explicit unban cleared it. Repair only those two live states.
	if err := db.Model(&model.Node{}).
		Where("banned_at IS NOT NULL AND status IN ?", []int{entity.NodeStatusNormal, entity.NodeStatusForcedOffline}).
		Updates(map[string]interface{}{"status": entity.NodeStatusBanned, "forced_offline_at": nil, "forced_offline_reason": nil}).Error; err != nil {
		return &databaseError{"failed to restore node bans", err}
	}
	// A downgrade committed by an older server can leave too many active
	// leases. Repair them atomically before serving any shared heartbeats.
	if global.DatabaseSeatsEnabled() && db.Dialector.Name() == "sqlite" {
		err := db.Exec(`
			WITH ranked AS (
				SELECT b.id, l.max_concurrent,
					ROW_NUMBER() OVER (PARTITION BY b.license_id ORDER BY b.seat_started_ns, b.node_id) AS position
				FROM node_license_binding b JOIN license l ON l.id = b.license_id
				WHERE b.deleted_at IS NULL AND l.deleted_at IS NULL AND l.max_concurrent > 0
					AND b.status = ? AND b.seat_until_ns > ?
			)
			UPDATE node_license_binding SET seat_until_ns = 0, seat_epoch = seat_epoch + 1
			WHERE id IN (SELECT id FROM ranked WHERE position > max_concurrent)`,
			entity.BindingStatusBound, time.Now().UnixNano()).Error
		if err != nil {
			return &databaseError{"failed to reconcile SQLite seats", err}
		}
	}
	return nil
}
