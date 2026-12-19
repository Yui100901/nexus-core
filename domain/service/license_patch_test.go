package service

import (
	"testing"
)

func TestLicensePatchPreservesQuotas(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	patch := func(cmd UpdateLicenseCommand) error {
		cmd.ID = f.license.ID
		return f.licenseService.UpdateLicense(f.ctx, cmd)
	}
	mask, remark := "control", "new remark"
	for _, cmd := range []UpdateLicenseCommand{{FeatureMask: &mask}, {Remark: &remark}} {
		if err := patch(cmd); err != nil {
			t.Fatal(err)
		}
	}

	negative, zero := -1, 0
	for _, cmd := range []UpdateLicenseCommand{
		{}, {MaxNodes: &zero, MaxConcurrent: &negative}, {MaxNodes: &negative, MaxConcurrent: &zero},
		{Remark: &remark, ClearRemark: true},
	} {
		assertAppErrorKind(t, patch(cmd), ErrorKindBadRequest)
	}
	detail, err := f.licenseService.GetLicenseDataByID(f.ctx, f.license.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Remark == nil || *detail.Remark != remark || detail.FeatureMask != mask || detail.MaxNodes != 2 || detail.MaxConcurrent != 1 {
		t.Fatal("patch changed omitted columns or partially applied invalid values")
	}

	f.register(t, "a")
	f.register(t, "b")
	_, err = f.accessService.Register(f.ctx, AccessCommand{
		DeviceCode: "c", ProductID: f.product.ID, VersionCode: "1.0.0", LicenseKey: f.license.LicenseKey,
	})
	assertAppErrorKind(t, err, ErrorKindConflict)
	if err := f.beat("a"); err != nil {
		t.Fatal(err)
	}
	assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
	if err := patch(UpdateLicenseCommand{MaxNodes: &zero}); err != nil {
		t.Fatal(err)
	}
	f.register(t, "c")
	assertAppErrorKind(t, f.beat("b"), ErrorKindConflict)
	if err := patch(UpdateLicenseCommand{MaxConcurrent: &zero, ClearRemark: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.beat("b"); err != nil {
		t.Fatal(err)
	}
	detail, err = f.licenseService.GetLicenseDataByKey(f.ctx, f.license.LicenseKey)
	if err != nil || detail.Remark != nil || detail.MaxNodes != 0 || detail.MaxConcurrent != 0 || detail.FeatureMask != mask || detail.CurrentNodeCount != 3 {
		t.Fatalf("explicit changes or binding count incorrect: %v", err)
	}
}
