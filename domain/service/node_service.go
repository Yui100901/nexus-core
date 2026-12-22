package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// NodeService 提供节点相关的业务逻辑服务
// 管理节点的创建、查询、绑定等操作
type NodeService struct {
	rt *Runtime
}

// Nodes 管理节点和授权绑定。
func (r *Runtime) Nodes() *NodeService {
	return &NodeService{rt: r}
}

// Deprecated: use Runtime.Nodes to bind a specific application instance.
func NewNodeService() *NodeService {
	return (*Runtime)(nil).Nodes()
}

// CreateNode 创建新节点
// 将节点信息持久化到数据库
func (s *NodeService) CreateNode(ctx context.Context, cmd CreateNodeCommand) (*NodeData, error) {
	var metadata datatypes.JSON
	if cmd.Metadata != nil {
		data, err := normalizeNodeMetadata(*cmd.Metadata)
		if err != nil {
			return nil, err
		}
		metadata = data
	}
	n := &model.Node{
		DeviceCode: cmd.DeviceCode,
		Metadata:   metadata,
		Status:     entity.NodeStatusNormal,
	}
	if err := s.rt.releaseAfterCommit(ctx, nil, func(tx *gorm.DB) error {
		if err := createFreshNode(ctx, tx, n); err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "node", n.ID, "create", map[string]interface{}{
			"device_code": n.DeviceCode,
		})
	}); err != nil {
		return nil, err
	}
	return nodeData(n), nil
}

func nodeData(n *model.Node) *NodeData {
	metadata := string(n.Metadata)
	return &NodeData{ID: n.ID, DeviceCode: n.DeviceCode, Status: n.Status, Metadata: &metadata}
}

func (s *NodeService) UpdateNode(ctx context.Context, cmd UpdateNodeCommand) (*NodeData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}

	var patch repository.NodePatch
	if cmd.DeviceCode != nil {
		deviceCode := strings.TrimSpace(*cmd.DeviceCode)
		if deviceCode == "" {
			return nil, ErrBadRequest("device_code is required")
		}
		patch.DeviceCode = &deviceCode
	}
	if cmd.Metadata != nil {
		metadata, err := normalizeNodeMetadata(*cmd.Metadata)
		if err != nil {
			return nil, err
		}
		patch.Metadata = metadata
	}
	if patch.DeviceCode == nil && patch.Metadata == nil {
		return nil, ErrBadRequest("no node fields to update")
	}

	changed := false
	match := func(key *monitor.OnlineNodeKey) bool { return changed && key.NodeID == cmd.ID }
	if err := s.rt.releaseAfterCommit(ctx, match, func(tx *gorm.DB) error {
		store := repository.Use(tx)
		if patch.DeviceCode != nil {
			before, err := store.LockDeviceCode(cmd.ID)
			if repository.IsNotFound(err) {
				return ErrNotFound("node not found")
			}
			if err != nil {
				return WrapInternal("get previous device code failed", err)
			}
			changed = before != *patch.DeviceCode
			if changed {
				if err := s.rt.invalidateBindingAccess(tx, repository.NodeBindings(cmd.ID)); err != nil {
					return err
				}
			}
		}
		updated, err := store.UpdateNode(cmd.ID, patch)
		if err != nil {
			return WrapInternal("update node failed", err)
		}
		if !updated {
			return ErrNotFound("node not found")
		}
		return recordAuditLog(ctx, tx, "node", cmd.ID, "update", map[string]any{
			"device_code_changed": changed, "metadata_changed": cmd.Metadata != nil,
		})
	}); err != nil {
		return nil, err
	}
	return s.GetNodeDataByID(ctx, cmd.ID)
}

// GetNodeDataByID 根据ID获取节点信息
func (s *NodeService) GetNodeDataByID(ctx context.Context, id uint) (*NodeData, error) {
	node, err := repository.Use(s.rt.db().WithContext(ctx)).NodeByID(id)
	return nodeLookup(node, err)
}

func (s *NodeService) GetByDeviceCode(ctx context.Context, code string) (*NodeData, error) {
	node, err := repository.Use(s.rt.db().WithContext(ctx)).NodeByDeviceCode(code)
	return nodeLookup(node, err)
}

func nodeLookup(node *model.Node, err error) (*NodeData, error) {
	if repository.IsNotFound(err) {
		return nil, ErrNotFound("node not found")
	}
	if err != nil {
		return nil, err
	}
	return nodeData(node), nil
}

func (s *NodeService) ListNodes(ctx context.Context, cmd ListNodesCommand) ([]NodeData, error) {
	filter := repository.NodeFilter{Status: cmd.Status, Page: repository.Page{Limit: cmd.Limit, Offset: cmd.Offset}}
	if cmd.DeviceCode != nil {
		filter.DeviceCode = strings.TrimSpace(*cmd.DeviceCode)
	}
	nodes, err := repository.Use(s.rt.db().WithContext(ctx)).ListNodes(filter)
	if err != nil {
		return nil, WrapInternal("list nodes failed", err)
	}
	data := make([]NodeData, len(nodes))
	for i := range nodes {
		data[i] = *nodeData(&nodes[i])
	}
	return data, nil
}

// DeleteNode 删除节点，并移除所有绑定
func (s *NodeService) DeleteNode(ctx context.Context, id uint) error {
	return s.rt.releaseAfterCommit(ctx, nodeSeats(id), func(tx *gorm.DB) error {
		store := repository.Use(tx)
		activeBindings, err := store.ActiveNodeBindings(id)
		if err != nil {
			return WrapInternal("get node bindings failed", err)
		}
		deleted, err := store.DeleteNode(id)
		if err != nil {
			return WrapInternal("delete node failed", err)
		}
		if !deleted {
			return ErrNotFound("node not found")
		}
		if err := invalidateNodeCommands(tx, id); err != nil {
			return err
		}
		if err := store.DeleteNodeBindings(id); err != nil {
			return WrapInternal("delete node bindings failed", err)
		}

		for _, binding := range activeBindings {
			if err := decrementLicenseNodeCount(ctx, tx, binding.LicenseID); err != nil {
				return WrapInternal("update license node count failed", err)
			}
		}
		return recordAuditLog(ctx, tx, "node", id, "delete", nil)
	})
}

func (s *NodeService) BanNode(ctx context.Context, cmd UpdateNodeStatusCommand) error {
	return s.rt.releaseAfterCommit(ctx, nodeSeats(cmd.NodeID), func(tx *gorm.DB) error {
		return s.rt.transitionNode(ctx, tx, cmd, entity.BanNode, "ban")
	})
}

func (s *NodeService) UnbanNode(ctx context.Context, cmd UpdateNodeStatusCommand) error {
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.rt.transitionNode(ctx, tx, cmd, entity.UnbanNode, "unban")
	})
}

func (s *NodeService) ForceOfflineNode(ctx context.Context, cmd UpdateNodeStatusCommand) error {
	return s.rt.releaseAfterCommit(ctx, nodeSeats(cmd.NodeID), func(tx *gorm.DB) error {
		return s.rt.transitionNode(ctx, tx, cmd, entity.ForceNodeOffline, "force_offline")
	})
}

func (s *NodeService) RestoreOnlineNode(ctx context.Context, cmd UpdateNodeStatusCommand) error {
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.rt.restoreNodeOnline(ctx, tx, cmd.NodeID, cmd.Reason, "restore_online")
	})
}

func (r *Runtime) restoreNodeOnline(ctx context.Context, db *gorm.DB, nodeID uint, reason *string, auditAction string) error {
	// The audit trail distinguishes manual and automatic recovery. All three
	// callers must follow the same domain rule for restoring a forced logout.
	switch auditAction {
	case "restore_online", "register_restore_online", "auto_bind_restore_online":
		cmd := UpdateNodeStatusCommand{NodeID: nodeID, Reason: reason}
		return r.transitionNode(ctx, db, cmd, entity.RestoreNodeOnline, auditAction)
	default:
		return ErrBadRequest("unknown node status action")
	}
}

func (r *Runtime) transitionNode(ctx context.Context, tx *gorm.DB, cmd UpdateNodeStatusCommand, action entity.NodeAction, auditAction string) error {
	store := repository.Use(tx.WithContext(ctx))
	status, err := store.LockNodeStatus(cmd.NodeID)
	if repository.IsNotFound(err) {
		return ErrNotFound("node not found")
	}
	if err != nil {
		return WrapInternal("get node status failed", err)
	}
	before := entity.Node{ID: cmd.NodeID, Status: status}
	change, ok := before.Transition(action)
	if !ok {
		return ErrConflict("node status does not allow this operation")
	}

	reason := normalizeOptionalReason(cmd.Reason)
	applied, err := store.ApplyNodeTransition(cmd.NodeID, change, time.Now(), reason)
	if err != nil {
		return WrapInternal("update node status failed", err)
	}
	if !applied {
		return ErrConflict("node status does not allow this operation")
	}
	if change.InvalidatesAccess() {
		if err := r.invalidateBindingAccess(tx, repository.NodeBindings(cmd.NodeID)); err != nil {
			return err
		}
	}
	return recordAuditLog(ctx, tx, "node", cmd.NodeID, auditAction, map[string]any{
		"previous_status": change.From(), "status": change.To(), "reason": reason,
	})
}

func (s *NodeService) AddBinding(ctx context.Context, cmd AddBindingCommand) error {
	nodeID, licenseID := cmd.NodeID, cmd.LicenseID

	return s.rt.changeLicenseSeats(ctx, licenseID, nil, func(tx *gorm.DB) error {
		// 检查 License 是否存在
		pLicense, err := repository.Use(tx).LockBindingLicense(licenseID)
		if err != nil {
			if repository.IsNotFound(err) {
				return ErrNotFound("license not found")
			}
			return WrapInternal("get license failed", err)
		}
		license := ToEntityLicense(pLicense)
		switch license.CalculateStatus(time.Now()) {
		case entity.StatusActive:
		case entity.StatusInactive:
			return ErrConflict("license not active")
		case entity.StatusExpired:
			return ErrConflict("license expired")
		case entity.StatusRevoked:
			return ErrForbidden("invalid license")
		}

		// 检查 Node 是否存在
		n, err := GetNodeEntityByID(ctx, tx, nodeID)
		if err != nil {
			return WrapInternal("get node failed", err)
		}
		if n == nil {
			return ErrNotFound("node not found")
		}
		if !n.IsValid() {
			return ErrForbidden("invalid node")
		}

		_, err = bindNodeToLicense(ctx, tx, nodeID, license, license.ProductID)
		if err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "node", nodeID, "bind_license", map[string]interface{}{
			"license_id": licenseID,
			"product_id": license.ProductID,
		})
	})
}

func (s *NodeService) AutoBind(ctx context.Context, cmd AutoBindCommand) error {
	deviceCode, licenseID := cmd.DeviceCode, cmd.LicenseID
	return s.rt.enrollmentTransaction(ctx, licenseID, deviceCode, func(tx *gorm.DB) error {
		// 检查 License 是否存在
		license, err := GetLicenseEntityByID(ctx, tx, licenseID)
		if err != nil {
			return WrapInternal("get license failed", err)
		}
		if license == nil {
			return ErrNotFound("license not found")
		}
		if license.CalculateStatus(time.Now()) != entity.StatusActive {
			return ErrConflict("license not active")
		}

		// 检查 Node 是否存在
		node, err := GetNodeEntityByCode(ctx, tx, deviceCode)
		if err != nil {
			return WrapInternal("get node failed", err)
		}
		if node == nil {
			newNode := &model.Node{DeviceCode: deviceCode, Status: entity.NodeStatusNormal}
			if err := createFreshNode(ctx, tx, newNode); err != nil {
				return err
			}
			node = ToEntityNode(newNode)
		} else if node.Status == entity.NodeStatusForcedOffline {
			if err := s.rt.restoreNodeOnline(ctx, tx, node.ID, nil, "auto_bind_restore_online"); err != nil {
				return err
			}
			node.Status = entity.NodeStatusNormal
		} else if !node.IsValid() {
			return ErrForbidden("invalid node")
		}
		_, err = bindNodeToLicense(ctx, tx, node.ID, license, license.ProductID)
		if err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "node", node.ID, "auto_bind_license", map[string]interface{}{
			"license_id": licenseID,
			"product_id": license.ProductID,
		})
	})

}

func (s *NodeService) UnbindByID(ctx context.Context, cmd UnbindCommand) error {
	nodeID, licenseID := cmd.NodeID, cmd.LicenseID
	match := func(key *monitor.OnlineNodeKey) bool {
		return key.NodeID == nodeID && key.LicenseID == licenseID
	}
	return s.rt.changeLicenseSeats(ctx, licenseID, match, func(tx *gorm.DB) error {
		// 查找是否已有绑定关系
		store := repository.Use(tx)
		binding, err := store.NodeBinding(nodeID, licenseID)
		if err != nil {
			if repository.IsNotFound(err) {
				return ErrNotFound("binding not found")
			}
			return WrapInternal("get binding failed", err)
		}
		if entity.BindingStatus(binding.Status) == entity.BindingStatusUnbound {
			return nil
		}
		if err := store.UnbindDevice(binding.ID, time.Now()); err != nil {
			return WrapInternal("update binding failed", err)
		}
		if err := invalidateBindingCommands(tx, binding.ID); err != nil {
			return err
		}
		if err := decrementLicenseNodeCount(ctx, tx, licenseID); err != nil {
			return WrapInternal("update license node count failed", err)
		}
		return recordAuditLog(ctx, tx, "node", nodeID, "unbind_license", map[string]interface{}{
			"license_id": licenseID,
		})
	})
}

func normalizeOptionalReason(reason *string) *string {
	if reason == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*reason)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func normalizeNodeMetadata(metadata string) (datatypes.JSON, error) {
	data := []byte(strings.TrimSpace(metadata))
	if len(data) == 0 {
		return datatypes.JSON([]byte("{}")), nil
	}
	if !json.Valid(data) {
		return nil, ErrBadRequest("metadata must be valid json")
	}
	return datatypes.JSON(data), nil
}
