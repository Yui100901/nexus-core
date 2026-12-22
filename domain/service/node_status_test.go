package service

import (
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"
)

func TestNodeStatusTransitions(t *testing.T) {
	f := newFlowFixture(t, 1, 0, 24)
	reg := f.register(t, "status")
	reason := "  policy  "
	cmd := UpdateNodeStatusCommand{NodeID: reg.NodeID, Reason: &reason}
	node := func() model.Node {
		t.Helper()
		var n model.Node
		if err := f.db.First(&n, cmd.NodeID).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	auditCount := func() int64 {
		t.Helper()
		var count int64
		if err := f.db.Model(&model.AuditLog{}).Where("resource_type = ? AND resource_id = ?", "node", cmd.NodeID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	ns := f.nodeService
	assertAppErrorKind(t, ns.UnbanNode(f.ctx, cmd), ErrorKindConflict)
	assertAppErrorKind(t, ns.RestoreOnlineNode(f.ctx, cmd), ErrorKindConflict)
	if err := ns.ForceOfflineNode(f.ctx, cmd); err != nil {
		t.Fatal(err)
	}
	forced := node()
	if forced.Status != entity.NodeStatusForcedOffline || forced.ForcedOfflineAt == nil || forced.ForcedOfflineReason == nil || *forced.ForcedOfflineReason != "policy" {
		t.Fatalf("wrong force-offline metadata: %#v", forced)
	}
	assertAppErrorKind(t, ns.UnbanNode(f.ctx, cmd), ErrorKindConflict)
	assertAppErrorKind(t, ns.ForceOfflineNode(f.ctx, cmd), ErrorKindConflict)
	if err := ns.BanNode(f.ctx, cmd); err != nil {
		t.Fatal(err)
	}
	banned := node()
	if banned.Status != entity.NodeStatusBanned || banned.BannedAt == nil || banned.BanReason == nil || *banned.BanReason != "policy" || banned.ForcedOfflineAt != nil || banned.ForcedOfflineReason != nil {
		t.Fatalf("wrong ban metadata: %#v", banned)
	}
	before := auditCount()
	reason = "other"
	assertAppErrorKind(t, ns.ForceOfflineNode(f.ctx, cmd), ErrorKindConflict)
	assertAppErrorKind(t, ns.RestoreOnlineNode(f.ctx, cmd), ErrorKindConflict)
	assertAppErrorKind(t, ns.BanNode(f.ctx, cmd), ErrorKindConflict)
	for _, action := range []string{"register_restore_online", "auto_bind_restore_online"} {
		assertAppErrorKind(t, ns.rt.restoreNodeOnline(f.ctx, f.db, cmd.NodeID, nil, action), ErrorKindConflict)
	}
	after := node()
	if after.Status != entity.NodeStatusBanned || after.BannedAt == nil || !after.BannedAt.Equal(*banned.BannedAt) || after.BanReason == nil || *after.BanReason != "policy" || !after.UpdatedAt.Equal(banned.UpdatedAt) {
		t.Fatalf("ban changed on rejected request: %#v", after)
	}
	if count := auditCount(); count != before {
		t.Fatalf("rejected transition created %d audit rows", count-before)
	}
	if err := ns.UnbanNode(f.ctx, cmd); err != nil {
		t.Fatal(err)
	}
	active := node()
	if active.Status != entity.NodeStatusNormal || active.BanReason != nil || active.BannedAt != nil {
		t.Fatalf("bad unban result: %#v", active)
	}
	if err := ns.ForceOfflineNode(f.ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if err := ns.RestoreOnlineNode(f.ctx, cmd); err != nil {
		t.Fatal(err)
	}
	active = node()
	if active.Status != entity.NodeStatusNormal || active.ForcedOfflineAt != nil || active.ForcedOfflineReason != nil {
		t.Fatalf("bad restore result: %#v", active)
	}
}

func TestConcurrentRestoreCannotUndoBan(t *testing.T) {
	f := newFlowFixture(t, 1, 0, 24)
	cmd := UpdateNodeStatusCommand{NodeID: f.register(t, "racing-node").NodeID}
	ns := f.nodeService
	for i := 0; i < 10; i++ {
		if err := ns.ForceOfflineNode(f.ctx, cmd); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		ban, restore := make(chan error, 1), make(chan error, 1)
		go func() { <-start; ban <- ns.BanNode(f.ctx, cmd) }()
		go func() { <-start; restore <- ns.RestoreOnlineNode(f.ctx, cmd) }()
		close(start)
		banErr, restoreErr := <-ban, <-restore
		if banErr != nil {
			t.Fatal(banErr)
		}
		if restoreErr != nil {
			assertAppErrorKind(t, restoreErr, ErrorKindConflict)
		}
		n, err := ns.GetNodeDataByID(f.ctx, cmd.NodeID)
		if err != nil || n.Status != entity.NodeStatusBanned {
			t.Fatalf("lost ban: %#v, err=%v", n, err)
		}
		if err := ns.UnbanNode(f.ctx, cmd); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLegacyBanRepair(t *testing.T) {
	f := newFlowFixture(t, 1, 0, 24)
	when := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	reason := "preserve"
	rows := []model.Node{
		{DeviceCode: "restored", Status: entity.NodeStatusNormal, BannedAt: &when, BanReason: &reason},
		{DeviceCode: "forced", Status: entity.NodeStatusForcedOffline, BannedAt: &when, BanReason: &reason, ForcedOfflineAt: &when},
		{DeviceCode: "legitimate", Status: entity.NodeStatusForcedOffline, ForcedOfflineAt: &when},
		{DeviceCode: "unbanned", Status: entity.NodeStatusNormal},
	}
	if err := f.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	load := func(id uint) model.Node {
		t.Helper()
		var n model.Node
		if err := f.db.First(&n, id).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	base.AutoMigrate(f.db)
	for _, n := range rows[:2] {
		got := load(n.ID)
		if got.Status != entity.NodeStatusBanned || got.BannedAt == nil || !got.BannedAt.Equal(when) || got.BanReason == nil || *got.BanReason != reason || got.ForcedOfflineAt != nil {
			t.Fatalf("historical ban not repaired: %#v", got)
		}
	}
	repaired := load(rows[0].ID)
	if err := f.nodeService.UnbanNode(f.ctx, UpdateNodeStatusCommand{NodeID: rows[1].ID}); err != nil {
		t.Fatal(err)
	}
	base.AutoMigrate(f.db)
	if got := load(rows[0].ID); !got.UpdatedAt.Equal(repaired.UpdatedAt) {
		t.Fatal("repair applied twice")
	}
	if got := load(rows[1].ID); got.Status != entity.NodeStatusNormal || got.BannedAt != nil {
		t.Fatal("migration undid an explicit unban")
	}
	for _, n := range rows[2:] {
		if got := load(n.ID); got.Status != n.Status || !got.UpdatedAt.Equal(n.UpdatedAt) {
			t.Fatalf("unrelated node changed: %#v", got)
		}
	}
}
