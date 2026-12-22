package service

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func newManagementRuntime(t *testing.T) *Runtime {
	t.Helper()
	dir := t.TempDir()
	db, err := base.InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: filepath.Join(dir, "management.db")})
	requireSeatSuccess(t, err)
	pool, err := db.DB()
	requireSeatSuccess(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	requireSeatSuccess(t, base.Migrate(db))
	requireSeatSuccess(t, licensekey.Enable(db, filepath.Join(dir, "license-hmac.key")))
	return NewRuntime(db, &global.Config{})
}

func TestManagementRuntimeIsolation(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			ctx := context.Background()
			// Both databases issue the same numeric IDs, but have different
			// lookup keys and independently managed seats.
			a, b := newManagementRuntime(t), newManagementRuntime(t)
			bind := func(rt *Runtime, code string) *IssuedLicenseData {
				t.Helper()
				p, err := rt.Products().CreateProduct(ctx, CreateProductCommand{Name: code})
				requireSeatSuccess(t, err)
				_, err = rt.Products().CreateProductVersion(ctx, CreateProductVersionCommand{
					ProductID: p.ID, VersionCode: "1.0", Method: ReleaseImmediate,
				})
				requireSeatSuccess(t, err)
				l, err := rt.Licenses().CreateLicense(ctx, CreateLicenseCommand{ProductID: p.ID, ValidityHours: 24, MaxConcurrent: 1})
				requireSeatSuccess(t, err)
				_, err = rt.Access().Register(ctx, AccessCommand{ProductID: p.ID, LicenseKey: l.LicenseKey, VersionCode: "1.0", DeviceCode: code})
				requireSeatSuccess(t, err)
				_, err = rt.Access().Heartbeat(ctx, code, p.ID, "1.0", l.LicenseKey)
				requireSeatSuccess(t, err)
				return l
			}
			first, second := bind(a, "a"), bind(b, "b")
			if first.ID != second.ID {
				t.Fatal("test requires colliding IDs")
			}
			_, err := b.Licenses().GetLicenseDataByKey(ctx, first.LicenseKey)
			assertAppErrorKind(t, err, ErrorKindNotFound)

			requireSeatSuccess(t, a.Licenses().RenewLicense(ctx, RenewLicenseCommand{ID: first.ID, ExtraHours: 5}))
			requireSeatSuccess(t, a.Licenses().ForceOfflineLicense(ctx, first.ID))
			summary, err := a.Monitor().GetOnlineSummary(ctx)
			requireSeatSuccess(t, err)
			if summary.TotalOnline != 0 {
				t.Fatal("forced seat survived")
			}
			summary, err = b.Monitor().GetOnlineSummary(ctx)
			requireSeatSuccess(t, err)
			if len(summary.Nodes) != 1 || summary.Nodes[0].DeviceCode != "b" {
				t.Fatal("force-offline crossed runtimes")
			}
			node, err := b.Nodes().GetNodeDataByID(ctx, summary.Nodes[0].NodeID)
			requireSeatSuccess(t, err)
			if node.DeviceCode != "b" {
				t.Fatal("wrong device returned")
			}
			rows, err := b.Licenses().ListLicenses(ctx, ListLicensesCommand{})
			requireSeatSuccess(t, err)
			if len(rows) != 1 || rows[0].ValidityHours != 24 {
				t.Fatal("renewal crossed runtimes")
			}
		})
	}
}

func TestLicenseIssuanceMatchesSingleEntryBatch(t *testing.T) {
	rt, ctx := newManagementRuntime(t), context.Background()
	p, err := rt.Products().CreateProduct(ctx, CreateProductCommand{Name: "issuance"})
	requireSeatSuccess(t, err)
	note := "private remark"
	one, err := rt.Licenses().CreateLicense(ctx, CreateLicenseCommand{
		ProductID: p.ID, ValidityHours: 24, MaxNodes: 5, MaxConcurrent: 2, FeatureMask: "A", Remark: &note,
	})
	requireSeatSuccess(t, err)
	batch, err := rt.Licenses().BatchCreateLicenses(ctx, BatchCreateLicenseCommand{
		ProductID: p.ID, ValidityHours: 24, MaxNodes: 5, MaxConcurrent: 2, FeatureMask: "A", Remark: &note, Count: 1,
	})
	requireSeatSuccess(t, err)
	if len(batch) != 1 || batch[0].LicenseKey == one.LicenseKey {
		t.Fatal("expected two distinct keys")
	}
	resource := "license"
	for i, key := range []string{one.LicenseKey, batch[0].LicenseKey} {
		entry, err := rt.Licenses().GetLicenseDataByKey(ctx, key)
		requireSeatSuccess(t, err)
		if entry.ProductID != p.ID || entry.ValidityHours != 24 || entry.MaxNodes != 5 || entry.MaxConcurrent != 2 || entry.FeatureMask != "A" || entry.Remark == nil || *entry.Remark != note {
			t.Fatal("unexpected entitlements")
		}
		logs, err := rt.Audit().ListAuditLogs(ctx, ListAuditLogsCommand{ResourceType: &resource, ResourceID: &entry.ID})
		requireSeatSuccess(t, err)
		if len(logs) != 1 || logs[0].Action != "create" || strings.Contains(string(logs[0].Data), key) || strings.Contains(string(logs[0].Data), note) {
			t.Fatal("missing or unsafe issuance audit")
		}
		var log map[string]any
		if err := json.Unmarshal(logs[0].Data, &log); err != nil || log["batch_create"] != (i == 1) {
			t.Fatal("wrong issuance audit flag")
		}
	}
}

func TestIssuanceProductCheckRollsBackWithBatch(t *testing.T) {
	rt, ctx := newManagementRuntime(t), t.Context()
	p, err := rt.Products().CreateProduct(ctx, CreateProductCommand{Name: "before"})
	requireSeatSuccess(t, err)
	db := rt.db()
	// A marker on the product query's own connection must disappear together
	// with the issued rows and the first audit if the second audit fails.
	checked := false
	requireSeatSuccess(t, db.Callback().Query().After("gorm:query").Register("test:mark_product_check", func(tx *gorm.DB) {
		if checked || tx.Statement.Table != "product" {
			return
		}
		checked = true
		tx.AddError(tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE product SET name = 'checked' WHERE id = ?", p.ID).Error)
	}))
	requireSeatSuccess(t, db.Exec(`CREATE TRIGGER reject_second_issue BEFORE INSERT ON audit_log
		WHEN NEW.resource_type = 'license' AND EXISTS (SELECT 1 FROM audit_log WHERE resource_type = 'license')
		BEGIN SELECT RAISE(ABORT, 'second audit unavailable'); END`).Error)

	batch, err := rt.Licenses().BatchCreateLicenses(ctx, BatchCreateLicenseCommand{
		ProductID: p.ID, ValidityHours: 24, Count: 2,
	})
	cause := errors.Unwrap(err)
	if !checked || batch != nil || cause == nil || !strings.Contains(cause.Error(), "second audit unavailable") {
		t.Fatalf("expected failure at second audit, checked=%v, err=%v", checked, err)
	}
	var product model.Product
	requireSeatSuccess(t, db.First(&product, p.ID).Error)
	rows, err := rt.Licenses().ListLicenses(ctx, ListLicensesCommand{})
	requireSeatSuccess(t, err)
	resource := "license"
	logs, err := rt.Audit().ListAuditLogs(ctx, ListAuditLogsCommand{ResourceType: &resource})
	requireSeatSuccess(t, err)
	if product.Name != "before" || len(rows) != 0 || len(logs) != 0 {
		t.Fatalf("partial issuance, product=%q licenses=%d audits=%d", product.Name, len(rows), len(logs))
	}
}

func TestIssuanceRejectsDeletedProduct(t *testing.T) {
	rt, ctx := newManagementRuntime(t), t.Context()
	p, err := rt.Products().CreateProduct(ctx, CreateProductCommand{Name: "deleted"})
	requireSeatSuccess(t, err)
	requireSeatSuccess(t, rt.Products().DeleteProduct(ctx, p.ID))
	_, err = rt.Licenses().CreateLicense(ctx, CreateLicenseCommand{ProductID: p.ID, ValidityHours: 24})
	assertAppErrorKind(t, err, ErrorKindNotFound)
	cmd := BatchCreateLicenseCommand{ProductID: p.ID, ValidityHours: 24}
	_, err = rt.Licenses().BatchCreateLicenses(ctx, cmd)
	assertAppErrorKind(t, err, ErrorKindBadRequest)
	cmd.Count = 2
	_, err = rt.Licenses().BatchCreateLicenses(ctx, cmd)
	assertAppErrorKind(t, err, ErrorKindNotFound)
}
