package service

import (
	"fmt"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
)

func cleanupForTest(t *testing.T, f *flowFixture) error {
	t.Helper()
	preview, err := f.licenseService.PreviewLicenseCleanup(f.ctx, LicenseCleanupOptions{AllProducts: true, IncludeRevoked: true, Cutoff: time.Now()})
	requireSeatSuccess(t, err)
	_, err = f.licenseService.CleanInvalidLicense(f.ctx, LicenseCleanupCommand{PreviewID: preview.PreviewID, Confirm: true})
	return err
}

func TestLicenseCleanupSelectionAndRetention(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	s := f.licenseService
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	before := cutoff.Add(-time.Nanosecond).In(time.FixedZone("east", 8*3600))
	after := cutoff.Add(time.Nanosecond).In(time.FixedZone("west", -12*3600))
	create := func(key string, product uint, status entity.LicenseStatus, stamp time.Time) uint {
		row := model.License{ProductID: product, LicenseKey: key, Status: int(status), ExpiredAt: &stamp}
		row.UpdatedAt = stamp
		requireSeatSuccess(t, f.db.Create(&row).Error)
		return row.ID
	}
	product := f.product.ID
	old := create("a", product, entity.StatusActive, before)
	revoked := create("b", product, entity.StatusRevoked, before)
	create("c", product, entity.StatusExpired, cutoff)
	create("d", product, entity.StatusRevoked, cutoff)
	create("e", product, entity.StatusInactive, before)
	create("f", product, entity.StatusExpired, after)
	create("g", product+1, entity.StatusActive, before)
	o := LicenseCleanupOptions{ProductID: product, Cutoff: cutoff}
	p, err := s.PreviewLicenseCleanup(f.ctx, o)
	requireSeatSuccess(t, err)
	if p.Expired != 1 || p.Revoked != 0 || p.Deferred != 0 {
		t.Fatalf("unexpected default scope %+v", p)
	}
	o.IncludeRevoked = true
	p, err = s.PreviewLicenseCleanup(f.ctx, o)
	requireSeatSuccess(t, err)
	if p.Expired != 1 || p.Revoked != 1 {
		t.Fatalf("unexpected opt-in scope %+v", p)
	}
	create("late", product, entity.StatusExpired, before)
	cmd := LicenseCleanupCommand{PreviewID: p.PreviewID, Confirm: true}
	_, err = s.CleanInvalidLicense(WithAuditOperator(f.ctx, "other"), cmd)
	assertAppErrorKind(t, err, ErrorKindConflict)
	result, err := s.CleanInvalidLicense(f.ctx, cmd)
	requireSeatSuccess(t, err)
	if *result != (LicenseCleanupResult{Processed: 2}) {
		t.Fatalf("unexpected result %+v", result)
	}
	var ids []uint
	requireSeatSuccess(t, f.db.Unscoped().Model(&model.License{}).Where("deleted_at IS NOT NULL").Order("id").Pluck("id", &ids).Error)
	if len(ids) != 2 || ids[0] != old || ids[1] != revoked {
		t.Fatalf("wrong archived IDs %v", ids)
	}
	result, err = s.CleanInvalidLicense(f.ctx, cmd)
	requireSeatSuccess(t, err)
	if *result != (LicenseCleanupResult{Skipped: 2}) {
		t.Fatalf("replay changed scope %+v", result)
	}
	requireSeatSuccess(t, f.db.Model(&model.LicenseCleanupPreview{}).Where("id=?", p.PreviewID).Update("expires_at", cutoff).Error)
	_, err = s.CleanInvalidLicense(f.ctx, cmd)
	assertAppErrorKind(t, err, ErrorKindConflict)
}

func TestLicenseCleanupConcurrentRenewal(t *testing.T) {
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			testLicenseCleanupConcurrentRenewal(t, mode)
		})
	}
}

func testLicenseCleanupConcurrentRenewal(t *testing.T, mode string) {
	for _, renewalFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "renewal commits first", false: "archive commits first"}[renewalFirst], func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			f.register(t, "node")
			requireSeatSuccess(t, f.beat("node"))
			requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", time.Now().Add(-time.Hour)).Error)
			s := f.licenseService
			renew := func() error {
				return s.RenewLicense(f.ctx, RenewLicenseCommand{ID: f.license.ID, ExtraHours: 24, OperationID: "order"})
			}
			var result *LicenseCleanupResult
			archive := func() error {
				p, err := s.PreviewLicenseCleanup(f.ctx, LicenseCleanupOptions{AllProducts: true, Cutoff: time.Now()})
				if err != nil {
					return err
				}
				result, err = s.CleanInvalidLicense(f.ctx, LicenseCleanupCommand{Confirm: true, PreviewID: p.PreviewID})
				return err
			}
			var events int64
			if renewalFirst {
				requireSeatSuccess(t, interleaveLicenseRead(t, f, archive, renew))
				if *result != (LicenseCleanupResult{Skipped: 1}) {
					t.Fatalf("archived renewal %+v", result)
				}
				requireSeatSuccess(t, f.beat("node"))
				if mode == "database" {
					f.checkSharedSeat(t, "node")
				} else {
					f.checkSeats(t, 1)
				}
			} else {
				assertAppErrorKind(t, interleaveLicenseRead(t, f, renew, archive), ErrorKindNotFound)
				if *result != (LicenseCleanupResult{Processed: 1}) {
					t.Fatalf("archive lost %+v", result)
				}
				if mode == "database" {
					f.checkSharedSeat(t, "")
				} else {
					f.checkSeats(t, 0)
				}
			}
			requireSeatSuccess(t, f.db.Model(&model.LicenseRenewal{}).Count(&events).Error)
			if (events == 1) != renewalFirst {
				t.Fatal("inconsistent renewal history")
			}
		})
	}
}

func TestLicenseCleanupSkipsRestoredEvenWhenExpired(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "node")
	requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", time.Now().Add(-time.Hour)).Error)
	s := f.licenseService
	requireSeatSuccess(t, s.RevokeLicense(f.ctx, f.license.ID))
	p, err := s.PreviewLicenseCleanup(f.ctx, LicenseCleanupOptions{AllProducts: true, IncludeRevoked: true, Cutoff: time.Now()})
	requireSeatSuccess(t, err)
	if p.Revoked != 1 {
		t.Fatal("revoked item missing")
	}
	_, err = s.RestoreLicense(f.ctx, RestoreLicenseCommand{ID: f.license.ID})
	requireSeatSuccess(t, err)
	result, err := s.CleanInvalidLicense(f.ctx, LicenseCleanupCommand{Confirm: true, PreviewID: p.PreviewID})
	requireSeatSuccess(t, err)
	if *result != (LicenseCleanupResult{Skipped: 1}) {
		t.Fatalf("did not skip restored license %+v", result)
	}
	requireSeatSuccess(t, s.RenewLicense(f.ctx, RenewLicenseCommand{ID: f.license.ID, ExtraHours: 4}))
	requireSeatSuccess(t, f.beat("node"))
}

func TestLicenseCleanupReissueDoesNotReuseDeviceOrCommands(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	f := newFlowFixture(t, 1, 1, 24)
	old := f.register(t, "device")
	first, err := AuthenticateNode(f.ctx, old.NodeToken)
	requireSeatSuccess(t, err)
	command := &model.ControlCommand{BindingID: nodeFromContext(first).bindingID, NodeID: old.NodeID, Status: ControlCommandStatusSent}
	requireSeatSuccess(t, f.licenseService.RevokeLicense(f.ctx, f.license.ID))
	requireSeatSuccess(t, cleanupForTest(t, f))
	_, err = AuthenticateNode(f.ctx, old.NodeToken)
	assertAppErrorKind(t, err, ErrorKindForbidden)
	f.license, err = f.licenseService.CreateLicense(f.ctx, CreateLicenseCommand{ProductID: f.product.ID, ValidityHours: 24})
	requireSeatSuccess(t, err)
	replacement := f.register(t, "device")
	if replacement.NodeID != old.NodeID || replacement.NodeToken == old.NodeToken {
		t.Fatal("expected same device and a new credential")
	}
	current, err := AuthenticateNode(f.ctx, replacement.NodeToken)
	requireSeatSuccess(t, err)
	if nodeFromContext(current).bindingID == command.BindingID {
		t.Fatal("new key reused the old binding")
	}
	assertAppErrorKind(t, NewControlService().authorizeControlResponse(current, command), ErrorKindForbidden)
}

func TestLicenseCleanupBoundedBatch(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	past := time.Now().Add(-time.Hour)
	records := make([]model.License, cleanupBatchSize+1)
	for i := range records {
		records[i] = model.License{ProductID: f.product.ID, LicenseKey: fmt.Sprintf("expired-%d", i), Status: int(entity.StatusActive), ExpiredAt: &past}
	}
	requireSeatSuccess(t, f.db.CreateInBatches(&records, 25).Error)
	p, err := f.licenseService.PreviewLicenseCleanup(f.ctx, LicenseCleanupOptions{AllProducts: true, Cutoff: time.Now()})
	requireSeatSuccess(t, err)
	if p.Expired != cleanupBatchSize || p.Deferred != 1 {
		t.Fatalf("unexpected batch %+v", p)
	}
	res, err := f.licenseService.CleanInvalidLicense(f.ctx, LicenseCleanupCommand{PreviewID: p.PreviewID, Confirm: true})
	requireSeatSuccess(t, err)
	if res.Processed != cleanupBatchSize {
		t.Fatalf("unexpected result %+v", res)
	}
	var left []model.License
	requireSeatSuccess(t, f.db.Where("status = ?", entity.StatusActive).Find(&left).Error)
	if len(left) != 1 || left[0].ID != records[cleanupBatchSize].ID {
		t.Fatal("batch exceeded preview")
	}
}

func TestLicenseCleanupInvalidatesDatabaseLease(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "database")
	f := newFlowFixture(t, 2, 1, 24)
	a := f.register(t, "archive-shared")
	requireSeatSuccess(t, f.beat("archive-shared"))
	var binding model.NodeLicenseBinding
	requireSeatSuccess(t, f.db.Where("license_id = ? AND node_id = ?", f.license.ID, a.NodeID).First(&binding).Error)
	if binding.SeatUntilNS == 0 {
		t.Fatal("missing shared lease")
	}
	requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("expired_at", time.Now().Add(-time.Hour)).Error)
	requireSeatSuccess(t, cleanupForTest(t, f))
	var archived model.NodeLicenseBinding
	requireSeatSuccess(t, f.db.Unscoped().First(&archived, binding.ID).Error)
	if !archived.DeletedAt.Valid || archived.SeatUntilNS != 0 || archived.SeatEpoch <= binding.SeatEpoch {
		t.Fatal("archived binding retained its previous seat")
	}
}
