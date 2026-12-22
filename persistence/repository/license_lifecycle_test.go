package repository

import (
	"errors"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestLicenseRenewalSharesTransactionAndRejectsStaleVersion(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	store := Use(db.WithContext(ctx))
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(time.Hour)
	row := model.License{ProductID: 1, LicenseKey: "renewal", Status: int(entity.StatusActive), ValidityHours: 1, ExpiredAt: &expiry}
	if err := store.CreateLicense(&row); err != nil {
		t.Fatal(err)
	}
	const op = "renew-1"
	before, err := store.LicenseForRenewal(row.ID, op)
	if err != nil {
		t.Fatal(err)
	}
	if before.LicenseKey != "" || before.PreviousHours != nil {
		t.Fatal("renewal read returned a credential or an unrelated operation")
	}
	next := entity.License{ID: row.ID, Status: entity.StatusActive, ValidityHours: before.ValidityHours, ExpiredAt: before.ExpiredAt}
	next.Renew(now, 2)
	rollback := errors.New("audit rejected")
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current := Use(tx)
		changed, err := current.ApplyRenewal(before, &next)
		if err != nil {
			return err
		}
		if !changed {
			return errors.New("fresh snapshot was rejected")
		}
		if err := current.RecordRenewal(row.ID, op, 2); err != nil {
			return err
		}
		inside, err := current.LicenseForRenewal(row.ID, op)
		if err != nil {
			return err
		}
		if inside.PreviousHours == nil || *inside.PreviousHours != 2 || inside.ValidityHours != 3 ||
			inside.LifecycleVersion != before.LifecycleVersion+1 || !inside.ExpiredAt.Equal(now.Add(3*time.Hour)) {
			return errors.New("renewal and replay record are not visible inside caller transaction")
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	after, err := store.LicenseForRenewal(row.ID, op)
	if err != nil {
		t.Fatal(err)
	}
	if after.PreviousHours != nil || after.LifecycleVersion != before.LifecycleVersion || after.ValidityHours != 1 || !after.ExpiredAt.Equal(expiry) {
		t.Fatal("rolled back renewal leaked committed fields or operation")
	}
	mask := "new-entitlement"
	if ok, err := store.PatchLicense(row.ID, entity.LicensePatch{FeatureMask: &mask}); err != nil || !ok {
		t.Fatalf("patch changed=%v err=%v", ok, err)
	}
	if changed, err := store.ApplyRenewal(before, &next); err != nil || changed {
		t.Fatalf("stale renewal changed=%v err=%v", changed, err)
	}
}

func TestLicenseFilterHonorsInstantBeforePagination(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	store := Use(db.WithContext(ctx))
	now := time.Date(2026, 12, 22, 12, 0, 0, 123456789, time.UTC)
	past := now.Add(-time.Nanosecond).In(time.FixedZone("east", 8*3600))
	product, active, suffix := uint(2), int(entity.StatusActive), "1234"
	rows := []model.License{
		{ProductID: product, LicenseKey: "equal-1234", Status: active, ExpiredAt: &now},
		{ProductID: product, LicenseKey: "past-1234", Status: active, ExpiredAt: &past},
		{ProductID: product, LicenseKey: "open-1234", Status: active},
		{ProductID: product, LicenseKey: "other-9999", Status: active},
		{ProductID: product + 1, LicenseKey: "other-1234", Status: active},
	}
	if err := store.CreateLicenses(rows); err != nil {
		t.Fatal(err)
	}
	filter := LicenseFilter{ProductID: &product, Status: &active, KeySuffix: &suffix, Page: Page{Offset: 1, Limit: 1}}
	page, err := store.LicensesAt(now, filter)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].ID != rows[0].ID {
		t.Fatal("wrong page after product, suffix and exact status filtering")
	}
	if err := store.RequireLicense(0); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("zero ID matched a live license, err=%v", err)
	}
}
