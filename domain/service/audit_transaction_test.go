package service

import (
	"context"
	"encoding/json"
	"testing"

	"gorm.io/gorm"
	"nexus-core/persistence/model"
)

func TestAuditRollbackDuringCancellationAndRetry(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	stopped := false
	requireSeatSuccess(t, f.db.Callback().Create().Before("gorm:create").Register("test:cancel_issue", func(tx *gorm.DB) {
		if !stopped && tx.Statement.Table == "audit_log" {
			stopped = true
			cancel()
		}
	}))
	cmd := CreateLicenseCommand{ProductID: f.product.ID, ValidityHours: 24}
	if issued, err := f.licenseService.CreateLicense(ctx, cmd); err == nil || issued != nil || !stopped {
		t.Fatal("issue survived canceled audit")
	}
	row, err := f.licenseService.CreateLicense(f.ctx, cmd)
	requireSeatSuccess(t, err)
	var count int64
	requireSeatSuccess(t, f.db.Unscoped().Model(&model.License{}).Count(&count).Error)
	if count != 2 || row.LicenseKey == "" {
		t.Fatal("canceled issue left partial data or retry failed")
	}
	if err := recordAuditLog(f.ctx, f.db, "license", row.ID, "invalid", make(chan int)); err == nil {
		t.Fatal("invalid audit payload silently accepted")
	}
}

func TestAuditRollbackNodeAndProduct(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	cmd := UpdateNodeStatusCommand{NodeID: f.register(t, "node").NodeID}
	ns := f.nodeService
	ps := f.productService
	version, err := ps.CreateProductVersion(f.ctx, CreateProductVersionCommand{ProductID: f.product.ID, VersionCode: "2.0", Method: ReleaseImmediate})
	requireSeatSuccess(t, err)
	product, err := ps.CreateProduct(f.ctx, CreateProductCommand{Name: "deletable"})
	requireSeatSuccess(t, err)
	inject := func() {
		requireSeatSuccess(t, f.db.Exec("CREATE TRIGGER reject_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'unavailable'); END").Error)
	}
	clear := func() { requireSeatSuccess(t, f.db.Exec("DROP TRIGGER reject_audit").Error) }
	requireSeatSuccess(t, ns.BanNode(f.ctx, cmd))
	inject()
	if ns.UnbanNode(f.ctx, cmd) == nil || ps.DeleteProduct(f.ctx, product.ID) == nil ||
		ps.DeprecateVersion(f.ctx, DeprecateVersionCommand{ProductID: f.product.ID, VersionID: version.ID}) == nil ||
		ps.DeleteProductVersion(f.ctx, DeleteProductVersionCommand{ProductID: f.product.ID, VersionID: version.ID}) == nil {
		t.Fatal("unaudited mutation succeeded")
	}
	clear()
	requireSeatSuccess(t, ns.UnbanNode(f.ctx, cmd))
	requireSeatSuccess(t, ps.DeleteProduct(f.ctx, product.ID))
	requireSeatSuccess(t, ps.SetMinSupportedVersion(f.ctx, UpdateMinVersionCommand{ProductID: f.product.ID, VersionID: version.ID}))
	var event model.AuditLog
	requireSeatSuccess(t, f.db.Where("action='set_min_version'").First(&event).Error)
	var data map[string]uint
	requireSeatSuccess(t, json.Unmarshal(event.Data, &data))
	if data["previous_version_id"] == 0 || data["version_id"] != version.ID || data["previous_version_id"] == version.ID {
		t.Fatal("incorrect minimum version audit")
	}
	requireSeatSuccess(t, ns.ForceOfflineNode(f.ctx, cmd))
	inject()
	if ns.RestoreOnlineNode(f.ctx, cmd) == nil {
		t.Fatal("unaudited restore succeeded")
	}
	clear()
	requireSeatSuccess(t, ns.RestoreOnlineNode(f.ctx, cmd))
}

func TestAuditCleanupFailureKeepsBindings(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	f.register(t, "node")
	requireSeatSuccess(t, f.licenseService.RevokeLicense(f.ctx, f.license.ID))
	requireSeatSuccess(t, f.db.Exec("CREATE TRIGGER reject_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'unavailable'); END").Error)
	if err := f.licenseService.CleanInvalidLicense(f.ctx); err == nil {
		t.Fatal("unaudited cleanup succeeded")
	}
	var count int64
	requireSeatSuccess(t, f.db.Model(&model.NodeLicenseBinding{}).Where("license_id=?", f.license.ID).Count(&count).Error)
	if count != 1 {
		t.Fatal("failed cleanup removed binding")
	}
	requireSeatSuccess(t, f.db.Exec("DROP TRIGGER reject_audit").Error)
	_, err := f.licenseService.RestoreLicense(f.ctx, RestoreLicenseCommand{ID: f.license.ID})
	requireSeatSuccess(t, err)
	requireSeatSuccess(t, f.beat("node"))
}
