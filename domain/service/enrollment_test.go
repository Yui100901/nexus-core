package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func (f *flowFixture) enroll(code string) (*RegisterResult, error) {
	return f.accessService.Register(f.ctx, AccessCommand{
		DeviceCode: code, LicenseKey: f.license.LicenseKey, ProductID: f.product.ID, VersionCode: "1.0.0",
	})
}

func (f *flowFixture) checkBindingCount(t *testing.T, want int) {
	t.Helper()
	var stored model.License
	var active int64
	requireSeatSuccess(t, f.db.First(&stored, f.license.ID).Error)
	requireSeatSuccess(t, f.db.Model(&model.NodeLicenseBinding{}).
		Where("license_id = ? AND status = ?", f.license.ID, entity.BindingStatusBound).Count(&active).Error)
	if stored.CurrentNodeCount != want || int(active) != want {
		t.Fatalf("cached count = %d, live bindings = %d, want %d", stored.CurrentNodeCount, active, want)
	}
}

func (f *flowFixture) simultaneousRegistration(t *testing.T, code string) uint {
	t.Helper()
	db, err := f.db.DB()
	requireSeatSuccess(t, err)
	db.SetMaxOpenConns(4)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var results [4]*RegisterResult
	var errs [4]error
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = f.enroll(code)
		}()
	}
	close(start)
	wg.Wait()
	changes := 0
	for i, result := range results {
		requireSeatSuccess(t, errs[i])
		if result.NodeID != results[0].NodeID {
			t.Fatal("simultaneous registration created multiple nodes")
		}
		if result.BindingEstablished {
			changes++
		}
	}
	if changes != 1 {
		t.Fatalf("established %d bindings instead of one", changes)
	}
	return results[0].NodeID
}

func TestEnrollmentClearAndRebind(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	f := newFlowFixture(t, 2, 2, 24)
	a := f.register(t, "a")
	f.register(t, "b")
	requireSeatSuccess(t, f.beat("a"))
	requireSeatSuccess(t, f.beat("b"))
	for range 2 {
		requireSeatSuccess(t, f.licenseService.RemoveBindings(f.ctx, f.license.ID))
		f.checkSeats(t, 0)
		f.checkBindingCount(t, 0)
	}
	if _, err := AuthenticateNode(f.ctx, a.NodeToken); err == nil {
		t.Fatal("cleared binding accepted its credential")
	}
	if got := f.simultaneousRegistration(t, "a"); got != a.NodeID {
		t.Fatal("unbinding should preserve the node")
	}
	f.checkBindingCount(t, 1)
	requireSeatSuccess(t, f.beat("a"))
	f.register(t, "c")
	_, err := f.enroll("b")
	assertAppErrorKind(t, err, ErrorKindConflict)
	f.checkBindingCount(t, 2)
	f.checkSeats(t, 1)
}

func TestEnrollmentLegacyDeletedBinding(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	f := newFlowFixture(t, 1, 1, 24)
	a := f.register(t, "a")
	var old model.NodeLicenseBinding
	requireSeatSuccess(t, f.db.Where("node_id = ?", a.NodeID).First(&old).Error)
	capability := model.NodeServiceCapability{NodeID: a.NodeID, BindingID: old.ID, ServiceIdentifier: "test", Protocol: "mqtt"}
	cmd := model.ControlCommand{NodeID: a.NodeID, BindingID: old.ID, ServiceIdentifier: "test", Status: ControlCommandStatusSent}
	requireSeatSuccess(t, f.db.Create(&capability).Error)
	requireSeatSuccess(t, f.db.Create(&cmd).Error)
	// Simulate a legacy tombstone with its old bound status and stale count.
	requireSeatSuccess(t, f.db.Delete(&old).Error)
	rebound := f.register(t, "a")
	if rebound.NodeToken == "" || rebound.NodeToken == a.NodeToken {
		t.Fatal("expected a new control credential")
	}
	if _, err := AuthenticateNode(f.ctx, a.NodeToken); err == nil {
		t.Fatal("previous token survived re-enrollment")
	}
	var restored model.NodeLicenseBinding
	requireSeatSuccess(t, f.db.First(&restored, old.ID).Error)
	if !restored.IsBound || restored.UnboundAt != nil {
		t.Fatal("legacy binding was not restored")
	}
	requireSeatSuccess(t, f.db.First(&capability, capability.ID).Error)
	requireSeatSuccess(t, f.db.First(&cmd, cmd.ID).Error)
	if capability.Status != NodeCapabilityStatusDisabled || cmd.BindingID != 0 {
		t.Fatal("re-enrollment inherited a control endpoint or command")
	}
	f.checkBindingCount(t, 1)
	requireSeatSuccess(t, f.beat("a"))
}

func TestEnrollmentDeleteAndRegister(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	f := newFlowFixture(t, 2, 2, 24)
	a := f.register(t, "a")
	f.register(t, "b")
	requireSeatSuccess(t, f.beat("a"))
	requireSeatSuccess(t, f.beat("b"))
	other, err := f.licenseService.CreateLicense(f.ctx, CreateLicenseCommand{ProductID: f.product.ID, ValidityHours: 24, MaxNodes: 1})
	requireSeatSuccess(t, err)
	_, err = f.accessService.Register(f.ctx, AccessCommand{DeviceCode: "a", ProductID: f.product.ID, VersionCode: "1.0.0", LicenseKey: other.LicenseKey})
	requireSeatSuccess(t, err)
	requireSeatSuccess(t, f.nodeService.DeleteNode(f.ctx, a.NodeID))
	f.checkSeats(t, 1)
	f.checkBindingCount(t, 1)
	newID := f.simultaneousRegistration(t, "a")
	if newID == a.NodeID {
		t.Fatal("reused deleted node ID")
	}
	if _, err := AuthenticateNode(f.ctx, a.NodeToken); err == nil {
		t.Fatal("deleted device credential is still valid")
	}
	if _, err := f.accessService.Heartbeat(f.ctx, "a", f.product.ID, "1.0.0", other.LicenseKey); err == nil {
		t.Fatal("inherited a historical binding")
	}
	var audit model.AuditLog
	requireSeatSuccess(t, f.db.Where("resource_id = ? AND action = ?", a.NodeID, "device_code_reused").First(&audit).Error)
	var archive struct {
		NewNodeID uint `json:"new_node_id"`
	}
	requireSeatSuccess(t, json.Unmarshal(audit.Data, &archive))
	if archive.NewNodeID != newID {
		t.Fatal("audit does not link the two identities")
	}
	requireSeatSuccess(t, f.beat("a"))
	requireSeatSuccess(t, f.beat("b"))
	f.checkBindingCount(t, 2)
	f.checkSeats(t, 2)
}

func TestEnrollmentCleanupOnlyUnbound(t *testing.T) {
	f := newFlowFixture(t, 3, 3, 24)
	clean := func(want int64) {
		t.Helper()
		got, err := f.nodeService.CleanUnboundNodeCount(f.ctx)
		requireSeatSuccess(t, err)
		var audit model.AuditLog
		requireSeatSuccess(t, f.db.Where("action = ?", "clean_unbound").Last(&audit).Error)
		var data struct {
			Deleted *int64 `json:"deleted"`
		}
		requireSeatSuccess(t, json.Unmarshal(audit.Data, &data))
		if got != want || data.Deleted == nil || *data.Deleted != want {
			t.Fatalf("cleaned %d, audit %s, want %d", got, audit.Data, want)
		}
	}
	clean(0)
	unbound := make([]model.Node, 401)
	for i := range unbound {
		unbound[i].DeviceCode = fmt.Sprintf("never-%d", i)
	}
	requireSeatSuccess(t, f.db.CreateInBatches(unbound, 40).Error)
	clean(401)
	clean(0)
	a := f.register(t, "a")
	b := f.register(t, "b")
	f.register(t, "keep")
	requireSeatSuccess(t, f.nodeService.UnbindByID(f.ctx, UnbindCommand{NodeID: a.NodeID, LicenseID: f.license.ID}))
	requireSeatSuccess(t, f.db.Where("node_id = ?", b.NodeID).Delete(&model.NodeLicenseBinding{}).Error)
	requireSeatSuccess(t, f.db.Model(&model.License{}).Where("id = ?", f.license.ID).Update("current_node_count", 1).Error)
	requireSeatSuccess(t, f.beat("keep"))
	clean(2)
	clean(0)
	f.checkSeats(t, 1)
	requireSeatSuccess(t, f.beat("keep"))
	if f.register(t, "a").NodeID == a.NodeID || f.register(t, "b").NodeID == b.NodeID {
		t.Fatal("cleanup revived an old node")
	}
	f.checkBindingCount(t, 3)
	if !errors.Is(f.db.Delete(&model.Node{}).Error, gorm.ErrMissingWhereClause) {
		t.Fatal("global delete protection was disabled")
	}
}

func TestEnrollmentCleanupConcurrentWithBinding(t *testing.T) {
	f := newFlowFixture(t, 3, 3, 24)
	f.register(t, "seed")
	for _, code := range []string{"a", "b"} {
		_, err := f.nodeService.CreateNode(f.ctx, CreateNodeCommand{DeviceCode: code})
		requireSeatSuccess(t, err)
	}
	b, err := f.nodeService.GetByDeviceCode(f.ctx, "b")
	requireSeatSuccess(t, err)
	db, err := f.db.DB()
	requireSeatSuccess(t, err)
	db.SetMaxOpenConns(4)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(3)
	var cleanup, registration, binding error
	go func() {
		defer wg.Done()
		<-start
		cleanup = f.nodeService.CleanUnboundNode(f.ctx)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, registration = f.enroll("a")
	}()
	go func() {
		defer wg.Done()
		<-start
		binding = f.nodeService.AddBinding(f.ctx, AddBindingCommand{NodeID: b.ID, LicenseID: f.license.ID})
	}()
	close(start)
	wg.Wait()
	requireSeatSuccess(t, cleanup)
	requireSeatSuccess(t, registration)
	requireSeatSuccess(t, f.beat("a"))
	if binding != nil {
		assertAppErrorKind(t, binding, ErrorKindNotFound)
		f.checkBindingCount(t, 2)
	} else {
		requireSeatSuccess(t, f.beat("b"))
		f.checkBindingCount(t, 3)
	}
}

func TestEnrollmentAuditRollback(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	a := f.register(t, "a")
	requireSeatSuccess(t, f.beat("a"))
	failAction := ""
	requireSeatSuccess(t, f.db.Callback().Create().Before("gorm:create").Register("test:enrollment_audit", func(tx *gorm.DB) {
		if audit, ok := tx.Statement.Dest.(*model.AuditLog); ok && audit.Action == failAction {
			tx.AddError(errors.New("audit unavailable"))
		}
	}))
	failAction = "remove_bindings"
	if f.licenseService.RemoveBindings(f.ctx, f.license.ID) == nil {
		t.Fatal("clear committed without audit")
	}
	failAction = "delete"
	if f.nodeService.DeleteNode(f.ctx, a.NodeID) == nil {
		t.Fatal("delete committed without audit")
	}
	f.checkBindingCount(t, 1)
	f.checkSeats(t, 1)
	requireSeatSuccess(t, f.nodeService.UnbindByID(f.ctx, UnbindCommand{NodeID: a.NodeID, LicenseID: f.license.ID}))
	failAction = "clean_unbound"
	if n, err := f.nodeService.CleanUnboundNodeCount(f.ctx); err == nil || n != 0 {
		t.Fatal("failed cleanup reported committed changes")
	}
	_, err := f.nodeService.GetNodeDataByID(f.ctx, a.NodeID)
	requireSeatSuccess(t, err)
	failAction = "register"
	if _, err := f.enroll("a"); err == nil {
		t.Fatal("rebind committed without audit")
	}
	f.checkBindingCount(t, 0)
	requireSeatSuccess(t, f.nodeService.CleanUnboundNode(f.ctx))
	if _, err := f.enroll("a"); err == nil {
		t.Fatal("new enrollment committed without audit")
	}
	f.checkBindingCount(t, 0)
	var historical model.Node
	requireSeatSuccess(t, f.db.Unscoped().Where("device_code = ?", "a").First(&historical).Error)
	if !historical.DeletedAt.Valid || historical.ID != a.NodeID {
		t.Fatal("failed re-registration changed archived identity")
	}
	failAction = ""
	f.register(t, "a")
	f.checkBindingCount(t, 1)
}
