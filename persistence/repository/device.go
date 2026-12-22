package repository

import (
	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func (s Store) BoundDeviceBinding(nodeID, licenseID uint) (model.NodeLicenseBinding, error) {
	var binding model.NodeLicenseBinding
	err := s.db.Where("node_id = ? AND license_id = ? AND status = ?", nodeID, licenseID, entity.BindingStatusBound).Take(&binding).Error
	return binding, err
}

func (s Store) BoundDeviceBindingByCode(licenseID uint, deviceCode string) (model.NodeLicenseBinding, error) {
	var binding model.NodeLicenseBinding
	err := s.db.Joins("JOIN node n ON n.id=node_license_binding.node_id AND n.deleted_at IS NULL").
		Where("node_license_binding.license_id=? AND n.device_code=? AND node_license_binding.status=?", licenseID, deviceCode, entity.BindingStatusBound).Take(&binding).Error
	return binding, err
}

// BeginDeviceRecovery invalidates authorizations before issuing a one-use
// grant. Only the digest of the grant may be stored.
func (s Store) BeginDeviceRecovery(id uint, digest string, untilUnix int64) error {
	return s.db.Model(&model.NodeLicenseBinding{}).Where("id = ?", id).UpdateColumns(map[string]any{
		"recovery_hash": digest, "recovery_until": untilUnix,
		"device_serial": "", "license_forced_offline": true, "session_token_hash": "", "session_expires_ns": 0,
		"control_token_hash": "", "seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch+1"),
	}).Error
}

func (s Store) BindDeviceKey(id uint, public, serial string) error {
	return s.db.Model(&model.NodeLicenseBinding{}).Where("id = ?", id).UpdateColumns(map[string]any{
		"device_public": public, "device_serial": serial, "recovery_hash": "", "recovery_until": 0,
	}).Error
}

// ClaimAccessNonce uses a unique row, so a repeated ID cannot be accepted by
// a second process or through another protocol.
func (s Store) ClaimAccessNonce(id string, expiresUnix int64) (bool, error) {
	res := s.db.Exec("INSERT INTO access_nonce(id,expires) VALUES (?,?) ON CONFLICT(id) DO NOTHING", id, expiresUnix)
	return res.RowsAffected == 1, res.Error
}

// ExpireAccessNonces removes one bounded batch. A request is still valid for
// the full second equal to its expiry.
func (s Store) ExpireAccessNonces(nowUnix int64) error {
	return s.db.Exec("DELETE FROM access_nonce WHERE rowid IN (SELECT rowid FROM access_nonce WHERE expires < ? LIMIT 512)", nowUnix).Error
}
