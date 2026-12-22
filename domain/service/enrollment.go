package service

import (
	"context"
	"fmt"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A device can first register for two licenses at once. Hold the device slot
// across lookup, creation/restoration and commit to give both the same node ID.
func (r *Runtime) enrollmentTransaction(ctx context.Context, id uint, deviceCode string, change func(*gorm.DB) error) error {
	unlock, err := r.locks().LockEnrollment(ctx, id, deviceCode)
	if err != nil {
		return err
	}
	defer unlock()
	return r.commitSeatChange(ctx, nil, change)
}

// registrationLicense checks the live policy, license and version in that
// order. The initial key lookup only selected the admission lock.
func registrationLicense(ctx context.Context, tx *gorm.DB, cmd AccessCommand, licenseID uint) (*entity.License, error) {
	productID, versionCode, licenseKey := cmd.ProductID, cmd.VersionCode, cmd.LicenseKey
	// Read the live application and only the requested and minimum
	// versions under the enrollment lock, regardless of release history.
	lookup, err := lookupHeartbeat(ctx, tx, productID, versionCode, "")
	if err != nil {
		return nil, WrapInternal("get product failed", err)
	}
	// A deleted product may still have an application policy. Preserve
	// its original denial even when the product join found no row.
	if lookup.product == nil {
		lookup.app, err = application(tx, productID)
		if err != nil {
			return nil, err
		}
	}
	if err := checkAccessPolicy(ctx, lookup.app); err != nil {
		return nil, err
	}
	license, err := GetLicenseEntityByKey(ctx, tx, licenseKey)
	if err != nil {
		return nil, WrapInternal("get license failed", err)
	}
	if license == nil || license.ID != licenseID {
		return nil, accessDenied(ErrorKindBadRequest, "license_invalid", "invalid license")
	}
	if license.ProductID != productID {
		return nil, accessDenied(ErrorKindForbidden, "product_mismatch", fmt.Sprintf("license does not support product id %d", productID))
	}

	product := lookup.product
	if product == nil {
		return nil, accessDenied(ErrorKindBadRequest, "product_invalid", "invalid product")
	}
	if err := requireEnabledProduct(product.Status); err != nil {
		return nil, err
	}
	if !product.CheckVersionSupportedByCode(versionCode) {
		return nil, accessDenied(ErrorKindBadRequest, "version_unsupported", "version not supported")
	}
	return license, nil
}

// Activation is prepared in memory. Persist it only after the binding
// succeeds, in the same transaction as the credentials and audit entry.
func prepareActivation(license *entity.License) (bool, error) {
	switch license.CalculateStatus(time.Now()) {
	case entity.StatusInactive:
		if !license.Activate(time.Now()) || !license.IsActive() {
			return false, accessDenied(ErrorKindConflict, "activation_failed", "license activation failed")
		}
		return true, nil
	case entity.StatusExpired:
		return false, accessDenied(ErrorKindConflict, "license_expired", "license not available")
	case entity.StatusRevoked:
		return false, accessDenied(ErrorKindConflict, "license_revoked", "license not available")
	}
	return false, nil
}

func persistActivation(tx *gorm.DB, license *entity.License) error {
	activated, err := repository.Use(tx).ActivateBoundLicense(license)
	if err != nil {
		return WrapInternal("update license activation failed", err)
	}
	if !activated {
		return accessDenied(ErrorKindConflict, "registration_changed", "license changed during activation, retry registration")
	}
	license.LifecycleVersion++
	return nil
}

// The device code stays unique after a soft delete. Only inspect the fields
// needed for admission and archiving, including when a prior node is hidden.
func enrollmentNode(tx *gorm.DB, code string) (model.Node, error) {
	prior, err := repository.Use(tx).EnrollmentNode(code)
	if err != nil {
		return prior, WrapInternal("check prior node failed", err)
	}
	return prior, nil
}

func createFreshNode(ctx context.Context, tx *gorm.DB, node *model.Node) error {
	prior, err := enrollmentNode(tx, node.DeviceCode)
	if err != nil {
		return err
	}
	return insertFreshNode(ctx, tx, node, prior)
}

// Only a soft-deleted row may give up its unique code. The replacement is a
// new node, so no old bindings, metadata or control commands follow the code.
func insertFreshNode(ctx context.Context, tx *gorm.DB, node *model.Node, prior model.Node) error {
	if prior.ID != 0 {
		if !prior.DeletedAt.Valid {
			return ErrConflict("device code is already registered")
		}
		renamed, err := repository.Use(tx).RenameArchivedNode(prior, "deleted-"+uuid.NewString())
		if err != nil {
			return WrapInternal("archive prior device code failed", err)
		}
		if !renamed {
			return ErrConflict("device code changed, retry registration")
		}
	}
	if err := repository.Use(tx.WithContext(ctx)).CreateNode(node); err != nil {
		return WrapInternal("create node failed", err)
	}
	if prior.ID != 0 {
		return recordAuditLog(ctx, tx, "node", prior.ID, "device_code_reused", map[string]interface{}{
			"device_code": prior.DeviceCode, "new_node_id": node.ID,
		})
	}
	return nil
}

// Only for a newly inserted node. There is no prior binding to rotate
// or recover. The unique (node, license) constraint must reject a collision,
// never upsert over a live session or a tombstone.
func bindNewRegistration(ctx context.Context, tx *gorm.DB, license *entity.License, r *RegisterResult, requestSession bool) error {
	if err := incrementLicenseNodeCount(ctx, tx, r.LicenseID); err != nil {
		return err
	}
	b := newBinding(r.NodeID, r.LicenseID, r.ProductID, time.Now())
	if p := proofOf(ctx); p != nil {
		if err := p.prepareDevice(r, &b, false); err != nil {
			return err
		}
	}
	if requestSession {
		if _, err := prepareAccessSession(r); err != nil {
			return err
		}
		b.SessionTokenHash = sessionDigest(r.SessionToken)
		b.SessionExpiresNS = r.SessionExpiresAt.UnixNano()
	}
	if err := repository.Use(tx).InsertBinding(&b); err != nil {
		return WrapInternal("create binding failed", err)
	}
	license.CurrentNodeCount++
	r.BindingEstablished = true
	return nil
}

func (s *NodeService) CleanUnboundNode(ctx context.Context) error {
	_, err := s.CleanUnboundNodeCount(ctx)
	return err
}

func (s *NodeService) CleanUnboundNodeCount(ctx context.Context) (int64, error) {
	removed := make(map[uint]bool)
	match := func(key *monitor.OnlineNodeKey) bool { return removed[key.NodeID] }
	var deleted int64
	err := s.rt.releaseAfterCommit(ctx, match, func(tx *gorm.DB) error {
		store := repository.Use(tx)
		for {
			ids, err := store.UnboundNodeIDs(400)
			if err != nil {
				return WrapInternal("find unbound nodes failed", err)
			}
			if len(ids) == 0 {
				break
			}
			count, err := store.DeleteUnboundNodes(ids)
			if err != nil {
				return WrapInternal("clean unbound nodes failed", err)
			}
			if count != int64(len(ids)) {
				return ErrConflict("node bindings changed, retry cleanup")
			}
			if err := invalidateNodeCommands(tx, ids...); err != nil {
				return err
			}
			if err := store.DeleteInactiveNodeBindings(ids); err != nil {
				return WrapInternal("clean inactive bindings failed", err)
			}
			for _, id := range ids {
				removed[id] = true
			}
			deleted += count
		}
		return recordAuditLog(ctx, tx, "node", 0, "clean_unbound", map[string]interface{}{"deleted": deleted})
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
