package service

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestHeartbeatVersionSupportMatchesFullProduct(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "device")
	id := f.product.ID
	var first model.ProductVersion
	requireSeatSuccess(t, f.db.Where("product_id = ?", id).First(&first).Error)
	// Versions with distinct offsets still compare by instant, not by date text.
	same := first.ReleaseDate.In(time.FixedZone("east", 8*3600))
	older := same.Add(-time.Second)
	newer := same.Add(time.Second)
	other, err := f.productService.CreateProduct(f.ctx, CreateProductCommand{Name: "other"})
	requireSeatSuccess(t, err)
	rows := []model.ProductVersion{
		{ProductID: id, VersionCode: "same", Status: 1, ReleaseDate: &same},
		{ProductID: id, VersionCode: "old", Status: 1, ReleaseDate: &older},
		{ProductID: id, VersionCode: "new", Status: 1, ReleaseDate: &newer},
		{ProductID: id, VersionCode: "disabled", Status: 2, ReleaseDate: &newer},
		{ProductID: id, VersionCode: "no-date", Status: 1},
		{ProductID: id, VersionCode: "gone", Status: 1, ReleaseDate: &newer},
		{ProductID: other.ID, VersionCode: "disabled", Status: 1, ReleaseDate: &newer},
		{ProductID: other.ID, VersionCode: "foreign", Status: 1, ReleaseDate: &newer},
	}
	requireSeatSuccess(t, f.db.Create(&rows).Error)
	requireSeatSuccess(t, f.db.Delete(&rows[5]).Error)
	check := func(code string, want bool) {
		t.Helper()
		full, err := GetProductEntityByID(f.ctx, f.db, id)
		requireSeatSuccess(t, err)
		limited, err := heartbeatProduct(f.ctx, f.db, id, code)
		requireSeatSuccess(t, err)
		if limited == nil || limited.ID != id || limited.Status != full.Status || len(limited.VersionList) > 2 ||
			limited.CheckVersionSupportedByCode(code) != want || full.CheckVersionSupportedByCode(code) != want {
			t.Fatalf("unexpected support for %q (want %t), projected versions %+v", code, want, limited)
		}
		_, err = f.accessService.Heartbeat(f.ctx, "device", id, code, f.license.LicenseKey)
		if want {
			requireSeatSuccess(t, err)
		} else {
			var app *AppError
			if !errors.As(err, &app) || app.Reason != "version_unsupported" {
				t.Fatalf("%q got %v", code, err)
			}
		}
	}
	for _, code := range []string{"1.0.0", "same", "new"} {
		check(code, true)
	}
	for _, code := range []string{"old", "disabled", "no-date", "gone", "foreign", "missing"} {
		check(code, false)
	}
	at := time.Now().UTC().Add(time.Hour)
	_, err = f.productService.CreateProductVersion(f.ctx, CreateProductVersionCommand{ProductID: id, VersionCode: "scheduled", Method: ReleaseScheduled, ReleaseDate: &at})
	requireSeatSuccess(t, err)
	check("scheduled", false)
	requireSeatSuccess(t, f.productService.releaseDueProductVersionsAt(f.ctx, at))
	check("scheduled", true)
	for _, minID := range []any{nil, rows[4].ID, rows[5].ID, rows[7].ID} {
		requireSeatSuccess(t, f.db.Model(&model.Product{}).Where("id = ?", id).Update("min_supported_version_id", minID).Error)
		check("scheduled", false)
	}

	// A missing target must not mask product status, and neither join may
	// resurrect a soft-deleted product.
	requireSeatSuccess(t, f.db.Model(&model.Product{}).Where("id = ?", id).Update("status", entity.ProductStatusDisabled).Error)
	for _, reason := range []string{"product_disabled", "product_invalid"} {
		_, err = f.accessService.Heartbeat(f.ctx, "device", id, "missing", f.license.LicenseKey)
		var app *AppError
		if !errors.As(err, &app) || app.Reason != reason {
			t.Fatalf("expected %s, got %v", reason, err)
		}
		if reason == "product_disabled" {
			requireSeatSuccess(t, f.db.Delete(&model.Product{}, id).Error)
		}
	}
}

func TestHeartbeatVersionLookupIsIndexedAndBounded(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "device")
	at := time.Now().Add(time.Minute)
	versions := make([]model.ProductVersion, 500)
	for i := range versions {
		versions[i] = model.ProductVersion{ProductID: f.product.ID, VersionCode: fmt.Sprintf("build-%d", i), Status: 1, ReleaseDate: &at}
	}
	requireSeatSuccess(t, f.db.CreateInBatches(&versions, 50).Error)
	full, err := GetProductEntityByID(f.ctx, f.db, f.product.ID)
	requireSeatSuccess(t, err)
	if len(full.VersionList) != 501 {
		t.Fatal("full product lost versions")
	}
	var statement string
	var args []any
	var queries int
	var fetched int64
	requireSeatSuccess(t, f.db.Callback().Query().After("gorm:query").Register("test:heartbeat_versions", func(tx *gorm.DB) {
		if tx.Statement.Table == "product" || tx.Statement.Table == "product_version" {
			queries++
			fetched += tx.RowsAffected
			statement = tx.Statement.SQL.String()
			args = append([]any(nil), tx.Statement.Vars...)
		}
	}))
	_, err = f.accessService.Heartbeat(f.ctx, "device", f.product.ID, "build-499", f.license.LicenseKey)
	requireSeatSuccess(t, err)
	if queries != 1 || fetched != 1 {
		t.Fatalf("product queries %d, rows %d", queries, fetched)
	}
	var plan []struct{ Detail string }
	requireSeatSuccess(t, f.db.Raw("EXPLAIN QUERY PLAN "+statement, args...).Scan(&plan).Error)
	var target, minimum bool
	for _, step := range plan {
		target = target || strings.Contains(step.Detail, "idx_product_version_code")
		minimum = minimum || strings.Contains(step.Detail, "minimum USING INTEGER PRIMARY KEY")
	}
	if !target || !minimum {
		t.Fatalf("missing version index lookup: %v", plan)
	}
}
