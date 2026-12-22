package service

import (
	"context"
	"testing"
	"time"

	"nexus-core/domain/entity"

	"gorm.io/gorm"
)

func TestProductVersionLookupIsScopedAndBounded(t *testing.T) {
	rt := newManagementRuntime(t)
	ctx, products := context.Background(), rt.Products()
	first, err := products.CreateProduct(ctx, CreateProductCommand{Name: "catalog one"})
	requireSeatSuccess(t, err)
	second, err := products.CreateProduct(ctx, CreateProductCommand{Name: "catalog two"})
	requireSeatSuccess(t, err)
	create := func(id uint, code string) error {
		_, err := products.CreateProductVersion(ctx, CreateProductVersionCommand{
			ProductID: id, VersionCode: code, Method: ReleaseHold,
		})
		return err
	}
	for _, code := range []string{"same", "other", "third"} {
		requireSeatSuccess(t, create(first.ID, code))
	}
	requireSeatSuccess(t, create(second.ID, "same"))

	var reads, rows int64
	requireSeatSuccess(t, rt.db().Callback().Query().After("gorm:query").Register("test:catalog_reads", func(db *gorm.DB) {
		if db.Statement.Table == "product_version" {
			reads++
			rows += db.RowsAffected
		}
	}))
	assertAppErrorKind(t, create(first.ID, "same"), ErrorKindConflict)
	requireSeatSuccess(t, create(first.ID, "Same"))
	if reads != 2 || rows != 1 {
		t.Fatalf("duplicate lookup loaded unrelated versions: %d queries, %d rows", reads, rows)
	}

	name := "  catalog "
	reads, rows = 0, 0
	page, err := products.ListProducts(ctx, ListProductsCommand{Name: &name, Limit: 1, Offset: 1})
	requireSeatSuccess(t, err)
	if len(page) != 1 || page[0].ID != first.ID || len(page[0].Versions) != 4 || reads != 1 || rows != 4 {
		t.Fatalf("wrong page or unrelated versions loaded: %+v, %d queries, %d rows", page, reads, rows)
	}
	_, err = products.ListProducts(ctx, ListProductsCommand{Offset: 2})
	requireSeatSuccess(t, err)
	if reads != 1 {
		t.Fatal("empty product page queried versions")
	}
}

func TestProductScheduledReleaseRollsBackMinimumOnAuditFailure(t *testing.T) {
	rt := newManagementRuntime(t)
	ctx, products := context.Background(), rt.Products()
	product, err := products.CreateProduct(ctx, CreateProductCommand{Name: "same instant"})
	requireSeatSuccess(t, err)
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for _, code := range []string{"z", "a"} {
		_, err := products.CreateProductVersion(ctx, CreateProductVersionCommand{
			ProductID: product.ID, VersionCode: code, Method: ReleaseScheduled, ReleaseDate: &at,
		})
		requireSeatSuccess(t, err)
	}
	requireSeatSuccess(t, rt.db().Exec(`CREATE TRIGGER block_release BEFORE INSERT ON audit_log
		WHEN NEW.action = 'release_due_version' BEGIN SELECT RAISE(ABORT, 'blocked audit'); END`).Error)
	assertAppErrorKind(t, products.releaseDueProductVersionsAt(ctx, at), ErrorKindInternal)
	unchanged, err := products.GetProductDataByID(ctx, product.ID)
	requireSeatSuccess(t, err)
	if unchanged.MinSupportedVersionID != nil || len(unchanged.Versions) != 2 || unchanged.Versions[0].Status != int(entity.VersionStatusUnreleased) {
		t.Fatalf("audit failure left partial changes: %+v", unchanged)
	}

	requireSeatSuccess(t, rt.db().Exec("DROP TRIGGER block_release").Error)
	requireSeatSuccess(t, products.releaseDueProductVersionsAt(ctx, at))
	released, err := products.GetProductDataByID(ctx, product.ID)
	requireSeatSuccess(t, err)
	if len(released.Versions) != 2 || released.Versions[0].VersionCode != "z" ||
		released.MinSupportedVersionID == nil || *released.MinSupportedVersionID != released.Versions[0].ID {
		t.Fatalf("earliest version ID must become the minimum on tied releases: %+v", released)
	}
	for _, version := range released.Versions {
		if version.Status != int(entity.VersionStatusAvailable) || version.ReleaseDate == nil || !version.ReleaseDate.Equal(at) {
			t.Fatalf("release did not preserve the scheduled instant: %+v", version)
		}
	}
}
