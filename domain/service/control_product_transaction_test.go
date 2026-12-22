package service

import (
	"testing"

	"gorm.io/gorm"
)

func TestControlServiceChecksProductInsideWriteTransaction(t *testing.T) {
	rt, ctx := newManagementRuntime(t), t.Context()
	first, err := rt.Products().CreateProduct(ctx, CreateProductCommand{Name: "first"})
	requireSeatSuccess(t, err)
	second, err := rt.Products().CreateProduct(ctx, CreateProductCommand{Name: "second"})
	requireSeatSuccess(t, err)

	// Comparing the actual connection handles catches both an early lookup
	// on the pool and a lookup inside a separate, already committed transaction.
	var checked gorm.ConnPool
	var writes int
	callbacks := rt.db().Callback()
	requireSeatSuccess(t, callbacks.Query().After("gorm:query").Register("test:control_product_lookup", func(tx *gorm.DB) {
		if tx.Statement.Table == "product" {
			checked = tx.Statement.ConnPool
			if _, ok := checked.(gorm.TxCommitter); !ok {
				t.Error("control product lookup ran outside a transaction")
			}
		}
	}))
	checkWrite := func(tx *gorm.DB) {
		if tx.Statement.Table != "control_service" {
			return
		}
		if checked == nil || checked != tx.Statement.ConnPool {
			t.Error("control service write did not share the product lookup transaction")
		}
		checked = nil
		writes++
	}
	requireSeatSuccess(t, callbacks.Create().Before("gorm:create").Register("test:control_product_create", checkWrite))
	requireSeatSuccess(t, callbacks.Update().Before("gorm:update").Register("test:control_product_update", checkWrite))

	control, err := rt.Control().CreateControlService(ctx, CreateControlServiceCommand{
		ProductID: &first.ID, Identifier: "restart", Name: "Restart", ServiceType: "command",
	})
	requireSeatSuccess(t, err)
	updated, err := rt.Control().UpdateControlService(ctx, UpdateControlServiceCommand{ID: control.ID, ProductID: &second.ID})
	requireSeatSuccess(t, err)
	if writes != 2 || updated.ProductID == nil || *updated.ProductID != second.ID {
		t.Fatalf("expected create and reassignment, writes=%d, updated=%+v", writes, updated)
	}
}

func TestControlServiceRejectsDeletedProduct(t *testing.T) {
	rt, ctx := newManagementRuntime(t), t.Context()
	product, err := rt.Products().CreateProduct(ctx, CreateProductCommand{Name: "retired"})
	requireSeatSuccess(t, err)
	requireSeatSuccess(t, rt.Products().DeleteProduct(ctx, product.ID))

	command := CreateControlServiceCommand{
		ProductID: &product.ID, Identifier: "restart", Name: "Restart", ServiceType: "command",
	}
	_, err = rt.Control().CreateControlService(ctx, command)
	assertAppErrorKind(t, err, ErrorKindNotFound)
	command.ProductID = nil
	control, err := rt.Control().CreateControlService(ctx, command)
	requireSeatSuccess(t, err)
	_, err = rt.Control().UpdateControlService(ctx, UpdateControlServiceCommand{ID: control.ID, ProductID: &product.ID})
	assertAppErrorKind(t, err, ErrorKindNotFound)
	saved, err := rt.Control().GetControlServiceByID(ctx, control.ID)
	requireSeatSuccess(t, err)
	if saved.ProductID != nil {
		t.Fatal("failed reassignment changed the global service")
	}
}
