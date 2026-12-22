package service

import (
	"context"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

type heartbeatLookup struct {
	product          *entity.Product
	app              model.AccessApplication
	sessionLicenseID uint
}

func heartbeatProduct(ctx context.Context, db *gorm.DB, productID uint, code string) (*entity.Product, error) {
	lookup, err := lookupHeartbeat(ctx, db, productID, code, "")
	return lookup.product, err
}

type heartbeatPolicyRow struct {
	ID               uint
	Status           entity.ProductStatus
	TargetID         *uint
	TargetCode       string
	TargetStatus     int
	TargetRelease    *time.Time
	MinID            *uint
	MinCode          string
	MinStatus        int
	MinRelease       *time.Time
	App              model.AccessApplication `gorm:"embedded"`
	SessionLicenseID uint
}

const heartbeatPolicyColumns = `product.id, product.status,
			target.id AS target_id, target.version_code AS target_code,
			target.status AS target_status, target.release_date AS target_release,
			minimum.id AS min_id, minimum.version_code AS min_code,
			minimum.status AS min_status, minimum.release_date AS min_release,
			app.product_id, app.app_key, app.signing_key, app.encryption_key`

func heartbeatPolicyQuery(ctx context.Context, db *gorm.DB, productID uint, code string) *gorm.DB {
	return db.WithContext(ctx).Model(&model.Product{}).
		Joins(`LEFT JOIN product_version AS target ON target.product_id = product.id
			AND target.version_code = ? AND target.deleted_at IS NULL`, code).
		Joins(`LEFT JOIN product_version AS minimum ON minimum.id = product.min_supported_version_id
			AND minimum.product_id = product.id AND minimum.deleted_at IS NULL`).
		Joins("LEFT JOIN access_application AS app ON app.product_id = product.id").
		Where("product.id = ?", productID)
}

func (row *heartbeatPolicyRow) lookup() heartbeatLookup {
	// Compare instants in Go, as release dates may have distinct UTC offsets.
	p := &entity.Product{ID: row.ID, Status: row.Status, MinSupportedVersionID: row.MinID}
	if row.TargetID != nil {
		p.VersionList = append(p.VersionList, entity.Version{
			ID: *row.TargetID, VersionCode: row.TargetCode,
			Status: row.TargetStatus, ReleaseDate: row.TargetRelease,
		})
	}
	if row.MinID != nil && (row.TargetID == nil || *row.MinID != *row.TargetID) {
		p.VersionList = append(p.VersionList, entity.Version{
			ID: *row.MinID, VersionCode: row.MinCode,
			Status: row.MinStatus, ReleaseDate: row.MinRelease,
		})
	}
	return heartbeatLookup{p, row.App, row.SessionLicenseID}
}

// Resolve only the lock identity from a bearer. Finish this read and release
// the connection before waiting for the license slot. Missing versions,
// application or bearer must not hide product errors or enable legacy access.
func lookupHeartbeat(ctx context.Context, db *gorm.DB, productID uint, code, token string) (heartbeatLookup, error) {
	var row heartbeatPolicyRow
	query := heartbeatPolicyQuery(ctx, db, productID, code)
	if token != "" {
		source := "node_license_binding AS s"
		if db.Dialector.Name() == "sqlite" {
			// Without statistics SQLite can choose the low-selectivity product
			// index and walk every binding issued for the same application.
			source += " INDEXED BY idx_node_license_binding_session_token_hash"
		}
		query = query.Select(heartbeatPolicyColumns+`, (SELECT s.license_id FROM `+source+`
			WHERE s.session_token_hash = ? AND s.session_expires_ns > ? AND s.product_id = product.id
			AND s.status = ? AND s.deleted_at IS NULL LIMIT 1) AS session_license_id`,
			sessionDigest(token), time.Now().UnixNano(), entity.BindingStatusBound)
	} else {
		query = query.Select(heartbeatPolicyColumns)
	}
	result := query.Find(&row)
	if result.Error != nil || result.RowsAffected == 0 {
		return heartbeatLookup{}, result.Error
	}
	return row.lookup(), nil
}

type heartbeatGrant struct {
	License model.License            `gorm:"embedded"`
	Node    model.Node               `gorm:"embedded;embeddedPrefix:n_"`
	Binding model.NodeLicenseBinding `gorm:"embedded;embeddedPrefix:b_"`
}

// Only call with the admission slot held. The device code and (node, license)
// pair are unique. Keep the joins optional to distinguish a missing node from
// an unbound device or a missing license. Shared admission still revalidates
// the live grant and session under the database writer lock.
func readHeartbeatGrant(db *gorm.DB, licenseID uint, device string) (*heartbeatGrant, error) {
	var row heartbeatGrant
	err := db.Model(&model.License{}).
		Select(`license.id, license.lifecycle_version, license.product_id, license.license_key,
			license.expired_at, license.status, license.max_concurrent, license.feature_mask,
			`+heartbeatDeviceColumns).
		Joins("LEFT JOIN node AS n ON n.device_code = ? AND n.deleted_at IS NULL", device).
		Joins("LEFT JOIN node_license_binding AS b ON b.node_id = n.id AND b.license_id = license.id AND b.deleted_at IS NULL").
		Where("license.id = ?", licenseID).Find(&row).Error
	return &row, err
}

const heartbeatDeviceColumns = `n.id AS n_id, n.status AS n_status, n.online_at AS n_online_at, n.last_seen_at AS n_last_seen_at,
			b.id AS b_id, b.node_id AS b_node_id, b.license_id AS b_license_id, b.product_id AS b_product_id,
			b.status AS b_status, b.license_forced_offline AS b_license_forced_offline, b.seat_epoch AS b_seat_epoch,
			b.device_public AS b_device_public, b.device_serial AS b_device_serial,
			b.session_token_hash AS b_session_token_hash, b.session_expires_ns AS b_session_expires_ns`

// Signed, local SQLite heartbeats already hold the license slot from the
// certificate and a write transaction from the nonce claim. Follow the live
// session to the device and license once, retaining missing-policy errors.
// The caller must still compare the resolved license with the slot it owns.
func readSignedHeartbeat(ctx context.Context, tx *gorm.DB, productID uint, code, device, token string) (heartbeatLookup, *heartbeatGrant, error) {
	var row struct {
		Policy  heartbeatPolicyRow       `gorm:"embedded"`
		License model.License            `gorm:"embedded;embeddedPrefix:l_"`
		Node    model.Node               `gorm:"embedded;embeddedPrefix:n_"`
		Binding model.NodeLicenseBinding `gorm:"embedded;embeddedPrefix:b_"`
	}
	res := heartbeatPolicyQuery(ctx, tx, productID, code).
		Select(heartbeatPolicyColumns+`,
			l.id AS l_id, l.lifecycle_version AS l_lifecycle_version, l.product_id AS l_product_id,
			l.expired_at AS l_expired_at, l.status AS l_status, l.max_concurrent AS l_max_concurrent,
			l.feature_mask AS l_feature_mask, `+heartbeatDeviceColumns).
		Joins(`LEFT JOIN node_license_binding AS b INDEXED BY idx_node_license_binding_session_token_hash
			ON b.session_token_hash=? AND b.session_expires_ns>? AND b.product_id=product.id
			AND b.status=? AND b.deleted_at IS NULL`, sessionDigest(token), time.Now().UnixNano(), entity.BindingStatusBound).
		Joins("LEFT JOIN license AS l ON l.id=b.license_id AND l.deleted_at IS NULL").
		Joins("LEFT JOIN node AS n ON n.id=b.node_id AND n.device_code=? AND n.deleted_at IS NULL", device).
		Limit(1).Find(&row)
	if res.Error != nil || res.RowsAffected == 0 {
		return heartbeatLookup{}, nil, res.Error
	}
	row.Policy.SessionLicenseID = row.Binding.LicenseID
	return row.Policy.lookup(), &heartbeatGrant{row.License, row.Node, row.Binding}, nil
}

// A heartbeat is telemetry, not a change to node management metadata.
// Leave the updated_at index and updated_by untouched.
func updateHeartbeatNode(tx *gorm.DB, nodeID uint, deviceCode string, now time.Time, claimedTx bool) error {
	var result *gorm.DB
	if claimedTx {
		result = tx.Exec(`UPDATE node SET last_seen_at = ?, online_at = COALESCE(online_at, ?)
        WHERE id = ? AND device_code = ? AND status = ? AND deleted_at IS NULL`, now, now, nodeID, deviceCode, entity.NodeStatusNormal)
	} else {
		result = tx.Model(&model.Node{}).
			Where("id = ? AND device_code = ? AND status = ?", nodeID, deviceCode, entity.NodeStatusNormal).
			UpdateColumns(map[string]any{
				"last_seen_at": now,
				"online_at":    gorm.Expr("COALESCE(online_at, ?)", now),
			})
	}
	if result.Error != nil {
		return WrapInternal("update node heartbeat failed", result.Error)
	}
	if result.RowsAffected == 0 {
		// MySQL may report zero changes for two writes in one timestamp tick.
		var matched int64
		if err := tx.Model(&model.Node{}).
			Where("id = ? AND device_code = ? AND status = ? AND last_seen_at >= ?", nodeID, deviceCode, entity.NodeStatusNormal, now.Truncate(time.Second)).
			Count(&matched).Error; err != nil {
			return WrapInternal("verify node heartbeat failed", err)
		}
		if matched == 0 {
			return accessDenied(ErrorKindConflict, "node_inactive", "node is no longer active")
		}
	}
	return nil
}
