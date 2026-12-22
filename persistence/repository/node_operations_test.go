package repository

import (
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
)

func TestNodeTransitionProtectsBanAtWriteTime(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	store := Use(db.WithContext(ctx))
	node := model.Node{DeviceCode: "stale-restore", Status: entity.NodeStatusForcedOffline}
	if err := store.CreateNode(&node); err != nil {
		t.Fatal(err)
	}
	before := entity.Node{Status: node.Status}
	ban, _ := before.Transition(entity.BanNode)
	restore, _ := before.Transition(entity.RestoreNodeOnline)
	now := time.Now()
	// A ban can be requested from either status, but it must be based on the
	// status that was actually read in this transaction.
	staleBan, _ := (entity.Node{Status: entity.NodeStatusNormal}).Transition(entity.BanNode)
	if changed, err := store.ApplyNodeTransition(node.ID, staleBan, now, nil); err != nil || changed {
		t.Fatalf("stale ban changed=%t err=%v", changed, err)
	}
	if changed, err := store.ApplyNodeTransition(node.ID, ban, now, nil); err != nil || !changed {
		t.Fatalf("ban changed=%t err=%v", changed, err)
	}
	if changed, err := store.ApplyNodeTransition(node.ID, restore, now, nil); err != nil || changed {
		t.Fatalf("stale restore changed=%t err=%v", changed, err)
	}
	// Even a legacy row with a contradictory status must remain banned.
	if err := db.Model(&node).Update("status", entity.NodeStatusForcedOffline).Error; err != nil {
		t.Fatal(err)
	}
	if changed, err := store.ApplyNodeTransition(node.ID, restore, now, nil); err != nil || changed {
		t.Fatalf("restore with banned_at changed=%t err=%v", changed, err)
	}
}

func TestUnboundNodeCleanupRechecksBindings(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	store := Use(db.WithContext(ctx))
	node := model.Node{DeviceCode: "cleanup-race"}
	if err := store.CreateNode(&node); err != nil {
		t.Fatal(err)
	}
	ids, err := store.UnboundNodeIDs(10)
	if err != nil || len(ids) != 1 || ids[0] != node.ID {
		t.Fatalf("cleanup candidates=%v err=%v", ids, err)
	}
	binding := model.NodeLicenseBinding{NodeID: node.ID, LicenseID: 1, ProductID: 1, Status: int(entity.BindingStatusBound), IsBound: true}
	if err := store.InsertBinding(&binding); err != nil {
		t.Fatal(err)
	}
	if count, err := store.DeleteUnboundNodes(ids); err != nil || count != 0 {
		t.Fatalf("deleted %d nodes after enrollment, err=%v", count, err)
	}
	if err := db.Delete(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if count, err := store.DeleteUnboundNodes(ids); err != nil || count != 1 {
		t.Fatalf("deleted %d nodes after archival, err=%v", count, err)
	}
}

func TestRebindingClearsCredentialsAndPreservesLicenseSignOut(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	store := Use(db.WithContext(ctx))
	binding := model.NodeLicenseBinding{
		NodeID: 1, LicenseID: 2, ProductID: 3, Status: int(entity.BindingStatusBound), IsBound: true,
		LicenseForcedOffline: true, SeatEpoch: 3, SeatUntilNS: 100,
		DevicePublic: "old", DeviceSerial: "old", RecoveryHash: "old", RecoveryUntil: 100,
		SessionTokenHash: "old", SessionExpiresNS: 100, ControlTokenHash: "old",
	}
	if err := store.InsertBinding(&binding); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.UnbindLicense(binding.LicenseID, now); err != nil {
		t.Fatal(err)
	}
	unbound, err := store.NodeBinding(binding.NodeID, binding.LicenseID)
	if err != nil {
		t.Fatal(err)
	}
	if unbound.IsBound || unbound.Status != int(entity.BindingStatusUnbound) || unbound.UnboundAt == nil || unbound.SeatUntilNS != 0 ||
		unbound.DevicePublic != "" || unbound.DeviceSerial != "" || unbound.RecoveryHash != "" || unbound.RecoveryUntil != 0 ||
		unbound.SessionTokenHash != "" || unbound.SessionExpiresNS != 0 || unbound.ControlTokenHash != "" {
		t.Fatal("unbind did not clear all access credentials and release the seat")
	}
	if changed, err := store.RebindDevice(binding.ID, binding.ProductID, now); err != nil || !changed {
		t.Fatalf("rebind changed=%t err=%v", changed, err)
	}
	rebound, err := store.NodeBinding(binding.NodeID, binding.LicenseID)
	if err != nil {
		t.Fatal(err)
	}
	if !rebound.IsBound || rebound.Status != int(entity.BindingStatusBound) || rebound.UnboundAt != nil || !rebound.LicenseForcedOffline || rebound.SeatEpoch != binding.SeatEpoch+1 {
		t.Fatal("rebind did not preserve sign-out and advance the seat epoch")
	}
	if changed, err := store.RebindDevice(binding.ID, binding.ProductID, now); err != nil || changed {
		t.Fatalf("duplicate rebind changed=%t err=%v", changed, err)
	}
}
