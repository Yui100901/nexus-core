package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// ResumeLicenseBinding reopens just the binding whose registration succeeded.
func (s Store) ResumeLicenseBinding(nodeID, licenseID uint) error {
	return s.db.Model(&model.NodeLicenseBinding{}).
		Where("node_id = ? AND license_id = ? AND status = ? AND license_forced_offline = ?", nodeID, licenseID, entity.BindingStatusBound, true).
		UpdateColumn("license_forced_offline", false).Error
}

// The replay claim is written before this savepoint. Rolling back only
// telemetry and session changes lets the transaction still consume that ID.
func (s Store) MarkHeartbeatWrites() error {
	return s.db.Exec("SAVEPOINT heartbeat_write").Error
}

func (s Store) RollbackHeartbeatWrites() error {
	return s.db.Exec("ROLLBACK TO heartbeat_write").Error
}

// A heartbeat is telemetry, not a change to node management metadata.
// Leave the updated_at index and updated_by untouched.
func (s Store) RecordHeartbeat(nodeID uint, deviceCode string, now time.Time, claimedTx bool) (bool, error) {
	var result *gorm.DB
	if claimedTx {
		result = s.db.Exec(`UPDATE node SET last_seen_at = ?, online_at = COALESCE(online_at, ?)
        WHERE id = ? AND device_code = ? AND status = ? AND deleted_at IS NULL`, now, now, nodeID, deviceCode, entity.NodeStatusNormal)
	} else {
		result = s.db.Model(&model.Node{}).
			Where("id = ? AND device_code = ? AND status = ?", nodeID, deviceCode, entity.NodeStatusNormal).
			UpdateColumns(map[string]any{
				"last_seen_at": now,
				"online_at":    gorm.Expr("COALESCE(online_at, ?)", now),
			})
	}
	return result.RowsAffected != 0, result.Error
}

// A driver can report zero changes for two writes during one timestamp tick.
func (s Store) HeartbeatRecorded(nodeID uint, deviceCode string, now time.Time) (bool, error) {
	var matched int64
	err := s.db.Model(&model.Node{}).
		Where("id = ? AND device_code = ? AND status = ? AND last_seen_at >= ?", nodeID, deviceCode, entity.NodeStatusNormal, now.Truncate(time.Second)).
		Count(&matched).Error
	return matched > 0, err
}
