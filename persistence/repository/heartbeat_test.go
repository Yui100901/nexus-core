package repository

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestHeartbeatSavepointKeepsReplayClaim(t *testing.T) {
	_, db := setupRepositoryTestDB(t)
	store := Use(db)
	node := model.Node{DeviceCode: "rollback", Status: int(entity.NodeStatusNormal)}
	if err := store.CreateNode(&node); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	expiry := now.Add(time.Minute).Unix()
	err := db.Transaction(func(tx *gorm.DB) error {
		writes := Use(tx)
		if claimed, err := writes.ClaimAccessNonce("heartbeat", expiry); err != nil || !claimed {
			return fmt.Errorf("initial nonce claim = %v, err = %v", claimed, err)
		}
		if err := writes.MarkHeartbeatWrites(); err != nil {
			return err
		}
		if ok, err := writes.RecordHeartbeat(node.ID, node.DeviceCode, now, true); err != nil || !ok {
			return fmt.Errorf("telemetry write = %v, err = %v", ok, err)
		}
		return writes.RollbackHeartbeatWrites()
	})
	if err != nil {
		t.Fatal(err)
	}

	if claimed, err := store.ClaimAccessNonce("heartbeat", expiry); err != nil || claimed {
		t.Fatalf("replayed nonce claim = %v, err = %v", claimed, err)
	}
	row, err := store.NodeByID(node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.LastSeenAt != nil || row.OnlineAt != nil {
		t.Fatal("denied heartbeat committed node telemetry")
	}
}

func TestHeartbeatMatchesStoredLicenseKey(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	if Use(db).MatchesLicenseKey("", "") {
		t.Fatal("empty stored key matched an empty credential")
	}
	if err := licensekey.Enable(db, filepath.Join(t.TempDir(), "license-hmac.key")); err != nil {
		t.Fatal(err)
	}
	store := Use(db.WithContext(ctx))
	const raw = "heartbeat-license-key"
	license := model.License{LicenseKey: raw, ProductID: 7, ValidityHours: 24}
	if err := store.CreateLicense(&license); err != nil {
		t.Fatal(err)
	}
	grant, err := store.HeartbeatGrant(license.ID, "device")
	if err != nil {
		t.Fatal(err)
	}
	stored := grant.License.LicenseKey
	if stored == raw || !store.MatchesLicenseKey(stored, raw) {
		t.Fatal("heartbeat failed to validate the original credential against the protected key")
	}
	if store.MatchesLicenseKey(stored, stored) || store.MatchesLicenseKey(stored, "wrong-key") {
		t.Fatal("heartbeat accepted a digest or incorrect credential")
	}
}
