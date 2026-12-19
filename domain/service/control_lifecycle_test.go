package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"nexus-core/persistence/model"
)

func TestControlInvalidationOnBindingRemoval(t *testing.T) {
	for _, operation := range []string{"unbind", "clear", "delete license", "delete node", "archive"} {
		t.Run(operation, func(t *testing.T) {
			t.Setenv("NEXUS_CONTROL_ENABLED", "true")
			f := newFlowFixture(t, 1, 1, 24)
			node := f.register(t, "device")
			actor, err := AuthenticateNode(f.ctx, node.NodeToken)
			requireSeatSuccess(t, err)
			binding := nodeFromContext(actor).bindingID
			other, err := f.licenseService.CreateLicense(f.ctx, CreateLicenseCommand{ProductID: f.product.ID, ValidityHours: 24})
			requireSeatSuccess(t, err)
			otherNode, err := f.accessService.Register(f.ctx, AccessCommand{DeviceCode: "device", ProductID: f.product.ID, VersionCode: "1.0.0", LicenseKey: other.LicenseKey})
			requireSeatSuccess(t, err)
			second, err := AuthenticateNode(f.ctx, otherNode.NodeToken)
			requireSeatSuccess(t, err)

			now := time.Now()
			commands := []model.ControlCommand{
				{NodeID: node.NodeID, BindingID: binding, Status: ControlCommandStatusPending},
				{NodeID: node.NodeID, BindingID: binding, Status: ControlCommandStatusSent, SentAt: &now},
				{NodeID: node.NodeID, BindingID: binding, Status: ControlCommandStatusRunning, SentAt: &now},
				{NodeID: node.NodeID, BindingID: binding, Status: ControlCommandStatusSuccess, CompletedAt: &now},
				{NodeID: node.NodeID, BindingID: nodeFromContext(second).bindingID, Status: ControlCommandStatusSent},
			}
			requireSeatSuccess(t, f.db.Create(&commands).Error)
			switch operation {
			case "unbind":
				err = f.nodeService.UnbindByID(f.ctx, UnbindCommand{NodeID: node.NodeID, LicenseID: f.license.ID})
			case "clear":
				err = f.licenseService.RemoveBindings(f.ctx, f.license.ID)
			case "delete license":
				err = f.licenseService.DeleteLicense(f.ctx, f.license.ID)
			case "delete node":
				err = f.nodeService.DeleteNode(f.ctx, node.NodeID)
			case "archive":
				requireSeatSuccess(t, f.licenseService.RevokeLicense(f.ctx, f.license.ID))
				err = cleanupForTest(t, f)
			}
			requireSeatSuccess(t, err)
			// The transaction, not the startup repair, must close these commands.
			for i, old := range commands {
				var saved model.ControlCommand
				requireSeatSuccess(t, f.db.First(&saved, old.ID).Error)
				if i == 3 || i == 4 && operation != "delete node" {
					if saved.Status != old.Status || saved.BindingID != old.BindingID {
						t.Fatalf("changed completed or unrelated command %d", old.ID)
					}
					continue
				}
				if saved.Status != ControlCommandStatusInvalidated || saved.CompletedAt == nil || saved.BindingID != 0 ||
					old.SentAt != nil && !saved.SentAt.Equal(*old.SentAt) {
					t.Fatalf("unexpected command history: %+v", saved)
				}
				var log model.AuditLog
				requireSeatSuccess(t, f.db.Where("resource_id = ? AND action = 'invalidate'", old.ID).First(&log).Error)
				var data struct {
					PreviousBindingID uint `json:"previous_binding_id"`
				}
				requireSeatSuccess(t, json.Unmarshal(log.Data, &data))
				if data.PreviousBindingID != old.BindingID {
					t.Fatal("lost previous binding")
				}
			}
		})
	}
}

func TestControlInvalidationStartupRepair(t *testing.T) {
	f := newFlowFixture(t, 2, 1, 24)
	old := f.register(t, "old")
	active := f.register(t, "active")
	var removed, live model.NodeLicenseBinding
	requireSeatSuccess(t, f.db.Where("node_id = ?", old.NodeID).First(&removed).Error)
	requireSeatSuccess(t, f.db.Where("node_id = ?", active.NodeID).First(&live).Error)
	requireSeatSuccess(t, f.db.Delete(&removed).Error)
	requireSeatSuccess(t, f.licenseService.RevokeLicense(f.ctx, f.license.ID))
	now := time.Now()
	commands := []model.ControlCommand{
		{NodeID: active.NodeID, BindingID: live.ID, Status: ControlCommandStatusSent},
		{NodeID: old.NodeID, BindingID: removed.ID, Status: ControlCommandStatusFailed},
		{NodeID: old.NodeID, BindingID: removed.ID, Status: ControlCommandStatusTimeout},
		{NodeID: old.NodeID, BindingID: removed.ID, Status: 99},
		{NodeID: old.NodeID, BindingID: removed.ID, Status: ControlCommandStatusSent, CompletedAt: &now},
	}
	protected := len(commands)
	// Cross a batch boundary. Include legacy commands detached on rebind.
	for i := range 201 {
		cmd := model.ControlCommand{NodeID: old.NodeID, Status: ControlCommandStatusSent}
		if i%2 == 0 {
			cmd.BindingID = removed.ID
		}
		commands = append(commands, cmd)
	}
	requireSeatSuccess(t, f.db.CreateInBatches(&commands, 20).Error)
	for range 2 {
		requireSeatSuccess(t, ReconcileControlCommands(context.Background(), f.db))
	}
	var saved []model.ControlCommand
	requireSeatSuccess(t, f.db.Order("id").Find(&saved).Error)
	if len(saved) != len(commands) {
		t.Fatal("lost historical records")
	}
	for i, row := range saved {
		if i < protected {
			if row.Status != commands[i].Status || row.BindingID != commands[i].BindingID {
				t.Fatalf("changed protected record %d", i)
			}
		} else if row.Status != ControlCommandStatusInvalidated {
			t.Fatalf("command %d remained open", i)
		}
	}
	var audits int64
	requireSeatSuccess(t, f.db.Model(&model.AuditLog{}).Where("action = 'invalidate' AND operator = 'system'").Count(&audits).Error)
	if int(audits) != len(commands)-protected {
		t.Fatalf("unexpected startup audits %d", audits)
	}
}

func TestPendingControlsFilterBeforePaging(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	f := newFlowFixture(t, 1, 1, 24)
	node := f.register(t, "node")
	actor, err := AuthenticateNode(f.ctx, node.NodeToken)
	requireSeatSuccess(t, err)
	binding := nodeFromContext(actor).bindingID
	foreign := f.product.ID + 1
	services := []model.ControlService{
		{Identifier: "common", Status: ControlServiceStatusEnabled},
		{Identifier: "specific", ProductID: &f.product.ID, Status: ControlServiceStatusEnabled},
		{Identifier: "disabled", Status: ControlServiceStatusDisabled},
		{Identifier: "foreign", ProductID: &foreign, Status: ControlServiceStatusEnabled},
	}
	requireSeatSuccess(t, f.db.Create(&services).Error)
	var commands []model.ControlCommand
	for _, svc := range services {
		for range 11 {
			commands = append(commands, model.ControlCommand{
				NodeID: node.NodeID, BindingID: binding, ServiceIdentifier: svc.Identifier, Status: ControlCommandStatusSent,
			})
		}
	}
	requireSeatSuccess(t, f.db.Create(&commands).Error)
	verify := func(count int) {
		t.Helper()
		beat, err := f.accessService.Heartbeat(f.ctx, "node", f.product.ID, "1.0.0", f.license.LicenseKey)
		requireSeatSuccess(t, err)
		pending := beat.PendingControl
		if pending == nil || pending.Count != count || len(pending.CommandIDs) != min(10, count) {
			t.Fatalf("got %+v, want %d allowed commands", pending, count)
		}
		for i, id := range pending.CommandIDs {
			if id != commands[count-1-i].ID {
				t.Fatalf("unexpected command %d in %+v", id, pending)
			}
		}
	}
	verify(22)
	_, err = f.licenseService.ReplaceServiceScope(f.ctx, f.license.ID, ServiceScopeSelection{Mode: scopeAllowlist, ServiceIdentifiers: []string{"common"}})
	requireSeatSuccess(t, err)
	verify(11)
	_, err = f.licenseService.ReplaceServiceScope(f.ctx, f.license.ID, ServiceScopeSelection{Mode: scopeNone})
	requireSeatSuccess(t, err)
	verify(0)
	_, err = f.licenseService.ReplaceServiceScope(f.ctx, f.license.ID, ServiceScopeSelection{Mode: scopeAll})
	requireSeatSuccess(t, err)
	verify(22)
}
