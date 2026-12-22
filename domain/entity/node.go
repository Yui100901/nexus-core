package entity

import "fmt"

//
// @Author yfy2001
// @Date 2026/1/16 16 46
//

const (
	NodeStatusNormal = iota
	NodeStatusOffline
	NodeStatusBanned
	NodeStatusForcedOffline
)

// Node 表示用户环境的抽象节点
// 代表一台物理设备、虚拟设备或其他运行环境
type Node struct {
	ID         uint    // 节点唯一标识符
	DeviceCode string  // 设备唯一识别码，用于区分不同设备
	Status     int     // 运行状态，取值见 NodeStatus 常量
	Metadata   *string // 设备元信息，包含操作系统、版本等信息
}

// NewNode 工厂方法
// 创建一个新的节点对象，默认没有绑定关系
func NewNode(deviceCode string, metaInfo *string) (*Node, error) {
	if deviceCode == "" {
		return nil, fmt.Errorf("device code cannot be empty")
	}

	node := &Node{
		DeviceCode: deviceCode,
		Metadata:   metaInfo,
		Status:     NodeStatusNormal,
	}

	return node, nil
}

func (n *Node) IsValid() bool {
	return n.Status == NodeStatusNormal
}

// NodeAction describes a state change, independently of which API initiated it.
type NodeAction string

const (
	BanNode           NodeAction = "ban"
	UnbanNode         NodeAction = "unban"
	ForceNodeOffline  NodeAction = "force_offline"
	RestoreNodeOnline NodeAction = "restore_online"
)

// NodeTransition retains the expected source status for a conditional write.
// An automatic restore can never take the place of an explicit unban.
type NodeTransition struct {
	from int
	to   int
}

func (n Node) Transition(action NodeAction) (NodeTransition, bool) {
	switch action {
	case BanNode:
		if n.Status == NodeStatusNormal || n.Status == NodeStatusOffline || n.Status == NodeStatusForcedOffline {
			return NodeTransition{n.Status, NodeStatusBanned}, true
		}
	case UnbanNode:
		if n.Status == NodeStatusBanned {
			return NodeTransition{n.Status, NodeStatusNormal}, true
		}
	case ForceNodeOffline:
		if n.Status == NodeStatusNormal || n.Status == NodeStatusOffline {
			return NodeTransition{n.Status, NodeStatusForcedOffline}, true
		}
	case RestoreNodeOnline:
		if n.Status == NodeStatusForcedOffline {
			return NodeTransition{n.Status, NodeStatusNormal}, true
		}
	}
	return NodeTransition{}, false
}

func (t NodeTransition) From() int { return t.from }
func (t NodeTransition) To() int   { return t.to }
func (t NodeTransition) InvalidatesAccess() bool {
	return t.to == NodeStatusBanned || t.to == NodeStatusForcedOffline
}
