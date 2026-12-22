package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

const (
	SessionTokenPrefix = "session_"
	sessionIdleTimeout = 15 * time.Minute
)

func sessionDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func invalidAccessSession() error {
	return accessDenied(ErrorKindForbidden, "session_invalid", "access session invalid or expired")
}

func prepareAccessSession(result *RegisterResult) (time.Time, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return time.Time{}, WrapInternal("generate access session failed", err)
	}
	now := time.Now().UTC()
	expires := now.Add(sessionIdleTimeout)
	result.SessionToken = SessionTokenPrefix + base64.RawURLEncoding.EncodeToString(buf[:])
	result.SessionExpiresAt = &expires
	return now, nil
}

// A shared license plus a device code must not be able to displace a live
// session. Require its bearer to rotate, or wait for expiry / admin revocation.
func issueAccessSession(tx *gorm.DB, result *RegisterResult, previous string) error {
	now, err := prepareAccessSession(result)
	if err != nil {
		return err
	}
	res := tx.Model(&model.NodeLicenseBinding{}).
		Where("node_id = ? AND license_id = ? AND product_id = ? AND status = ?", result.NodeID, result.LicenseID, result.ProductID, entity.BindingStatusBound).
		Where("session_expires_ns <= ? OR session_token_hash = ?", now.UnixNano(), sessionDigest(previous)).
		UpdateColumns(map[string]any{"session_token_hash": sessionDigest(result.SessionToken), "session_expires_ns": result.SessionExpiresAt.UnixNano()})
	if res.Error != nil {
		return WrapInternal("store access session failed", res.Error)
	}
	if res.RowsAffected != 1 {
		return accessDenied(ErrorKindConflict, "session_active", "access session already active")
	}
	return nil
}

// Resolve only the lock identity. Read the actual grant under its slot, since
// renewal, registration or a downgrade may commit while admission is waiting.
func licenseIDForKey(db *gorm.DB, key string) (uint, error) {
	var license model.License
	err := db.Select("id").Where("license_key = ?", licensekey.Storage(db, key)).Take(&license).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, accessDenied(ErrorKindBadRequest, "license_invalid", "invalid license")
	}
	if err != nil {
		return 0, WrapInternal("get license failed", err)
	}
	return license.ID, nil
}

func heartbeatLicenseID(db *gorm.DB, sessionLicenseID uint, licenseKey, token string) (uint, error) {
	if token == "" {
		if licenseKey == "" {
			return 0, ErrBadRequest("license_key or access session required")
		}
		return licenseIDForKey(db, licenseKey)
	}
	if licenseKey != "" || !strings.HasPrefix(token, SessionTokenPrefix) || sessionLicenseID == 0 {
		return 0, invalidAccessSession()
	}
	return sessionLicenseID, nil
}

// Include the digest and deadline in the UPDATE, even when extending the
// session alongside a seat lease. A stale request cannot revive a session.
func updateLiveSession(query *gorm.DB, fields map[string]any, token string, now time.Time) *gorm.DB {
	next := now.Add(sessionIdleTimeout).UnixNano()
	fields["session_expires_ns"] = gorm.Expr("CASE WHEN session_expires_ns < ? THEN ? ELSE session_expires_ns END", next, next)
	return query.Where("session_token_hash = ? AND session_expires_ns > ?", sessionDigest(token), now.UnixNano()).
		UpdateColumns(fields)
}

// Sliding idle timeout. Retry with the same bearer if a response is lost.
func refreshAccessSession(tx *gorm.DB, binding *model.NodeLicenseBinding, token string, now time.Time) error {
	next := now.Add(sessionIdleTimeout).UnixNano()
	var res *gorm.DB
	if tx.Dialector.Name() == "sqlite" {
		// Fixed SQL on the serialized path. Keep the live bearer, deadline
		// and soft-delete guards of updateLiveSession in the write itself.
		res = tx.Exec(`UPDATE node_license_binding SET session_expires_ns = MAX(session_expires_ns, ?)
			WHERE id = ? AND status = ? AND session_token_hash = ?
			AND session_expires_ns > ? AND deleted_at IS NULL`,
			next, binding.ID, entity.BindingStatusBound, sessionDigest(token), now.UnixNano())
	} else {
		query := tx.Model(&model.NodeLicenseBinding{}).Where("id = ? AND status = ?", binding.ID, entity.BindingStatusBound)
		res = updateLiveSession(query, map[string]any{}, token, now)
	}
	if res.Error != nil {
		return WrapInternal("refresh access session failed", res.Error)
	}
	if res.RowsAffected == 0 {
		// MySQL can report no change when another heartbeat has already
		// extended this same bearer further. Recheck its live identity.
		var stored model.NodeLicenseBinding
		err := tx.Select("session_expires_ns").Where("id = ? AND status = ? AND session_token_hash = ? AND session_expires_ns >= ?", binding.ID, entity.BindingStatusBound, sessionDigest(token), next).Take(&stored).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return invalidAccessSession()
		}
		if err != nil {
			return WrapInternal("verify access session failed", err)
		}
		next = stored.SessionExpiresNS
	}
	binding.SessionExpiresNS = max(binding.SessionExpiresNS, next)
	return nil
}

// Invalidate in the management transaction. In shared mode even a legacy
// key-only binding with no session or previous beat may have a pending write.
func (r *Runtime) invalidateBindingAccess(query *gorm.DB) error {
	return r.clearBindingSession(query, true)
}

// Expiry ends a session and its seat. Unlike an explicit revocation, it does
// not invalidate the device identity or require a new administrator grant.
func (r *Runtime) clearBindingSession(query *gorm.DB, revokeDevice bool) error {
	fields := map[string]any{"session_token_hash": "", "session_expires_ns": 0, "recovery_hash": "", "recovery_until": 0}
	if revokeDevice {
		fields["device_serial"] = ""
	}
	if r.databaseSeatsEnabled() {
		query = query.Where("status = ? OR session_expires_ns > 0", entity.BindingStatusBound)
		fields["seat_until_ns"] = 0
		fields["seat_epoch"] = gorm.Expr("seat_epoch + 1")
	} else {
		query = query.Where("session_expires_ns > 0 OR recovery_until > 0 OR device_serial <> ''")
	}
	if err := query.Model(&model.NodeLicenseBinding{}).UpdateColumns(fields).Error; err != nil {
		return WrapInternal("invalidate binding access failed", err)
	}
	return nil
}

func (s *AccessService) RevokeSession(ctx context.Context, nodeID, licenseID uint) error {
	if nodeID == 0 || licenseID == 0 {
		return ErrBadRequest("node_id and license_id required")
	}
	revoked := false
	match := func(k *monitor.OnlineNodeKey) bool { return revoked && k.NodeID == nodeID && k.LicenseID == licenseID }
	return s.rt.changeLicenseSeats(ctx, licenseID, match, func(tx *gorm.DB) error {
		var binding model.NodeLicenseBinding
		err := tx.Where("node_id = ? AND license_id = ? AND status = ?", nodeID, licenseID, entity.BindingStatusBound).Take(&binding).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("binding not found")
		}
		if err != nil {
			return WrapInternal("get binding failed", err)
		}
		if binding.SessionExpiresNS == 0 {
			return nil
		}
		if err := s.rt.invalidateBindingAccess(tx.Where("id = ?", binding.ID)); err != nil {
			return err
		}
		revoked = true
		return recordAuditLog(ctx, tx, "node", nodeID, "revoke_access_session", map[string]any{"license_id": licenseID, "binding_id": binding.ID})
	})
}
