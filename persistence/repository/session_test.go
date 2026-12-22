package repository

import (
	"errors"
	"strconv"
	"testing"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestInvalidateSessionsScopesAndRollback(t *testing.T) {
	_, db := setupRepositoryTestDB(t)
	store := Use(db)
	binding := func(node, license, product uint) model.NodeLicenseBinding {
		return model.NodeLicenseBinding{
			NodeID: node, LicenseID: license, ProductID: product, Status: int(entity.BindingStatusBound),
			DeviceSerial: "serial", SessionTokenHash: "digest", SessionExpiresNS: 10, RecoveryHash: "recovery", RecoveryUntil: 1, SeatUntilNS: 25, SeatEpoch: 7,
		}
	}
	rows := []model.NodeLicenseBinding{binding(1, 1, 1), binding(1, 2, 1), binding(2, 1, 1), binding(1, 3, 2)}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []BindingScope{{}, OneBinding(0), ProductBindings(0), NodeBindings(0), LicenseBindings(0)} {
		if err := store.InvalidateSessions(invalid, SessionInvalidation{}); err == nil {
			t.Fatal("unbounded invalidation accepted")
		}
	}
	for _, tc := range []struct {
		name   string
		scope  BindingScope
		target [4]bool
	}{
		{"binding", OneBinding(rows[0].ID), [4]bool{true}},
		{"node", NodeBindings(1), [4]bool{true, true, false, true}},
		{"license", LicenseBindings(1), [4]bool{true, false, true}},
		{"product", ProductBindings(1), [4]bool{true, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, policy := range []SessionInvalidation{
				{}, {RevokeDevice: true}, {DatabaseSeats: true}, {DatabaseSeats: true, RevokeDevice: true},
			} {
				checkSessionInvalidation(t, db, rows, tc.scope, tc.target[:], policy)
			}
		})
	}
	for _, old := range rows {
		got, err := store.BoundDeviceBinding(old.NodeID, old.LicenseID)
		if err != nil || got.SessionTokenHash != old.SessionTokenHash || got.SeatEpoch != old.SeatEpoch {
			t.Fatal("rollback changed an active session", err)
		}
	}
}

func checkSessionInvalidation(t *testing.T, db *gorm.DB, rows []model.NodeLicenseBinding, scope BindingScope, target []bool, policy SessionInvalidation) {
	t.Helper()
	rollback := errors.New("rollback")
	err := db.Transaction(func(tx *gorm.DB) error {
		store := Use(tx)
		if err := store.InvalidateSessions(scope, policy); err != nil {
			return err
		}
		for i, want := range rows {
			got, err := store.BoundDeviceBinding(want.NodeID, want.LicenseID)
			if err != nil {
				return err
			}
			if target[i] {
				want.SessionTokenHash, want.SessionExpiresNS, want.RecoveryHash, want.RecoveryUntil = "", 0, "", 0
				if policy.DatabaseSeats {
					want.SeatUntilNS = 0
					want.SeatEpoch++
				}
				if policy.RevokeDevice {
					want.DeviceSerial = ""
				}
			}
			if got.SessionTokenHash != want.SessionTokenHash || got.SessionExpiresNS != want.SessionExpiresNS ||
				got.RecoveryHash != want.RecoveryHash || got.RecoveryUntil != want.RecoveryUntil ||
				got.SeatUntilNS != want.SeatUntilNS || got.SeatEpoch != want.SeatEpoch || got.DeviceSerial != want.DeviceSerial {
				t.Fatalf("incorrect invalidation for row %d and policy %+v", i, policy)
			}
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}

func TestSessionRotationChecksCurrentBearerAtWrite(t *testing.T) {
	_, db := setupRepositoryTestDB(t)
	store := Use(db)
	row := model.NodeLicenseBinding{
		NodeID: 1, LicenseID: 2, ProductID: 3, Status: int(entity.BindingStatusBound),
		SessionTokenHash: "initial", SessionExpiresNS: 10,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	change := SessionRotation{
		NodeID: row.NodeID, LicenseID: row.LicenseID, ProductID: row.ProductID,
		NowNS: 9, ExpiresNS: 20, PreviousDigest: "initial", Digest: "rotated",
	}
	if ok, err := store.RotateSession(change); err != nil || !ok {
		t.Fatal("initial bearer rejected", err)
	}
	change.Digest = "replacement"
	change.NowNS, change.ExpiresNS = 19, 30
	if ok, err := store.RotateSession(change); err != nil || ok {
		t.Fatal("stale bearer replaced a live session", err)
	}
	change.NowNS = 20
	if ok, err := store.RotateSession(change); err != nil || !ok {
		t.Fatal("expired session cannot be replaced", err)
	}
	if ok, err := store.RefreshSession(row.ID, "rotated", 21, 40); err != nil || ok {
		t.Fatal("replaced bearer refreshed a new session", err)
	}
}

func TestNonceRetentionIsBoundedAndInclusive(t *testing.T) {
	_, db := setupRepositoryTestDB(t)
	s := Use(db)
	rows := make([]model.AccessNonce, 513)
	for i := range rows {
		rows[i] = model.AccessNonce{ID: strconv.Itoa(i), Expires: 99}
	}
	if err := db.CreateInBatches(&rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimAccessNonce("current", 100); err != nil || !ok {
		t.Fatal("initial claim", err)
	}
	if err := s.ExpireAccessNonces(100); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&model.AccessNonce{}).Count(&count).Error; err != nil || count != 2 {
		t.Fatalf("after one cleanup got %d rows, err %v", count, err)
	}
	if ok, err := s.ClaimAccessNonce("current", 100); err != nil || ok {
		t.Fatal("last admissible second accepted a replay", err)
	}
	if err := s.ExpireAccessNonces(101); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimAccessNonce("current", 102); err != nil || !ok {
		t.Fatal("expired claim retained", err)
	}
}
