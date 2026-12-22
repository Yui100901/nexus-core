package repository

import (
	"errors"

	"nexus-core/domain/entity"
	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// LicenseIDForKey resolves only the lock identity. Admission must re-read the
// grant under that lock. Use the storage key even for this narrow projection.
func (s Store) LicenseIDForKey(key string) (uint, error) {
	var license model.License
	err := s.db.Select("id").Where("license_key = ?", licensekey.Storage(s.db, key)).Take(&license).Error
	return license.ID, err
}

// SessionRotation contains digests, never the original bearer values.
type SessionRotation struct {
	NodeID, LicenseID, ProductID uint
	PreviousDigest, Digest       string
	NowNS, ExpiresNS             int64
}

// RotateSession can replace an active bearer only if the caller proved
// possession of that same bearer. Re-evaluate the predicate at write time.
func (s Store) RotateSession(change SessionRotation) (bool, error) {
	res := s.db.Model(&model.NodeLicenseBinding{}).
		Where("node_id = ? AND license_id = ? AND product_id = ? AND status = ?", change.NodeID, change.LicenseID, change.ProductID, entity.BindingStatusBound).
		Where("session_expires_ns <= ? OR session_token_hash = ?", change.NowNS, change.PreviousDigest).
		UpdateColumns(map[string]any{"session_token_hash": change.Digest, "session_expires_ns": change.ExpiresNS})
	return res.RowsAffected == 1, res.Error
}

// Include both identity and liveness in the write, including when the session
// extension and a database seat are updated in the same statement.
func updateLiveSession(query *gorm.DB, fields map[string]any, digest string, nowNS, nextNS int64) *gorm.DB {
	fields["session_expires_ns"] = gorm.Expr("CASE WHEN session_expires_ns < ? THEN ? ELSE session_expires_ns END", nextNS, nextNS)
	return query.Where("session_token_hash = ? AND session_expires_ns > ?", digest, nowNS).UpdateColumns(fields)
}

func (s Store) RefreshSession(id uint, digest string, nowNS, nextNS int64) (bool, error) {
	var res *gorm.DB
	if s.db.Dialector.Name() == "sqlite" {
		// Keep the serialized SQLite path to one fixed statement.
		res = s.db.Exec(`UPDATE node_license_binding SET session_expires_ns = MAX(session_expires_ns, ?)
			WHERE id = ? AND status = ? AND session_token_hash = ?
			AND session_expires_ns > ? AND deleted_at IS NULL`,
			nextNS, id, entity.BindingStatusBound, digest, nowNS)
	} else {
		query := s.db.Model(&model.NodeLicenseBinding{}).Where("id = ? AND status = ?", id, entity.BindingStatusBound)
		res = updateLiveSession(query, map[string]any{}, digest, nowNS, nextNS)
	}
	return res.RowsAffected != 0, res.Error
}

// ExtendedSessionExpiry verifies the same live identity when a driver
// reports no change after a concurrent extension.
func (s Store) ExtendedSessionExpiry(id uint, digest string, minimumNS int64) (int64, error) {
	var stored model.NodeLicenseBinding
	err := s.db.Select("session_expires_ns").Where("id = ? AND status = ? AND session_token_hash = ? AND session_expires_ns >= ?", id, entity.BindingStatusBound, digest, minimumNS).Take(&stored).Error
	return stored.SessionExpiresNS, err
}

// BindingScope selects exactly one kind of binding owner. The zero value
// must never turn an invalidation request into an unfiltered update.
type BindingScope struct {
	column string
	id     uint
}

func OneBinding(id uint) BindingScope      { return BindingScope{"id", id} }
func NodeBindings(id uint) BindingScope    { return BindingScope{"node_id", id} }
func LicenseBindings(id uint) BindingScope { return BindingScope{"license_id", id} }
func ProductBindings(id uint) BindingScope { return BindingScope{"product_id", id} }

type SessionInvalidation struct {
	RevokeDevice  bool
	DatabaseSeats bool
}

func (s Store) InvalidateSessions(scope BindingScope, policy SessionInvalidation) error {
	if scope.column == "" || scope.id == 0 {
		return errors.New("binding invalidation requires a nonzero scope")
	}
	query := s.db.Model(&model.NodeLicenseBinding{}).Where(map[string]any{scope.column: scope.id})
	fields := map[string]any{"session_token_hash": "", "session_expires_ns": 0, "recovery_hash": "", "recovery_until": 0}
	if policy.RevokeDevice {
		fields["device_serial"] = ""
	}
	if policy.DatabaseSeats {
		query = query.Where("status = ? OR session_expires_ns > 0", entity.BindingStatusBound)
		fields["seat_until_ns"] = 0
		fields["seat_epoch"] = gorm.Expr("seat_epoch + 1")
	} else {
		query = query.Where("session_expires_ns > 0 OR recovery_until > 0 OR device_serial <> ''")
	}
	return query.UpdateColumns(fields).Error
}
