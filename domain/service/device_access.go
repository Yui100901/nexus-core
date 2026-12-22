package service

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"nexus-core/deviceidentity"
	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/secureaccess"

	"gorm.io/gorm"
)

type proofKey struct{}

type deviceProof struct {
	// Trusted proof contexts may only be consumed by the runtime which
	// opened them, including when two databases share a restored profile.
	owner             *accessState
	profile           secureaccess.Profile
	keys              secureaccess.Keys
	opened            *secureaccess.Opened
	cert              secureaccess.Certificate
	attestationExpiry time.Time
}

func proofOf(ctx context.Context) *deviceProof {
	p, _ := ctx.Value(proofKey{}).(*deviceProof)
	return p
}

func invalidDevice() error {
	return accessDenied(ErrorKindForbidden, "device_proof_invalid", "valid device proof required")
}

// Deprecated: use AccessService.OpenSecure.
func OpenSecure(ctx context.Context, appKey string, raw []byte) (context.Context, *secureaccess.Opened, error) {
	return (&AccessService{}).OpenSecure(ctx, appKey, raw)
}

// OpenSecure authenticates the wire request. The product and binding are
// re-read at admission, since a concurrent administrator can revoke either.
func (s *AccessService) OpenSecure(ctx context.Context, appKey string, raw []byte) (context.Context, *secureaccess.Opened, error) {
	if len(appKey) != 32 {
		return ctx, nil, invalidDevice()
	}
	if _, err := hex.DecodeString(appKey); err != nil {
		return ctx, nil, invalidDevice()
	}
	p, err := readApplication(ctx, s.rt.db(), appKey)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil, invalidDevice()
	}
	if err != nil {
		return ctx, nil, WrapInternal("read application", err)
	}
	keys, err := s.state().loadKeys(p)
	if err != nil {
		return ctx, nil, WrapInternal("access key unavailable", err)
	}
	opened, err := secureaccess.OpenRequest(keys, p, raw)
	if err != nil {
		return ctx, nil, invalidDevice()
	}
	proof := &deviceProof{owner: s.state(), profile: p, keys: keys, opened: opened}
	return context.WithValue(ctx, proofKey{}, proof), opened, nil
}

// Deprecated: use AccessService.AcceptProof.
func AcceptProof(ctx context.Context, productID uint, deviceCode string) error {
	return (&AccessService{}).AcceptProof(ctx, productID, deviceCode)
}

func (s *AccessService) AcceptProof(ctx context.Context, productID uint, deviceCode string) error {
	if err := s.verifyDeviceProof(ctx, productID, deviceCode); err != nil {
		return err
	}
	return s.claimProof(s.rt.db().WithContext(ctx), proofOf(ctx).opened.Request)
}

func (s *AccessService) verifyDeviceProof(ctx context.Context, productID uint, deviceCode string) error {
	p := proofOf(ctx)
	if p == nil || p.owner != s.state() || productID == 0 || productID != p.profile.ProductID || deviceCode == "" {
		return invalidDevice()
	}
	req := p.opened.Request
	policy := s.state().policy
	if s.rt == nil {
		policy = deviceidentity.PolicyFromEnv()
	}
	deadline, err := policy.VerifyWithDeadline(req.Attestation, p.opened.DevicePublic, productID, deviceCode)
	if err != nil {
		return invalidDevice()
	}
	p.attestationExpiry = deadline
	if req.Certificate != "" {
		cert, err := p.opened.VerifyCertificate(p.profile)
		if err != nil || cert.DevicePublic != p.opened.DevicePublic {
			return invalidDevice()
		}
		p.cert = cert
	}
	if req.Op == "heartbeat" || req.Op == "resume" {
		if req.Certificate == "" || req.Grant != "" {
			return invalidDevice()
		}
	}
	return nil
}

// Persist each signed request ID across protocol switches and service restarts.
// Cleanup is bounded. Retain through the last admissible second, including
// requests signed by devices whose clocks run ahead.
func (s *AccessService) claimProof(db *gorm.DB, req secureaccess.Request) error {
	now := time.Now().Unix()
	if req.IssuedAt < now-secureaccess.ClockSkewSeconds || req.IssuedAt > now+secureaccess.ClockSkewSeconds {
		return invalidDevice()
	}
	r := db.Exec("INSERT INTO access_nonce(id,expires) VALUES (?,?) ON CONFLICT(id) DO NOTHING", req.AppKey+":"+req.RequestID, req.IssuedAt+secureaccess.ClockSkewSeconds)
	if r.Error != nil {
		return WrapInternal("claim request id", r.Error)
	}
	if r.RowsAffected != 1 {
		return accessDenied(ErrorKindConflict, "request_replayed", "duplicate request")
	}
	if s.state().cleanupCounter.Add(1)%128 == 1 {
		if err := db.Exec("DELETE FROM access_nonce WHERE rowid IN (SELECT rowid FROM access_nonce WHERE expires < ? LIMIT 512)", now).Error; err != nil {
			return WrapInternal("expire request ids", err)
		}
	}
	return nil
}

func requireAccessPolicy(ctx context.Context, db *gorm.DB, product uint) error {
	app, err := application(db, product)
	if err != nil {
		return err
	}
	return checkAccessPolicy(ctx, app)
}

// All enrollment and heartbeat entry points, including legacy HTTP, arrive here.
func checkAccessPolicy(ctx context.Context, app model.AccessApplication) error {
	p := proofOf(ctx)
	if p == nil {
		if app.ProductID != 0 {
			return accessDenied(ErrorKindForbidden, "secure_access_required", "use the secure access protocol")
		}
		return nil
	}
	if p.profile != applicationProfile(app) || p.opened.Request.IssuedAt < time.Now().Unix()-secureaccess.ClockSkewSeconds {
		return invalidDevice()
	}
	return nil
}

func (p *deviceProof) matches(b *model.NodeLicenseBinding) bool {
	c := p.cert
	return c.ProductID == b.ProductID && c.NodeID == b.NodeID && c.LicenseID == b.LicenseID &&
		c.Serial != "" && c.Serial == b.DeviceSerial && c.DevicePublic == b.DevicePublic && !b.LicenseForcedOffline
}

// Called within the existing enrollment transaction. Any failure rolls back
// binding creation, status restoration, grant consumption and activation.
func enrollDevice(ctx context.Context, tx *gorm.DB, r *RegisterResult, wasForced bool) error {
	p := proofOf(ctx)
	if p == nil {
		return nil
	}
	var b model.NodeLicenseBinding
	if err := tx.Where("node_id=? AND license_id=? AND status=?", r.NodeID, r.LicenseID, entity.BindingStatusBound).Take(&b).Error; err != nil {
		return WrapInternal("load device binding", err)
	}
	if err := p.prepareDevice(r, &b, wasForced); err != nil {
		return err
	}
	fields := map[string]any{"device_public": b.DevicePublic, "device_serial": b.DeviceSerial, "recovery_hash": "", "recovery_until": 0}
	if err := tx.Model(&b).UpdateColumns(fields).Error; err != nil {
		return WrapInternal("bind device key", err)
	}
	return nil
}

func (p *deviceProof) prepareDevice(r *RegisterResult, b *model.NodeLicenseBinding, wasForced bool) error {
	req := p.opened.Request
	if req.Grant != "" {
		if b.RecoveryUntil <= time.Now().Unix() || !hmac.Equal([]byte(b.RecoveryHash), []byte(sessionDigest(req.Grant))) {
			return invalidDevice()
		}
	} else {
		if wasForced || b.LicenseForcedOffline || b.RecoveryHash != "" || (b.DevicePublic != "" && (b.DevicePublic != p.opened.DevicePublic || b.DeviceSerial == "")) {
			return accessDenied(ErrorKindForbidden, "device_reauthorization_required", "administrator approval required")
		}
		if req.Certificate != "" && !p.matches(b) {
			return invalidDevice()
		}
	}
	cert := secureaccess.Certificate{AppKey: p.profile.AppKey, DevicePublic: p.opened.DevicePublic, Serial: randomID(),
		ProductID: r.ProductID, NodeID: r.NodeID, LicenseID: r.LicenseID}
	signed, err := secureaccess.SignCertificate(p.keys, cert)
	if err != nil {
		return WrapInternal("sign device certificate", err)
	}
	b.DevicePublic, b.DeviceSerial = cert.DevicePublic, cert.Serial
	r.DeviceCertificate = signed
	return nil
}

type ResumeResult struct {
	NodeID           uint       `json:"node_id"`
	LicenseID        uint       `json:"license_id"`
	ProductID        uint       `json:"product_id"`
	SessionToken     string     `json:"session_token"`
	SessionExpiresAt *time.Time `json:"session_expires_at"`
}

// Only an idle session or the current session holder may resume. Explicit
// invalidation clears the hash and certificate serial, requiring re-enrollment.
func (s *AccessService) Resume(ctx context.Context, device string, product uint, version string) (*ResumeResult, error) {
	p := proofOf(ctx)
	if p == nil || p.owner != s.state() || p.cert.LicenseID == 0 {
		return nil, invalidDevice()
	}
	c := p.cert
	var out ResumeResult
	err := s.rt.enrollmentTransaction(ctx, c.LicenseID, device, func(tx *gorm.DB) error {
		if err := requireAccessPolicy(ctx, tx, product); err != nil {
			return err
		}
		prod, err := heartbeatProduct(ctx, tx, product, version)
		if err != nil {
			return WrapInternal("get product", err)
		}
		if prod == nil {
			return invalidDevice()
		}
		if err = requireEnabledProduct(prod.Status); err != nil {
			return err
		}
		if !prod.CheckVersionSupportedByCode(version) {
			return accessDenied(ErrorKindBadRequest, "version_unsupported", "product version not supported")
		}
		license, err := GetLicenseEntityByID(ctx, tx, c.LicenseID)
		if err != nil {
			return WrapInternal("get license", err)
		}
		if license == nil || license.ProductID != product {
			return invalidDevice()
		}
		if err = s.rt.requireHeartbeatLicense(license, time.Now()); err != nil {
			return err
		}
		n, err := GetNodeEntityByCode(ctx, tx, device)
		if err != nil {
			return WrapInternal("get node", err)
		}
		if n == nil || n.ID != c.NodeID || !n.IsValid() || n.Status == entity.NodeStatusForcedOffline {
			return invalidDevice()
		}
		var b model.NodeLicenseBinding
		err = tx.Where("node_id=? AND license_id=? AND status=?", n.ID, license.ID, entity.BindingStatusBound).Take(&b).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return WrapInternal("check enrollment", err)
		}
		if err != nil || !p.matches(&b) || b.SessionTokenHash == "" {
			return invalidDevice()
		}
		r := RegisterResult{ProductID: product, LicenseID: license.ID, NodeID: n.ID}
		if err := issueAccessSession(tx, &r, p.opened.Request.Token); err != nil {
			return err
		}
		out = ResumeResult{r.NodeID, r.LicenseID, product, r.SessionToken, r.SessionExpiresAt}
		return recordAuditLog(ctx, tx, "node", n.ID, "resume_device_session", map[string]any{"license_id": license.ID})
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
