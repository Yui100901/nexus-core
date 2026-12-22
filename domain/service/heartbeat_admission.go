package service

import (
	"context"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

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

type heartbeatGrant = repository.HeartbeatGrant

func policyLookup(row *repository.HeartbeatPolicy) heartbeatLookup {
	if row == nil {
		return heartbeatLookup{}
	}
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

// Only resolve the lock identity here. The live grant is rechecked under
// the license slot or the replay-claim transaction before admitting a device.
func lookupHeartbeat(ctx context.Context, db *gorm.DB, productID uint, code, token string) (heartbeatLookup, error) {
	var digest string
	if token != "" {
		digest = sessionDigest(token)
	}
	policy, err := repository.Use(db.WithContext(ctx)).HeartbeatPolicy(productID, code, digest, time.Now())
	return policyLookup(policy), err
}

func readHeartbeatGrant(db *gorm.DB, licenseID uint, device string) (*heartbeatGrant, error) {
	return repository.Use(db).HeartbeatGrant(licenseID, device)
}

func readSignedHeartbeat(ctx context.Context, tx *gorm.DB, productID uint, code, device, token string) (heartbeatLookup, *heartbeatGrant, error) {
	policy, grant, err := repository.Use(tx.WithContext(ctx)).SignedHeartbeat(productID, code, device, sessionDigest(token), time.Now())
	return policyLookup(policy), grant, err
}

func updateHeartbeatNode(tx *gorm.DB, nodeID uint, deviceCode string, now time.Time, claimedTx bool) error {
	store := repository.Use(tx)
	updated, err := store.RecordHeartbeat(nodeID, deviceCode, now, claimedTx)
	if err != nil {
		return WrapInternal("update node heartbeat failed", err)
	}
	if updated {
		return nil
	}
	matched, err := store.HeartbeatRecorded(nodeID, deviceCode, now)
	if err != nil {
		return WrapInternal("verify node heartbeat failed", err)
	}
	if !matched {
		return accessDenied(ErrorKindConflict, "node_inactive", "node is no longer active")
	}
	return nil
}
