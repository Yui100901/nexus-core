package service

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
)

func TestLicenseFilterStatusBeforePaging(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	now := time.Date(2026, 10, 15, 12, 30, 0, 123456789, time.UTC)
	activated := now.Add(-24 * time.Hour)
	// The wall clock of the expired row sorts after the still-active row.
	past := now.Add(-time.Nanosecond).In(time.FixedZone("CST", 8*3600))
	future := now.Add(time.Nanosecond).In(time.FixedZone("PDT", -7*3600))
	const suffix = "zz42" // deliberately absent from the fixture's random hex key
	seq := 0
	add := func(product uint, keySuffix string, status entity.LicenseStatus, expiry *time.Time) uint {
		t.Helper()
		seq++
		row := model.License{
			LicenseKey: fmt.Sprintf("fixture-%d-%s", seq, keySuffix), ProductID: product,
			Status: int(status), ExpiredAt: expiry, ActivatedAt: &activated, ValidityHours: 24,
		}
		if status == entity.StatusInactive {
			row.ActivatedAt = nil
		}
		if err := f.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	product := f.product.ID
	id1 := add(product, suffix, entity.StatusActive, &past)
	equal := add(product, suffix, entity.StatusActive, &now)
	id2 := add(product, suffix, entity.StatusExpired, &past)
	revoked := add(product, suffix, entity.StatusRevoked, &past)
	unactivated := add(product, suffix, entity.StatusInactive, nil)
	id3 := add(product, suffix, entity.StatusActive, &past)
	futureID := add(product, suffix, entity.StatusExpired, &future)
	open := add(product, suffix, entity.StatusActive, nil)
	add(product+1, suffix, entity.StatusActive, &past)
	add(product, "xxxx", entity.StatusActive, &past)

	check := func(at time.Time, status entity.LicenseStatus, offset, limit int, want ...uint) {
		t.Helper()
		target, search := int(status), suffix
		got, err := listLicensesAt(f.ctx, ListLicensesCommand{
			ProductID: &product, LicenseKeySuffix: &search, Status: &target, Offset: offset, Limit: limit,
		}, at)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]uint, 0, len(got))
		for _, row := range got {
			if row.Status != target {
				t.Fatalf("status mismatch for %d: %d vs %d", row.ID, row.Status, target)
			}
			ids = append(ids, row.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("status %d, offset %d: got %v, want %v", target, offset, ids, want)
		}
	}
	check(now, entity.StatusExpired, 0, 2, id3, id2)
	check(now, entity.StatusExpired, 2, 2, id1)
	check(now, entity.StatusExpired, 4, 2)
	check(now, entity.StatusActive, 0, 2, open, futureID)
	check(now, entity.StatusActive, 2, 2, equal)
	check(now, entity.StatusRevoked, 0, 2, revoked)
	check(now, entity.StatusInactive, 0, 2, unactivated)
	check(now.Add(time.Nanosecond), entity.StatusExpired, 0, 0, id3, id2, equal, id1)
	check(now.Add(2*time.Nanosecond), entity.StatusActive, 0, 1, open)
}

func TestLicenseNaturalExpiryLifecycle(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "device")
	past := time.Now().Add(-time.Hour).In(time.FixedZone("east", 13*3600))
	if err := f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", past).Error; err != nil {
		t.Fatal(err)
	}
	check := func(status entity.LicenseStatus) LicenseData {
		t.Helper()
		expected := int(status)
		list, err := f.licenseService.ListLicenses(f.ctx, ListLicensesCommand{Status: &expected})
		if err != nil || len(list) != 1 || list[0].Status != expected {
			t.Fatalf("status %d returned %d rows: %v", expected, len(list), err)
		}
		detail, err := f.licenseService.GetLicenseDataByID(f.ctx, f.license.ID)
		if err != nil || detail.Status != expected || detail.CurrentNodeCount != 1 ||
			!detail.ActivatedAt.Equal(*list[0].ActivatedAt) || !detail.ExpiredAt.Equal(*list[0].ExpiredAt) {
			t.Fatalf("status %d detail/list mismatch: %v", expected, err)
		}
		return *detail
	}
	// No detail lookup or heartbeat precedes the expired filter.
	expired := check(entity.StatusExpired)
	if !expired.ExpiredAt.Equal(past) {
		t.Fatal("expiry was reconstructed instead of read")
	}
	assertAppErrorKind(t, f.beat("device"), ErrorKindConflict)
	if err := f.licenseService.RevokeLicense(f.ctx, f.license.ID); err != nil {
		t.Fatal(err)
	}
	check(entity.StatusRevoked)
	assertAppErrorKind(t, f.beat("device"), ErrorKindForbidden)
	if _, err := f.licenseService.RestoreLicense(f.ctx, RestoreLicenseCommand{ID: f.license.ID}); err != nil {
		t.Fatal(err)
	}
	check(entity.StatusExpired)
	before := time.Now()
	if err := f.licenseService.RenewLicense(f.ctx, RenewLicenseCommand{ID: f.license.ID, ExtraHours: 6}); err != nil {
		t.Fatal(err)
	}
	active := check(entity.StatusActive)
	if active.ExpiredAt.Before(before.Add(6*time.Hour)) || active.ExpiredAt.After(time.Now().Add(6*time.Hour)) {
		t.Fatal("expired renewal must restart from the renewal time")
	}
	if err := f.beat("device"); err != nil {
		t.Fatal(err)
	}
}

func TestLicenseCleanupUsesActualExpiry(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "device")
	future := time.Now().Add(time.Hour).In(time.FixedZone("west", -12*3600))
	if err := f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", future).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.licenseService.CleanInvalidLicense(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.beat("device"); err != nil {
		t.Fatalf("cleanup removed a valid license: %v", err)
	}
}
