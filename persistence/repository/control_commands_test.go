package repository

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestPendingControlCommandIDsScopeAndTotal(t *testing.T) {
	_, db := setupRepositoryTestDB(t)
	store := Use(db)
	product, other := uint(7), uint(8)
	for _, service := range []model.ControlService{
		{Identifier: "global"},
		{Identifier: "owned", ProductID: &product},
		{Identifier: "other", ProductID: &other},
		{Identifier: "disabled", Status: int(entity.ServiceStatusDisabled)},
	} {
		if err := store.InsertControlService(&service); err != nil {
			t.Fatal(err)
		}
	}

	const node, binding = 14, 21
	seed := func(identifier string, nodeID, bindingID uint, status entity.ControlCommandStatus, completed *time.Time) uint {
		t.Helper()
		row := model.ControlCommand{ServiceIdentifier: identifier, NodeID: nodeID, BindingID: bindingID, Status: int(status), CompletedAt: completed}
		if err := store.InsertControlCommand(&row); err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	owned := seed("owned", node, binding, entity.ControlCommandPending, nil)
	var latest []uint
	for i := range 11 {
		status := entity.ControlCommandSent
		if i%2 == 0 {
			status = entity.ControlCommandRunning
		}
		latest = append(latest, seed("global", node, binding, status, nil))
	}
	slices.Reverse(latest)
	now := time.Now()
	seed("other", node, binding, entity.ControlCommandPending, nil)
	seed("disabled", node, binding, entity.ControlCommandPending, nil)
	seed("owned", node+1, binding, entity.ControlCommandPending, nil)
	seed("owned", node, binding+1, entity.ControlCommandPending, nil)
	seed("owned", node, binding, entity.ControlCommandSucceeded, nil)
	seed("owned", node, binding, entity.ControlCommandRunning, &now)
	for _, tc := range []struct {
		allow []string
		want  []uint
		count int
	}{
		{nil, latest[:10], 12},
		{[]string{}, []uint{}, 0},
		{[]string{"owned", "other", "disabled"}, []uint{owned}, 1},
	} {
		ids, count, err := store.PendingControlCommandIDs(node, binding, product, tc.allow)
		if err != nil || ids == nil || !slices.Equal(ids, tc.want) || count != tc.count {
			t.Errorf("allow=%#v: got (%#v, %d, %v), want (%#v, %d, nil)", tc.allow, ids, count, err, tc.want, tc.count)
		}
	}
}

func TestControlCommandOwnershipAndResultTransitions(t *testing.T) {
	_, db := setupRepositoryTestDB(t)
	store := Use(db)
	row := model.ControlCommand{NodeID: 14, BindingID: 21, ServiceIdentifier: "query"}
	if err := store.InsertControlCommand(&row); err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][3]uint{{row.ID, 15, 21}, {row.ID, 14, 22}, {0, 14, 21}} {
		if _, err := store.ControlCommandForBinding(ids[0], ids[1], ids[2]); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Errorf("unauthorized lookup %v returned %v", ids, err)
		}
	}
	now := time.Now()
	running := ControlResult{Status: entity.ControlCommandRunning}
	failed := ControlResult{Status: entity.ControlCommandFailed, DispatchFailure: true, CompletedAt: &now}
	success := ControlResult{Status: entity.ControlCommandSucceeded, Data: []byte(`{"ok":true}`), CompletedAt: &now}
	save := func(binding uint, result ControlResult, want bool) {
		t.Helper()
		if changed, err := store.SaveControlResult(row.ID, binding, result); err != nil || changed != want {
			t.Fatalf("save result %+v with binding %d returned (%v, %v), want changed=%v", result, binding, changed, err, want)
		}
	}
	save(21, running, false)
	if changed, err := store.MarkControlCommandSent(&row, now); err != nil || !changed {
		t.Fatalf("mark sent: %v, %v", changed, err)
	}
	save(22, success, false)
	save(21, running, true)
	save(21, failed, false)
	save(21, success, true)
	save(21, success, false)
	if changed, err := store.InvalidateControlCommand(row.ID, 21, now); err != nil || changed {
		t.Fatalf("invalidate completed command: %v, %v", changed, err)
	}
	saved, err := store.ControlCommandForBinding(row.ID, 14, 21)
	if err != nil || saved.Status != int(entity.ControlCommandSucceeded) || string(saved.Result) != string(success.Data) || saved.CompletedAt == nil {
		t.Fatalf("receipt changed: %+v, %v", saved, err)
	}
}

func TestControlCommandStoreUsesCallerTransactionAndContext(t *testing.T) {
	ctx, db := setupRepositoryTestDB(t)
	row := model.ControlCommand{NodeID: 1, BindingID: 2, ServiceIdentifier: "query"}
	if err := Use(db).InsertControlCommand(&row); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("abort binding change")
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := Use(tx)
		return store.PendingCommandsForBinding(row.BindingID, func(command *model.ControlCommand) error {
			changed, err := store.InvalidateControlCommand(command.ID, command.BindingID, time.Now())
			if err != nil || !changed {
				t.Fatalf("invalidate: %v, %v", changed, err)
			}
			return stop
		})
	})
	if !errors.Is(err, stop) {
		t.Fatalf("abort did not propagate: %v", err)
	}
	saved, err := Use(db).ControlCommandByID(row.ID)
	if err != nil || saved.BindingID != row.BindingID || saved.CompletedAt != nil || saved.Status != row.Status {
		t.Fatalf("invalidation escaped rollback: %+v, %v", saved, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Use(db.WithContext(canceled)).ControlCommandByID(row.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup ignored cancellation: %v", err)
	}
}
