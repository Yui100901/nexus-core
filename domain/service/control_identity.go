package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

const NodeTokenPrefix = "node_"

func ControlEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("NEXUS_CONTROL_ENABLED")), "true")
}

func controlTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Register rotates only this binding's credential. Never persist the bearer.
func issueControlToken(tx *gorm.DB, nodeID, licenseID uint, previous string) (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", WrapInternal("generate node credential failed", err)
	}
	token := NodeTokenPrefix + base64.RawURLEncoding.EncodeToString(buf[:])
	// Replaying a shared license and device code must not disclose or reset
	// the device's credential. Claim a legacy binding once or rotate by proof.
	res := tx.Model(&model.NodeLicenseBinding{}).
		Where("node_id = ? AND license_id = ? AND status = ?", nodeID, licenseID, entity.BindingStatusBound).
		Where("control_token_hash IS NULL OR control_token_hash = '' OR control_token_hash = ?", controlTokenHash(previous)).
		Update("control_token_hash", controlTokenHash(token))
	if res.Error != nil {
		return "", WrapInternal("store node credential failed", res.Error)
	}
	if res.RowsAffected == 0 {
		return "", nil
	}
	return token, nil
}

type nodeIdentityKey struct{}
type nodeIdentity struct {
	nodeID    uint
	bindingID uint
	digest    string
}

// AuthenticateNode uses the legacy process-wide dependencies.
func AuthenticateNode(ctx context.Context, token string) (context.Context, error) {
	return (*Runtime)(nil).AuthenticateNode(ctx, token)
}

// AuthenticateNode only establishes identity. Re-check live authorization at
// each use, including after a long-running WebSocket handshake.
func (r *Runtime) AuthenticateNode(ctx context.Context, token string) (context.Context, error) {
	if !r.ControlEnabled() || !strings.HasPrefix(token, NodeTokenPrefix) {
		return nil, ErrForbidden("node identity required")
	}
	digest := controlTokenHash(token)
	var b model.NodeLicenseBinding
	err := r.db().WithContext(ctx).Select("id", "node_id").
		Where("control_token_hash = ? AND status = ?", digest, entity.BindingStatusBound).
		First(&b).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrForbidden("invalid node credential")
	}
	if err != nil {
		return nil, WrapInternal("verify node identity failed", err)
	}
	id := nodeIdentity{nodeID: b.NodeID, bindingID: b.ID, digest: digest}
	return id.withContext(ctx), nil
}

func (id nodeIdentity) withContext(ctx context.Context) context.Context {
	ctx = WithAuditOperator(ctx, fmt.Sprintf("node:%d", id.nodeID))
	return context.WithValue(ctx, nodeIdentityKey{}, id)
}

func nodeFromContext(ctx context.Context) nodeIdentity {
	id, _ := ctx.Value(nodeIdentityKey{}).(nodeIdentity)
	return id
}

// Keep the exact credential's binding, even when this device has other licenses.
// A nil service is used only while establishing the transport.
func (s *ControlService) authorizeNode(ctx context.Context, id nodeIdentity, nodeID uint, serviceDef *model.ControlService) error {
	if id.nodeID != nodeID || id.digest == "" {
		return ErrForbidden("node identity mismatch")
	}
	return s.validateControlBinding(ctx, nodeID, id.bindingID, id.digest, serviceDef)
}

func (s *ControlService) validateControlBinding(ctx context.Context, nodeID, bindingID uint, digest string, serviceDef *model.ControlService) error {
	return s.validateControlBindingIn(ctx, s.rt.db().WithContext(ctx), nodeID, bindingID, digest, serviceDef)
}

func (s *ControlService) validateControlBindingIn(ctx context.Context, db *gorm.DB, nodeID, bindingID uint, digest string, serviceDef *model.ControlService) error {
	if !s.rt.ControlEnabled() || nodeID == 0 || bindingID == 0 {
		return ErrForbidden("valid control binding required")
	}
	var binding model.NodeLicenseBinding
	query := db.Where("id = ? AND node_id = ? AND status = ? AND control_token_hash <> ''", bindingID, nodeID, entity.BindingStatusBound)
	if digest != "" {
		query = query.Where("control_token_hash = ?", digest)
	}
	if err := query.First(&binding).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrForbidden("node binding is no longer valid")
		}
		return WrapInternal("get control binding failed", err)
	}
	if binding.LicenseForcedOffline {
		return ErrForbidden("license binding requires registration")
	}
	node, err := GetNodeEntityByID(ctx, db, nodeID)
	if err != nil {
		return WrapInternal("get node failed", err)
	}
	if node == nil || !node.IsValid() {
		return ErrForbidden("invalid node")
	}
	var license model.License
	if err := db.Where("id = ? AND product_id = ?", binding.LicenseID, binding.ProductID).First(&license).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrForbidden("invalid control license")
		}
		return WrapInternal("get control license failed", err)
	}
	product, err := productRepo.GetByID(ctx, db, binding.ProductID)
	if err != nil {
		return WrapInternal("get control product failed", err)
	}
	if product == nil {
		return ErrForbidden("invalid control product")
	}
	if err := requireEnabledProduct(entity.ProductStatus(product.Status)); err != nil {
		return err
	}
	if !ToEntityLicense(&license).IsActive() {
		return ErrForbidden("inactive control license")
	}
	if serviceDef != nil && serviceDef.ProductID != nil && *serviceDef.ProductID != binding.ProductID {
		return ErrForbidden("control product mismatch")
	}
	return validateLicenseControlServiceScope(db, license.ID, serviceDef)
}

func (s *ControlService) authorizeControlResponse(ctx context.Context, command *model.ControlCommand) error {
	id := nodeFromContext(ctx)
	if command.BindingID != id.bindingID || command.NodeID != id.nodeID {
		return ErrForbidden("control command belongs to another binding")
	}
	serviceDef, err := s.getEnabledControlService(ctx, command.ServiceIdentifier)
	if err != nil {
		return err
	}
	if err := s.authorizeNode(ctx, id, command.NodeID, serviceDef); err != nil {
		return err
	}
	if command.Status == ControlCommandStatusPending {
		return ErrConflict("control command no longer accepts receipts")
	}
	return nil
}
