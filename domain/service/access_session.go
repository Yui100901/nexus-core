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
	"nexus-core/global"
	"nexus-core/monitor"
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

// A shared license plus a device code must not be able to displace a live
// session. Require its bearer to rotate, or wait for expiry / admin revocation.
func issueAccessSession(tx *gorm.DB, result *RegisterResult, previous string) error {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return WrapInternal("generate access session failed", err)
	}
	token := SessionTokenPrefix + base64.RawURLEncoding.EncodeToString(buf[:])
	now := time.Now().UTC()
	expires := now.Add(sessionIdleTimeout)
	res := tx.Model(&model.NodeLicenseBinding{}).
		Where("node_id = ? AND license_id = ? AND product_id = ? AND status = ?", result.NodeID, result.LicenseID, result.ProductID, entity.BindingStatusBound).
		Where("session_expires_ns <= ? OR session_token_hash = ?", now.UnixNano(), sessionDigest(previous)).
		UpdateColumns(map[string]any{"session_token_hash": sessionDigest(token), "session_expires_ns": expires.UnixNano()})
	if res.Error != nil {
		return WrapInternal("store access session failed", res.Error)
	}
	if res.RowsAffected != 1 {
		return accessDenied(ErrorKindConflict, "session_active", "access session already active")
	}
	result.SessionToken, result.SessionExpiresAt = token, &expires
	return nil
}

// Resolve the license from the session's exact binding, never from the
// caller's device code alone. The paired node is checked again on admission.
func heartbeatLicense(ctx context.Context, db *gorm.DB, productID uint, licenseKey, token string) (*entity.License, error) {
	if token == "" {
		if licenseKey == "" {
			return nil, ErrBadRequest("license_key or access session required")
		}
		license, err := GetLicenseEntityByKey(ctx, db, licenseKey)
		if err != nil {
			return nil, WrapInternal("get license failed", err)
		}
		if license == nil {
			return nil, accessDenied(ErrorKindBadRequest, "license_invalid", "invalid license")
		}
		return license, nil
	}
	if licenseKey != "" || !strings.HasPrefix(token, SessionTokenPrefix) {
		return nil, invalidAccessSession()
	}
	var binding model.NodeLicenseBinding
	err := db.Select("license_id").Where("session_token_hash = ? AND session_expires_ns > ? AND product_id = ? AND status = ?",
		sessionDigest(token), time.Now().UnixNano(), productID, entity.BindingStatusBound).Take(&binding).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, invalidAccessSession()
	}
	if err != nil {
		return nil, WrapInternal("get access session failed", err)
	}
	license, err := GetLicenseEntityByID(ctx, db, binding.LicenseID)
	if err != nil {
		return nil, WrapInternal("get license failed", err)
	}
	if license == nil {
		return nil, invalidAccessSession()
	}
	return license, nil
}

// Sliding idle timeout. Retry with the same bearer if a response is lost.
// The digest and deadline are tested in the UPDATE itself so stale requests
// cannot revive expired, revoked or replaced sessions.
func refreshAccessSession(tx *gorm.DB, binding *model.NodeLicenseBinding, token string, now time.Time) error {
	next := now.Add(sessionIdleTimeout).UnixNano()
	res := tx.Model(&model.NodeLicenseBinding{}).
		Where("id = ? AND status = ? AND session_token_hash = ? AND session_expires_ns > ?",
			binding.ID, entity.BindingStatusBound, sessionDigest(token), now.UnixNano()).
		UpdateColumn("session_expires_ns", gorm.Expr("CASE WHEN session_expires_ns < ? THEN ? ELSE session_expires_ns END", next, next))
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
func invalidateBindingAccess(query *gorm.DB) error {
	fields := map[string]any{"session_token_hash": "", "session_expires_ns": 0}
	if global.DatabaseSeatsEnabled() {
		query = query.Where("status = ? OR session_expires_ns > 0", entity.BindingStatusBound)
		fields["seat_until_ns"] = 0
		fields["seat_epoch"] = gorm.Expr("seat_epoch + 1")
	} else {
		query = query.Where("session_expires_ns > 0")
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
	return releaseAfterCommit(ctx, match, func(tx *gorm.DB) error {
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
		if err := invalidateBindingAccess(tx.Where("id = ?", binding.ID)); err != nil {
			return err
		}
		revoked = true
		return recordAuditLog(ctx, tx, "node", nodeID, "revoke_access_session", map[string]any{"license_id": licenseID, "binding_id": binding.ID})
	})
}
