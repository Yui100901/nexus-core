package service

import (
	"encoding/json"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/persistence/model"
)

func TestControlRequiresCurrentBindingAndScope(t *testing.T) {
	for _, scope := range []string{"global", "product"} {
		for _, state := range []string{"expired", "revoked", "unbound", "banned", "denied_service", "disabled"} {
			t.Run(scope+"/"+state, func(t *testing.T) {
				ctx := setupControlFlowTest(t)
				_, nodeID, nodeCtx := prepareControlFlowTarget(t, ctx)
				identity := nodeFromContext(nodeCtx)
				var binding model.NodeLicenseBinding
				if err := global.DB.First(&binding, identity.bindingID).Error; err != nil {
					t.Fatal(err)
				}
				cs := NewControlService()
				name := "restart_process"
				if scope == "global" {
					name = "global_restart"
					_, err := cs.CreateControlService(ctx, CreateControlServiceCommand{Identifier: name, Name: "Global", ServiceType: "command"})
					if err != nil {
						t.Fatal(err)
					}
				}
				topic := "test/command"
				capability := ReportNodeCapabilityCommand{NodeID: nodeID, ServiceIdentifier: name, Protocol: "mqtt", Endpoint: &topic, Schema: json.RawMessage(`{}`)}
				if _, err := cs.ReportNodeCapability(nodeCtx, capability); err != nil {
					t.Fatal(err)
				}
				prev := DefaultMQTTPublisher
				pub := &fakeMQTTPublisher{}
				DefaultMQTTPublisher = pub
				t.Cleanup(func() { DefaultMQTTPublisher = prev })
				create := CreateControlCommand{NodeID: nodeID, ServiceIdentifier: name, Payload: json.RawMessage(`{}`)}
				cmd, err := cs.CreateControlCommand(ctx, create)
				if err != nil || pub.topic != topic {
					t.Fatalf("initial dispatch got %q, err=%v", pub.topic, err)
				}
				pub.topic = ""
				license := global.DB.Model(&model.License{}).Where("id = ?", binding.LicenseID)
				switch state {
				case "expired":
					err = license.Update("expired_at", time.Now().Add(-time.Hour)).Error
				case "revoked":
					err = license.Update("status", entity.StatusRevoked).Error
				case "unbound":
					err = global.DB.Model(&binding).Update("status", entity.BindingStatusUnbound).Error
				case "banned":
					err = global.DB.Model(&model.Node{}).Where("id = ?", nodeID).Update("status", entity.NodeStatusBanned).Error
				case "denied_service":
					err = global.DB.Create(&model.LicenseServiceScope{LicenseID: binding.LicenseID, ServiceIdentifier: "other", Status: 1}).Error
				case "disabled":
					t.Setenv("NEXUS_CONTROL_ENABLED", "false")
				}
				if err != nil {
					t.Fatal(err)
				}
				_, err = cs.ReportNodeCapability(nodeCtx, capability)
				assertAppError(t, err, ErrorKindForbidden)
				_, err = cs.CreateControlCommand(ctx, create)
				assertAppError(t, err, ErrorKindForbidden)
				if pub.topic != "" {
					t.Fatal("unauthorized dispatch")
				}
				_, err = cs.CompleteControlCommand(nodeCtx, CompleteControlCommandCommand{CommandID: cmd.ID, Status: "success"})
				assertAppError(t, err, ErrorKindForbidden)
				if state != "denied_service" {
					assertAppError(t, cs.authorizeNode(nodeCtx, identity, nodeID, nil), ErrorKindForbidden)
				}
			})
		}
	}
}

func TestControlCredentialCannotBorrowAnotherBinding(t *testing.T) {
	ctx := setupControlFlowTest(t)
	product, nodeID, nodeCtx := prepareControlFlowTarget(t, ctx)
	access := NewAccessService(NewLicenseService(), NewNodeService(), NewProductService())
	cs := NewControlService()
	capability := ReportNodeCapabilityCommand{NodeID: nodeID, ServiceIdentifier: "restart_process", Protocol: "websocket", Schema: json.RawMessage(`{}`)}
	if _, err := cs.ReportNodeCapability(nodeCtx, capability); err != nil {
		t.Fatal(err)
	}
	for _, otherProduct := range []bool{false, true} {
		pid := product
		if otherProduct {
			p, err := NewProductService().CreateProduct(ctx, CreateProductCommand{Name: "another-product"})
			if err != nil {
				t.Fatal(err)
			}
			pid = p.ID
			if _, err := NewProductService().CreateProductVersion(ctx, CreateProductVersionCommand{ProductID: pid, VersionCode: "1.0.0", Method: ReleaseImmediate}); err != nil {
				t.Fatal(err)
			}
		}
		license, err := NewLicenseService().CreateLicense(ctx, CreateLicenseCommand{ProductID: pid, ValidityHours: 24, MaxNodes: 1})
		if err != nil {
			t.Fatal(err)
		}
		reg, err := access.Register(ctx, AccessCommand{DeviceCode: "control-node-shared", LicenseKey: license.LicenseKey, ProductID: pid, VersionCode: "1.0.0"})
		if err != nil {
			t.Fatal(err)
		}
		other, err := AuthenticateNode(ctx, reg.NodeToken)
		if err != nil {
			t.Fatal(err)
		}
		if reg.NodeID != nodeID || nodeFromContext(other).bindingID == nodeFromContext(nodeCtx).bindingID {
			t.Fatal("expected same device with a different binding")
		}
		_, err = cs.ReportNodeCapability(other, capability)
		assertAppError(t, err, ErrorKindForbidden)
		assertAppError(t, cs.authorizeControlResponse(other, &model.ControlCommand{NodeID: nodeID, BindingID: nodeFromContext(nodeCtx).bindingID, ServiceIdentifier: "restart_process", Status: ControlCommandStatusSent}), ErrorKindForbidden)
		if otherProduct {
			def, err := cs.getEnabledControlService(ctx, "restart_process")
			if err != nil {
				t.Fatal(err)
			}
			assertAppError(t, cs.authorizeNode(other, nodeFromContext(other), nodeID, def), ErrorKindForbidden)
		}
	}
}
