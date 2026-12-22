package service

import (
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
)

func (f *flowFixture) setProductStatus(t *testing.T, state entity.ProductStatus) {
	t.Helper()
	status := int(state)
	if _, err := f.productService.UpdateProduct(f.ctx, UpdateProductCommand{ID: f.product.ID, Status: &status}); err != nil {
		t.Fatal(err)
	}
}

func TestProductSuspensionScopesSeatsAndRemoteControl(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	f := newFlowFixture(t, 1, 1, 24)
	first := f.register(t, "shared-device")
	nodeCtx, err := AuthenticateNode(f.ctx, first.NodeToken)
	if err != nil {
		t.Fatal(err)
	}
	control := func() error {
		return NewControlService().authorizeNode(nodeCtx, nodeFromContext(nodeCtx), first.NodeID, &model.ControlService{ProductID: &f.product.ID, Identifier: "check"})
	}
	second, err := f.productService.CreateProduct(f.ctx, CreateProductCommand{Name: "other-product"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.productService.CreateProductVersion(f.ctx, CreateProductVersionCommand{ProductID: second.ID, VersionCode: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	other, err := f.licenseService.CreateLicense(f.ctx, CreateLicenseCommand{ProductID: second.ID, ValidityHours: 24, MaxNodes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.accessService.Register(f.ctx, AccessCommand{DeviceCode: "shared-device", ProductID: second.ID, VersionCode: "1.0.0", LicenseKey: other.LicenseKey}); err != nil {
		t.Fatal(err)
	}
	beat := func(productID uint, key string) {
		t.Helper()
		if _, err := f.accessService.Heartbeat(f.ctx, "shared-device", productID, "1.0.0", key); err != nil {
			t.Fatal(err)
		}
	}
	beat(second.ID, other.LicenseKey)
	for _, state := range []entity.ProductStatus{entity.ProductStatusDisabled, entity.ProductStatusDeprecated} {
		beat(f.product.ID, f.license.LicenseKey)
		if err := control(); err != nil {
			t.Fatal(err)
		}
		f.setProductStatus(t, state)
		if monitor.GlobalStat.CountByProduct(f.product.ID) != 0 || monitor.GlobalStat.CountByProduct(second.ID) != 1 {
			t.Fatal("seat release must affect only the suspended product")
		}
		assertAppErrorKind(t, control(), ErrorKindForbidden)
		beat(second.ID, other.LicenseKey)
		f.setProductStatus(t, entity.ProductStatusEnabled)
		if monitor.GlobalStat.CountByProduct(f.product.ID) != 0 {
			t.Fatal("reenable should not recreate a seat")
		}
		beat(f.product.ID, f.license.LicenseKey)
		if err := control(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProductRestorationPreservesIndependentRestrictions(t *testing.T) {
	for _, restriction := range []string{"revoked", "expired", "banned", "minimum", "capacity"} {
		t.Run(restriction, func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			known := f.register(t, "known")
			f.setProductStatus(t, entity.ProductStatusDisabled)
			var err error
			device := "known"
			switch restriction {
			case "revoked":
				err = f.licenseService.RevokeLicense(f.ctx, f.license.ID)
			case "expired":
				err = f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", time.Now().Add(-time.Hour)).Error
			case "banned":
				err = f.nodeService.BanNode(f.ctx, UpdateNodeStatusCommand{NodeID: known.NodeID})
			case "minimum":
				v, e := f.productService.CreateProductVersion(f.ctx, CreateProductVersionCommand{ProductID: f.product.ID, VersionCode: "2.0.0"})
				if e != nil {
					t.Fatal(e)
				}
				err = f.productService.SetMinSupportedVersion(f.ctx, UpdateMinVersionCommand{ProductID: f.product.ID, VersionID: v.ID})
			case "capacity":
				device = "other-device"
			}
			if err != nil {
				t.Fatal(err)
			}
			f.setProductStatus(t, entity.ProductStatusEnabled)
			if _, err := f.accessService.Register(f.ctx, AccessCommand{DeviceCode: device, LicenseKey: f.license.LicenseKey, ProductID: f.product.ID, VersionCode: "1.0.0"}); err == nil {
				t.Fatal("registration bypassed restriction")
			}
			if _, err := f.accessService.Heartbeat(f.ctx, device, f.product.ID, "1.0.0", f.license.LicenseKey); err == nil {
				t.Fatal("heartbeat bypassed restriction")
			}
		})
	}
}

func TestFailedProductStatusAuditRollsBackAndKeepsSeat(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "audit-node")
	if _, err := f.accessService.Heartbeat(f.ctx, "audit-node", f.product.ID, "1.0.0", f.license.LicenseKey); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Migrator().DropTable(&model.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	status := int(entity.ProductStatusDisabled)
	if _, err := f.productService.UpdateProduct(f.ctx, UpdateProductCommand{ID: f.product.ID, Status: &status}); err == nil {
		t.Fatal("expected audit failure")
	}
	p, err := f.productService.GetProductDataByID(f.ctx, f.product.ID)
	if err != nil || p.Status != int(entity.ProductStatusEnabled) || monitor.GlobalStat.CountByProduct(f.product.ID) != 1 {
		t.Fatal("failed transaction changed product availability")
	}
}
