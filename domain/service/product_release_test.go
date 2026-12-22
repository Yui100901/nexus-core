package service

import (
	"context"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestProductReleaseModesAndRescheduling(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	ps, ctx := f.productService, f.ctx
	old := time.Now().Add(-time.Hour)
	held, err := ps.CreateProductVersion(ctx, CreateProductVersionCommand{
		ProductID: f.product.ID, VersionCode: "held", Method: ReleaseHold, ReleaseDate: &old,
	})
	if err != nil || held.Status != 0 || held.ReleaseDate != nil {
		t.Fatalf("hold leaked a pending date: %+v %v", held, err)
	}
	if err := ps.ReleaseDueProductVersions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := NewProductService().ReleaseDueProductVersions(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.accessService.Register(ctx, AccessCommand{DeviceCode: "held-device", ProductID: f.product.ID, LicenseKey: f.license.LicenseKey, VersionCode: "held"}); err == nil {
		t.Fatal("held version accepted registration")
	}
	product, err := ps.GetProductDataByID(ctx, f.product.ID)
	if err != nil || product.MinSupportedVersionID == nil || *product.MinSupportedVersionID == held.ID {
		t.Fatal("held version changed minimum")
	}

	at := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	cmd := ReleaseNewVersionCommand{ProductID: f.product.ID, VersionID: held.ID, ReleaseDate: &at}
	if err := ps.ReleaseVersion(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if err := ps.releaseDueProductVersionsAt(ctx, at.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	read := func() model.ProductVersion {
		t.Helper()
		var v model.ProductVersion
		if err := f.db.First(&v, held.ID).Error; err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := read(); v.Status != 0 || v.ReleaseDate == nil || !v.ReleaseDate.Equal(at) {
		t.Fatal("future release occurred early")
	}
	for i := 0; i < 2; i++ {
		if err := ps.releaseDueProductVersionsAt(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	if v := read(); v.Status != int(entity.VersionStatusAvailable) || !v.ReleaseDate.Equal(at) {
		t.Fatal("scheduled release not applied")
	}
	var count int64
	if err := f.db.Model(&model.AuditLog{}).Where("resource_id = ? AND action = ?", f.product.ID, "release_due_version").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("expected one release audit, got %d (%v)", count, err)
	}
	assertAppErrorKind(t, ps.ReleaseVersion(ctx, cmd), ErrorKindConflict)
	cmd.ReleaseDate = nil
	assertAppErrorKind(t, ps.ReleaseVersion(ctx, cmd), ErrorKindConflict)

	draft, err := ps.CreateProductVersion(ctx, CreateProductVersionCommand{ProductID: f.product.ID, VersionCode: "manual", Method: ReleaseHold})
	if err != nil {
		t.Fatal(err)
	}
	cmd.VersionID = draft.ID
	if err := ps.ReleaseVersion(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	assertAppErrorKind(t, ps.ReleaseVersion(ctx, cmd), ErrorKindConflict)
	immediate, err := ps.CreateProductVersion(ctx, CreateProductVersionCommand{ProductID: f.product.ID, VersionCode: "immediate", Method: ReleaseImmediate, ReleaseDate: &at})
	if err != nil || immediate.Status != 1 || immediate.ReleaseDate == nil || !immediate.ReleaseDate.Before(at) {
		t.Fatal("immediate release should use the server clock")
	}
}

// Reopen a real database containing historical SQLite DATETIME values with
// opposing offsets. Lexical order would publish the future version first.
func TestProductReleaseRestartAcrossTimeZones(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	p, err := f.productService.CreateProduct(f.ctx, CreateProductCommand{Name: "restart"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	east := now.Add(-time.Hour).In(time.FixedZone("east", 14*3600))
	utc := now.Add(-time.Minute)
	west := now.Add(time.Hour).In(time.FixedZone("west", -10*3600))
	versions := []model.ProductVersion{
		{ProductID: p.ID, VersionCode: "old-offset", ReleaseDate: &east},
		{ProductID: p.ID, VersionCode: "utc", ReleaseDate: &utc},
		{ProductID: p.ID, VersionCode: "future", ReleaseDate: &west},
	}
	if err := f.db.Create(&versions).Error; err != nil {
		t.Fatal(err)
	}
	held, err := f.productService.CreateProductVersion(f.ctx, CreateProductVersionCommand{
		ProductID: p.ID, VersionCode: "never", Method: ReleaseHold, ReleaseDate: &east,
	})
	if err != nil {
		t.Fatal(err)
	}
	var filename string
	if err := f.db.Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&filename).Error; err != nil || filename == "" {
		t.Fatalf("locate sqlite: %v", err)
	}
	conn, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := base.InitDatabaseSqlite(global.DBConnectConfig{DBPath: filename})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	global.DB = db
	ps := NewProductService()
	if err := ps.ReleaseDueProductVersions(f.ctx); err != nil {
		t.Fatal(err)
	}
	got, err := ps.GetProductDataByID(f.ctx, p.ID)
	if err != nil || got.MinSupportedVersionID == nil || *got.MinSupportedVersionID != versions[0].ID {
		t.Fatalf("minimum must follow absolute time: %+v %v", got, err)
	}
	if len(got.Versions) != 4 {
		t.Fatal("missing versions")
	}
	for _, v := range got.Versions {
		if v.ID == held.ID && v.ReleaseDate != nil {
			t.Fatal("held version retained a date")
		}
		want := v.ID == versions[0].ID || v.ID == versions[1].ID
		if (v.Status == int(entity.VersionStatusAvailable)) != want {
			t.Fatalf("version %s status = %d", v.VersionCode, v.Status)
		}
	}
}

// The owner must be able to wait for a scan in progress before closing SQLite.
func TestRunScheduledReleaseWorkerCanBeJoined(t *testing.T) {
	rt := newManagementRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scanning, unblock, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	requireSeatSuccess(t, rt.db().Callback().Query().Before("gorm:query").Register("test:block_release_scan", func(tx *gorm.DB) {
		close(scanning)
		<-unblock
	}))
	go func() {
		defer close(done)
		rt.Products().RunScheduledReleaseWorker(ctx, time.Hour)
	}()
	select {
	case <-scanning:
	case <-time.After(5 * time.Second):
		close(unblock)
		t.Fatal("missing initial scan")
	}
	cancel()
	select {
	case <-done:
		t.Error("worker returned while query was still running")
	default:
	}
	close(unblock)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}
}
