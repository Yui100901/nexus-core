package monitor

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

//
// @Author yfy2001
// @Date 2026/1/31 16 52
//

// OnlineNodeKey contains only internal IDs. It must never contain a device code or credential.
type OnlineNodeKey struct {
	ProductID uint
	NodeID    uint
	LicenseID uint
}

func NewOnlineNodeKey(productID, nodeID, licenseID uint) *OnlineNodeKey {
	return &OnlineNodeKey{ProductID: productID, NodeID: nodeID, LicenseID: licenseID}
}

func From(key string) (*OnlineNodeKey, error) {
	parts := strings.Split(key, "|")
	var ids [3]uint
	if len(parts) != len(ids) {
		return nil, fmt.Errorf("invalid online ID format")
	}
	for i, part := range parts {
		id, err := strconv.ParseUint(part, 10, strconv.IntSize)
		if err != nil || id == 0 || part[0] == '0' {
			return nil, fmt.Errorf("invalid online ID")
		}
		ids[i] = uint(id)
	}
	return NewOnlineNodeKey(ids[0], ids[1], ids[2]), nil
}

func (k *OnlineNodeKey) Key() string {
	return fmt.Sprintf("%d|%d|%d", k.ProductID, k.NodeID, k.LicenseID)
}

type OnlineStat struct {
	mu        sync.Mutex
	onlineMap map[string]*OnlineNodeKey
	occupied  map[[2]uint]int
}

func NewOnlineStat() *OnlineStat {
	return &OnlineStat{
		occupied:  make(map[[2]uint]int),
		onlineMap: make(map[string]*OnlineNodeKey),
	}
}

func (s *OnlineStat) AddOnlineNode(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.onlineMap[id]; ok {
		return
	}
	onlineNodeKey, err := From(id)
	if err != nil {
		return
	}
	s.onlineMap[id] = onlineNodeKey
	s.occupied[[2]uint{onlineNodeKey.ProductID, onlineNodeKey.LicenseID}]++
}

func (s *OnlineStat) HasOnlineNode(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.onlineMap[id]
	return ok
}

func (s *OnlineStat) RemoveOnlineNode(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n, ok := s.onlineMap[id]; ok {
		delete(s.onlineMap, id)
		scope := [2]uint{n.ProductID, n.LicenseID}
		if s.occupied[scope] <= 1 {
			delete(s.occupied, scope)
		} else {
			s.occupied[scope]--
		}
	}
}

func (s *OnlineStat) Snapshot() []OnlineNodeKey {
	s.mu.Lock()
	defer s.mu.Unlock()

	nodes := make([]OnlineNodeKey, 0, len(s.onlineMap))
	for _, onlineNodeKey := range s.onlineMap {
		nodes = append(nodes, *onlineNodeKey)
	}
	return nodes
}

func (s *OnlineStat) CountByProduct(productID uint) int {
	count := 0
	for _, onlineNodeKey := range s.Snapshot() {
		if onlineNodeKey.ProductID == productID {
			count++
		}
	}
	return count
}

func (s *OnlineStat) CountByLicense(licenseID uint) int {
	count := 0
	for _, onlineNodeKey := range s.Snapshot() {
		if onlineNodeKey.LicenseID == licenseID {
			count++
		}
	}
	return count
}

// GetConcurrentByLicenseForProduct 获取许可证下某个产品并发使用情况
func (s *OnlineStat) GetConcurrentByLicenseForProduct(licenseID uint, productID uint) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.occupied[[2]uint{productID, licenseID}]
}

// CountOtherSeats returns the number of seats in the same allocation excluding this node.
func (s *OnlineStat) CountOtherSeats(key *OnlineNodeKey) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := s.occupied[[2]uint{key.ProductID, key.LicenseID}]
	if _, exists := s.onlineMap[key.Key()]; exists {
		count--
	}
	return count
}

// GetOnlineLicense 获取所有许可证的在线情况
func (s *OnlineStat) GetOnlineLicense(licenseID uint) map[string]struct{} {
	m := map[string]struct{}{}
	for _, onlineNodeKey := range s.Snapshot() {
		if onlineNodeKey.LicenseID == licenseID {
			m[onlineNodeKey.Key()] = struct{}{}
		}
	}
	return m
}

func (s *OnlineStat) OnNodeStateChange(node *Node, from, to NodeState) {
	switch to {
	case StateOnline:
		s.AddOnlineNode(node.ID)
	case StateOffline, StateRemoved:
		s.RemoveOnlineNode(node.ID)
	}
}
