package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"time"

	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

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
	rotated, err := repository.Use(tx).RotateSession(repository.SessionRotation{
		NodeID: result.NodeID, LicenseID: result.LicenseID, ProductID: result.ProductID,
		NowNS: now.UnixNano(), ExpiresNS: result.SessionExpiresAt.UnixNano(),
		PreviousDigest: sessionDigest(previous), Digest: sessionDigest(result.SessionToken),
	})
	if err != nil {
		return WrapInternal("store access session failed", err)
	}
	if !rotated {
		return accessDenied(ErrorKindConflict, "session_active", "access session already active")
	}
	return nil
}

// Resolve only the lock identity. Read the actual grant under its slot, since
// renewal, registration or a downgrade may commit while admission is waiting.
func licenseIDForKey(db *gorm.DB, key string) (uint, error) {
	id, err := repository.Use(db).LicenseIDForKey(key)
	if repository.IsNotFound(err) {
		return 0, accessDenied(ErrorKindBadRequest, "license_invalid", "invalid license")
	}
	if err != nil {
		return 0, WrapInternal("get license failed", err)
	}
	return id, nil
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

// Sliding idle timeout. Retry with the same bearer if a response is lost.
func refreshAccessSession(tx *gorm.DB, binding *model.NodeLicenseBinding, token string, now time.Time) error {
	next := now.Add(sessionIdleTimeout).UnixNano()
	store := repository.Use(tx)
	digest := sessionDigest(token)
	updated, err := store.RefreshSession(binding.ID, digest, now.UnixNano(), next)
	if err != nil {
		return WrapInternal("refresh access session failed", err)
	}
	if !updated {
		next, err = store.ExtendedSessionExpiry(binding.ID, digest, next)
		if repository.IsNotFound(err) {
			return invalidAccessSession()
		}
		if err != nil {
			return WrapInternal("verify access session failed", err)
		}
	}
	binding.SessionExpiresNS = max(binding.SessionExpiresNS, next)
	return nil
}

// Invalidate in the management transaction. In shared mode even a legacy
// key-only binding with no session or previous beat may have a pending write.
func (r *Runtime) invalidateBindingAccess(tx *gorm.DB, scope repository.BindingScope) error {
	return r.clearBindingSession(tx, scope, true)
}

// Expiry ends a session and its seat. Unlike an explicit revocation, it does
// not invalidate the device identity or require a new administrator grant.
func (r *Runtime) clearBindingSession(tx *gorm.DB, scope repository.BindingScope, revokeDevice bool) error {
	policy := repository.SessionInvalidation{RevokeDevice: revokeDevice, DatabaseSeats: r.databaseSeatsEnabled()}
	if err := repository.Use(tx).InvalidateSessions(scope, policy); err != nil {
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
		binding, err := repository.Use(tx).BoundDeviceBinding(nodeID, licenseID)
		if repository.IsNotFound(err) {
			return ErrNotFound("binding not found")
		}
		if err != nil {
			return WrapInternal("get binding failed", err)
		}
		if binding.SessionExpiresNS == 0 {
			return nil
		}
		if err := s.rt.invalidateBindingAccess(tx, repository.OneBinding(binding.ID)); err != nil {
			return err
		}
		revoked = true
		return recordAuditLog(ctx, tx, "node", nodeID, "revoke_access_session", map[string]any{"license_id": licenseID, "binding_id": binding.ID})
	})
}
