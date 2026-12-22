package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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
	metadataString := string(n.Metadata)
	return &NodeData{
		ID:         n.ID,
		DeviceCode: n.DeviceCode,
		Status:     n.Status,
		Metadata:   &metadataString,
	}, nil
}

func (s *NodeService) UpdateNode(ctx context.Context, cmd UpdateNodeCommand) (*NodeData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}

	updates := map[string]interface{}{}
	if cmd.DeviceCode != nil {
		deviceCode := strings.TrimSpace(*cmd.DeviceCode)
		if deviceCode == "" {
			return nil, ErrBadRequest("device_code is required")
		}
		updates["device_code"] = deviceCode
	}
	if cmd.Metadata != nil {
		metadata, err := normalizeNodeMetadata(*cmd.Metadata)
		if err != nil {
			return nil, err
		}
		updates["metadata"] = metadata
	}
	if len(updates) == 0 {
		return nil, ErrBadRequest("no node fields to update")
	}

	changed := false
	match := func(key *monitor.OnlineNodeKey) bool { return changed && key.NodeID == cmd.ID }
	if err := s.rt.releaseAfterCommit(ctx, match, func(tx *gorm.DB) error {
		if cmd.DeviceCode != nil {
			var before model.Node
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "device_code").First(&before, cmd.ID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound("node not found")
			}
			if err != nil {
				return WrapInternal("get previous device code failed", err)
			}
			changed = before.DeviceCode != updates["device_code"]
			if changed {
				if err := s.rt.invalidateBindingAccess(tx.Where("node_id = ?", cmd.ID)); err != nil {
					return err
				}
			}
		}
		result := tx.Model(&model.Node{}).Where("id = ?", cmd.ID).Updates(updates)
		if result.Error != nil {
			return WrapInternal("update node failed", result.Error)
		}
		if result.RowsAffected == 0 {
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
	pNode, err := nodeRepo.GetByID(ctx, s.rt.db().WithContext(ctx), id)
	if err != nil {
		return nil, err
	}
	if pNode == nil {
		return nil, ErrNotFound("node not found")
	}
	metadata := string(pNode.Metadata)
	return &NodeData{
		ID:         pNode.ID,
		DeviceCode: pNode.DeviceCode,
		Status:     pNode.Status,
		Metadata:   &metadata,
	}, nil
}

// GetByDeviceCode 根据设备码获取节点信息
// 主要用于心跳验证时根据设备码查找节点
func (s *NodeService) GetByDeviceCode(ctx context.Context, code string) (*NodeData, error) {
	pNode, err := nodeRepo.GetByDeviceCode(ctx, s.rt.db().WithContext(ctx), code)
	if err != nil {
		return nil, err
	}
	if pNode == nil {
		return nil, ErrNotFound("node not found")
	}
	metadata := string(pNode.Metadata)
	return &NodeData{
		ID:         pNode.ID,
		DeviceCode: pNode.DeviceCode,
		Status:     pNode.Status,
		Metadata:   &metadata,
	}, nil
}

func (s *NodeService) ListNodes(ctx context.Context, cmd ListNodesCommand) ([]NodeData, error) {
	query := s.rt.db().WithContext(ctx).Model(&model.Node{}).Order("id DESC")
	if cmd.DeviceCode != nil && strings.TrimSpace(*cmd.DeviceCode) != "" {
		query = query.Where("device_code LIKE ?", "%"+strings.TrimSpace(*cmd.DeviceCode)+"%")
	}
	if cmd.Status != nil {
		query = query.Where("status = ?", *cmd.Status)
	}
	if cmd.Limit > 0 {
		query = query.Limit(cmd.Limit)
	}
	if cmd.Offset > 0 {
		query = query.Offset(cmd.Offset)
	}

	var nodes []model.Node
	if err := query.Find(&nodes).Error; err != nil {
		return nil, WrapInternal("list nodes failed", err)
	}

	data := make([]NodeData, 0, len(nodes))
	for i := range nodes {
		metadata := string(nodes[i].Metadata)
		data = append(data, NodeData{
			ID:         nodes[i].ID,
			DeviceCode: nodes[i].DeviceCode,
			Status:     nodes[i].Status,
			Metadata:   &metadata,
		})
	}
	return data, nil
}

// DeleteNode 删除节点，并移除所有绑定
func (s *NodeService) DeleteNode(ctx context.Context, id uint) error {
	return s.rt.releaseAfterCommit(ctx, nodeSeats(id), func(tx *gorm.DB) error {
		var activeBindings []model.NodeLicenseBinding
		if err := tx.Where("node_id = ? AND status = ?", id, entity.BindingStatusBound).
			Find(&activeBindings).Error; err != nil {
			return WrapInternal("get node bindings failed", err)
		}

		result := tx.Where("id = ?", id).Delete(&model.Node{})
		if result.Error != nil {
			return WrapInternal("delete node failed", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound("node not found")
		}
		if err := invalidateControlCommands(tx, "node_id = ?", id); err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodeLicenseBinding{}).Error; err != nil {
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
		return s.rt.transitionNode(ctx, tx, cmd, "ban")
	})
}

func (s *NodeService) UnbanNode(ctx context.Context, cmd UpdateNodeStatusCommand) error {
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.rt.transitionNode(ctx, tx, cmd, "unban")
	})
}

func (s *NodeService) ForceOfflineNode(ctx context.Context, cmd UpdateNodeStatusCommand) error {
	return s.rt.releaseAfterCommit(ctx, nodeSeats(cmd.NodeID), func(tx *gorm.DB) error {
		return s.rt.transitionNode(ctx, tx, cmd, "force_offline")
	})
}

func (s *NodeService) RestoreOnlineNode(ctx context.Context, cmd UpdateNodeStatusCommand) error {
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.rt.restoreNodeOnline(ctx, tx, cmd.NodeID, cmd.Reason, "restore_online")
	})
}

func (r *Runtime) restoreNodeOnline(ctx context.Context, db *gorm.DB, nodeID uint, reason *string, action string) error {
	return r.transitionNode(ctx, db, UpdateNodeStatusCommand{NodeID: nodeID, Reason: reason}, action)
}

// Check the source state in the write itself. A registration or a stale admin
// action must never clear a ban committed after the caller last read the node.
func (r *Runtime) transitionNode(ctx context.Context, tx *gorm.DB, cmd UpdateNodeStatusCommand, action string) error {
	now := time.Now()
	reason := normalizeOptionalReason(cmd.Reason)
	var from []int
	updates := map[string]interface{}{}
	switch action {
	case "ban":
		from = []int{entity.NodeStatusNormal, entity.NodeStatusOffline, entity.NodeStatusForcedOffline}
		updates["status"] = entity.NodeStatusBanned
		updates["banned_at"] = now
		updates["ban_reason"] = reason
		updates["offline_at"] = now
		updates["forced_offline_at"] = nil
		updates["forced_offline_reason"] = nil
	case "unban":
		from = []int{entity.NodeStatusBanned}
		updates["status"] = entity.NodeStatusNormal
		updates["banned_at"] = nil
		updates["ban_reason"] = nil
		updates["forced_offline_at"] = nil
		updates["forced_offline_reason"] = nil
	case "force_offline":
		from = []int{entity.NodeStatusNormal, entity.NodeStatusOffline}
		updates["status"] = entity.NodeStatusForcedOffline
		updates["offline_at"] = now
		updates["forced_offline_at"] = now
		updates["forced_offline_reason"] = reason
	case "restore_online", "register_restore_online", "auto_bind_restore_online":
		from = []int{entity.NodeStatusForcedOffline}
		updates["status"] = entity.NodeStatusNormal
		updates["forced_offline_at"] = nil
		updates["forced_offline_reason"] = nil
	default:
		return ErrBadRequest("unknown node status action")
	}
	var before model.Node
	err := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "status").First(&before, cmd.NodeID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound("node not found")
	}
	if err != nil {
		return WrapInternal("get node status failed", err)
	}
	query := tx.WithContext(ctx).Model(&model.Node{}).Where("id = ? AND status = ? AND status IN ?", cmd.NodeID, before.Status, from)
	if action != "unban" {
		query = query.Where("banned_at IS NULL")
	}
	result := query.Updates(updates)
	if result.Error != nil {
		return WrapInternal("update node status failed", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrConflict("node status does not allow this operation")
	}

	if action == "ban" || action == "force_offline" {
		if err := r.invalidateBindingAccess(tx.Where("node_id = ?", cmd.NodeID)); err != nil {
			return err
		}
	}
	return recordAuditLog(ctx, tx, "node", cmd.NodeID, action, map[string]any{
		"previous_status": before.Status, "status": updates["status"], "reason": reason,
	})
}

func (s *NodeService) AddBinding(ctx context.Context, cmd AddBindingCommand) error {
	nodeID, licenseID := cmd.NodeID, cmd.LicenseID

	return s.rt.changeLicenseSeats(ctx, licenseID, nil, func(tx *gorm.DB) error {
		// 检查 License 是否存在
		var pLicense model.License
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id = ?", licenseID).
			First(&pLicense).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound("license not found")
			}
			return WrapInternal("get license failed", err)
		}
		license := ToEntityLicense(&pLicense)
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
		var binding model.NodeLicenseBinding
		err := tx.Where("node_id = ? AND license_id = ?", nodeID, licenseID).
			First(&binding).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound("binding not found")
			}
			return WrapInternal("get binding failed", err)
		}
		if binding.Status == 0 {
			return nil
		}
		if err := tx.Model(&binding).Updates(unbindFields()).Error; err != nil {
			return WrapInternal("update binding failed", err)
		}
		if err := invalidateControlCommands(tx, "binding_id = ?", binding.ID); err != nil {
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
