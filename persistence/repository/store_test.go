package repository

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestStoreBorrowsTransactionAndProtectedKeys(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	if err := licensekey.Enable(db, filepath.Join(t.TempDir(), "license.key")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rollback := errors.New("rollback after read")
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := Use(tx)
		if store.Context() != ctx || !store.IsSQLite() {
			t.Fatal("lost context or dialect")
		}
		if _, ok := store.SingleSQLitePool(); ok {
			t.Fatal("transaction cannot share a pending pool lookup")
		}
		row := model.License{LicenseKey: "unit-single-1234"}
		batch := []model.License{{LicenseKey: "unit-batch-5678"}}
		if err := store.CreateLicense(&row); err != nil {
			return err
		}
		if err := store.CreateLicenses(batch); err != nil {
			return err
		}
		if row.LicenseKey != "unit-single-1234" || batch[0].LicenseKey != "unit-batch-5678" {
			t.Fatal("issuance did not return original credentials")
		}
		for _, item := range []model.License{row, batch[0]} {
			stored, err := store.LicenseByKey(item.LicenseKey)
			if err != nil {
				return err
			}
			if stored.ID == 0 || stored.ID != item.ID || stored.LicenseKey == item.LicenseKey || stored.LicenseKey != licensekey.Storage(db, item.LicenseKey) {
				t.Fatal("expected protected key on the same transaction")
			}
		}
		// A failed insert must not replace a caller's input with a storage digest.
		duplicate := model.License{LicenseKey: row.LicenseKey}
		if err := store.CreateLicense(&duplicate); err == nil || duplicate.LicenseKey != row.LicenseKey {
			t.Fatal("expected duplicate error and unchanged credential")
		}
		conflict := []model.License{{LicenseKey: row.LicenseKey}, {LicenseKey: "unit-another-9012"}}
		if err := store.CreateLicenses(conflict); err == nil || conflict[0].LicenseKey != row.LicenseKey || conflict[1].LicenseKey != "unit-another-9012" {
			t.Fatal("expected duplicate error and unchanged batch")
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	store := Use(db.WithContext(ctx))
	for _, key := range []string{"unit-single-1234", "unit-batch-5678"} {
		if _, err := store.LicenseByKey(key); !IsNotFound(err) {
			t.Fatalf("rollback lost: %v", err)
		}
	}
}

func TestStoreLookupScopeAndCompatibility(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	store := Use(db)
	row := model.License{LicenseKey: "lookup-1234"}
	if err := store.CreateLicense(&row); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LicenseByID(0); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("zero id matched row: %v", err)
	}
	if got, err := NewLicenseRepository().GetByID(ctx, db, 0); err != nil || got != nil {
		t.Fatalf("legacy missing row must return nil, nil: %v", err)
	}
	// An absent equality operand must not broaden to IS NULL on mutation.
	if n, err := UpdateByColumn[model.License](ctx, db, "expired_at", nil, map[string]any{"status": 3}); err != nil || n != 0 {
		t.Fatalf("update nil: %d, %v", n, err)
	}
	if n, err := DeleteByUniqueColumn[model.License](ctx, db, "expired_at", nil); err != nil || n != 0 {
		t.Fatalf("delete nil: %d, %v", n, err)
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if _, err := Use(db.WithContext(cancelled)).LicenseByID(row.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}
