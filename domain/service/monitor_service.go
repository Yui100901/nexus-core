package service

import (
	"context"
	"sort"
	"strconv"
	"time"

	"nexus-core/persistence/model"
)

type OnlineNodeData struct {
	ProductID  uint   `json:"product_id"`
	DeviceCode string `json:"device_code"`
	NodeID     uint   `json:"node_id"`
	LicenseID  uint   `json:"license_id"`
}

func uintToString(value uint) string {
	return strconv.FormatUint(uint64(value), 10)
}

type OnlineCountData struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

type OnlineSummaryData struct {
	TotalOnline int               `json:"total_online"`
	Nodes       []OnlineNodeData  `json:"nodes"`
	ByProduct   []OnlineCountData `json:"by_product"`
	ByLicense   []OnlineCountData `json:"by_license"`
}

type NodeHeartbeatData struct {
	ID         uint       `json:"id"`
	DeviceCode string     `json:"device_code"`
	Status     int        `json:"status"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	OnlineAt   *time.Time `json:"online_at"`
	OfflineAt  *time.Time `json:"offline_at"`
}

type MonitorService struct {
	rt *Runtime
}

// Monitor 从当前应用的席位和设备数据生成在线统计。
func (r *Runtime) Monitor() *MonitorService {
	return &MonitorService{rt: r}
}

// Deprecated: use Runtime.Monitor to bind a specific application instance.
func NewMonitorService() *MonitorService {
	return (*Runtime)(nil).Monitor()
}

func (s *MonitorService) GetOnlineSummary(ctx context.Context) (*OnlineSummaryData, error) {
	var nodes []OnlineNodeData
	var err error
	if s.rt.databaseSeatsEnabled() {
		nodes, err = s.databaseOnlineNodes(ctx)
	} else {
		nodes, err = s.localOnlineNodes(ctx)
	}
	if err != nil {
		return nil, err
	}
	byProduct := map[uint]int{}
	byLicense := map[uint]int{}
	for _, item := range nodes {
		byProduct[item.ProductID]++
		byLicense[item.LicenseID]++
	}
	return &OnlineSummaryData{
		TotalOnline: len(nodes),
		Nodes:       nodes,
		ByProduct:   onlineCounts(byProduct),
		ByLicense:   onlineCounts(byLicense),
	}, nil
}

func onlineCounts(values map[uint]int) []OnlineCountData {
	counts := make([]OnlineCountData, 0, len(values))
	for id, count := range values {
		counts = append(counts, OnlineCountData{Key: uintToString(id), Count: count})
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].Key < counts[j].Key })
	return counts
}

func (s *MonitorService) localOnlineNodes(ctx context.Context) ([]OnlineNodeData, error) {
	s.rt.monitor().ExpireDue()
	snapshot := s.rt.stat().Snapshot()

	// Resolve names in batches so online stats contain only stable internal IDs.
	deviceCodes := make(map[uint]string)
	var nodeIDs []uint
	for _, item := range snapshot {
		if _, seen := deviceCodes[item.NodeID]; !seen {
			nodeIDs = append(nodeIDs, item.NodeID)
			deviceCodes[item.NodeID] = ""
		}
	}
	for len(nodeIDs) > 0 {
		n := min(len(nodeIDs), 500)
		var batch []model.Node
		if err := s.rt.db().WithContext(ctx).Select("id", "device_code").Where("id IN ?", nodeIDs[:n]).Find(&batch).Error; err != nil {
			return nil, WrapInternal("get online nodes failed", err)
		}
		for _, node := range batch {
			deviceCodes[node.ID] = node.DeviceCode
		}
		nodeIDs = nodeIDs[n:]
	}

	nodes := make([]OnlineNodeData, 0, len(snapshot))
	for _, item := range snapshot {
		nodes = append(nodes, OnlineNodeData{
			ProductID:  item.ProductID,
			NodeID:     item.NodeID,
			DeviceCode: deviceCodes[item.NodeID],
			LicenseID:  item.LicenseID,
		})
	}
	return nodes, nil
}

func (s *MonitorService) ListNodeHeartbeats(ctx context.Context, limit int) ([]NodeHeartbeatData, error) {
	return s.ListNodeHeartbeatsPage(ctx, limit, 0)
}

func (s *MonitorService) ListNodeHeartbeatsPage(ctx context.Context, limit int, offset int) ([]NodeHeartbeatData, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	query := s.rt.db().WithContext(ctx).
		Order("last_seen_at IS NULL ASC, last_seen_at DESC, id DESC").
		Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}

	var nodes []model.Node
	if err := query.Find(&nodes).Error; err != nil {
		return nil, WrapInternal("list node heartbeats failed", err)
	}

	data := make([]NodeHeartbeatData, 0, len(nodes))
	for i := range nodes {
		data = append(data, NodeHeartbeatData{
			ID:         nodes[i].ID,
			DeviceCode: nodes[i].DeviceCode,
			Status:     nodes[i].Status,
			LastSeenAt: nodes[i].LastSeenAt,
			OnlineAt:   nodes[i].OnlineAt,
			OfflineAt:  nodes[i].OfflineAt,
		})
	}
	return data, nil
}
