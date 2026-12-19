package monitor

import (
	"container/heap"
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

//
// @Author yfy2001
// @Date 2026/1/31 12:08
//

// -----------------------------
// Node 状态机
// -----------------------------

type NodeState int

func (s NodeState) StateCode() int {
	return int(s)
}

const (
	StateInit NodeState = iota
	StateOnline
	StateOffline
	StateRemoved
)

func (s NodeState) String() string {
	switch s {
	case StateInit:
		return "Init"
	case StateOnline:
		return "Online"
	case StateOffline:
		return "Offline"
	case StateRemoved:
		return "Removed"
	default:
		return "Unknown"
	}
}

// Node 表示一个被监控的节点。
type Node struct {
	ID            string
	Timeout       time.Duration
	joinedAt      time.Time
	lastHeartbeat time.Time
	expiresAt     time.Time

	index int // heap 内部使用
	state NodeState
}

func NewNode(id string, timeout time.Duration) *Node {
	now := time.Now()
	return &Node{
		ID:            id,
		Timeout:       timeout,
		joinedAt:      now,
		lastHeartbeat: now,
		expiresAt:     now.Add(timeout),
		index:         -1,
		state:         StateInit,
	}
}

func (n *Node) Heartbeat() {
	n.lastHeartbeat = time.Now()
	if !n.lastHeartbeat.Before(n.expiresAt) {
		n.joinedAt = n.lastHeartbeat
	}
	n.expiresAt = n.lastHeartbeat.Add(n.Timeout)
}

func (n *Node) ExpireTime() time.Time {
	return n.expiresAt
}

func (n *Node) IsOnline() bool {
	return time.Now().Before(n.expiresAt)
}

func (n *Node) Remaining() time.Duration {
	return time.Until(n.expiresAt)
}

// -----------------------------
// NodeHeap 实现最小堆
// -----------------------------

type NodeHeap []*Node

func (h *NodeHeap) Len() int           { return len(*h) }
func (h *NodeHeap) Less(i, j int) bool { return (*h)[i].ExpireTime().Before((*h)[j].ExpireTime()) }
func (h *NodeHeap) Swap(i, j int) {
	(*h)[i], (*h)[j] = (*h)[j], (*h)[i]
	(*h)[i].index = i
	(*h)[j].index = j
}
func (h *NodeHeap) Push(x interface{}) {
	n := x.(*Node)
	n.index = len(*h)
	*h = append(*h, n)
}
func (h *NodeHeap) Pop() interface{} {
	old := *h
	n := len(old)
	node := old[n-1]
	node.index = -1
	old[n-1] = nil
	*h = old[:n-1]
	return node
}

// -----------------------------
// Collector 接口
// -----------------------------

// Collectors run synchronously while the monitor is locked. They must not
// perform I/O or call back into the monitor.
type StatCollector interface {
	OnNodeStateChange(node *Node, from, to NodeState)
}

type Monitor struct {
	mu      sync.Mutex
	nodeMap map[string]*Node
	heap    *NodeHeap

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	cleanupInterval time.Duration
	maxOffline      time.Duration

	Stat StatCollector

	wake chan struct{} // Re-read the next deadline after a heap change.
}

func NewMonitor(c StatCollector) *Monitor {
	h := &NodeHeap{}
	heap.Init(h)
	ctx, cancel := context.WithCancel(context.Background())

	return &Monitor{
		nodeMap:         make(map[string]*Node),
		heap:            h,
		ctx:             ctx,
		cancel:          cancel,
		cleanupInterval: 10 * time.Minute,
		maxOffline:      1 * time.Hour,
		Stat:            c,
		wake:            make(chan struct{}, 1),
	}
}

func (m *Monitor) SetCollector(c StatCollector) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Stat = c
}

// -----------------------------
// 状态变更（核心）
// -----------------------------

func (m *Monitor) changeState(node *Node, newState NodeState) {
	if node.state == newState {
		return
	}

	old := node.state
	node.state = newState

	// Seat availability must not depend on delivery through a lossy queue.
	if m.Stat != nil {
		m.Stat.OnNodeStateChange(node, old, newState)
	}
}

func (m *Monitor) wakeExpiryLoop() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// HeartBeat records a committed heartbeat. Only online nodes live in the
// deadline heap. A retained offline record must be enqueued again.
func (m *Monitor) HeartBeat(id string, timeout time.Duration) {
	m.HeartBeatUntil(id, timeout, nil)
}

// HeartBeatUntil caps the idle timeout at an absolute authorization deadline.
// Keep the full timeout so early renewal never fabricates a fresh heartbeat.
func (m *Monitor) HeartBeatUntil(id string, timeout time.Duration, until *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	node := m.nodeMap[id]
	if node == nil {
		node = NewNode(id, timeout)
		m.nodeMap[id] = node
	} else {
		node.Timeout = timeout
		node.Heartbeat()
	}
	if until != nil && until.Before(node.expiresAt) {
		node.expiresAt = *until
	}
	if node.index < 0 {
		heap.Push(m.heap, node)
	} else {
		heap.Fix(m.heap, node.index)
	}
	m.changeState(node, StateOnline)
	m.offlineCheck()
	if node.index == 0 {
		m.wakeExpiryLoop()
	}
}

// UpdateLicenseDeadline runs after a committed renewal while admissions are
// blocked. Expire the old term first, so a repurchase cannot revive its seats.
func (m *Monitor) UpdateLicenseDeadline(licenseID uint, until *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offlineCheck()
	for id, node := range m.nodeMap {
		if node.index < 0 {
			continue
		}
		key, err := From(id)
		if err != nil || key.LicenseID != licenseID {
			continue
		}
		deadline := node.lastHeartbeat.Add(node.Timeout)
		if until != nil && until.Before(deadline) {
			deadline = *until
		}
		if !node.expiresAt.Equal(deadline) {
			node.expiresAt = deadline
			heap.Fix(m.heap, node.index)
		}
	}
	m.offlineCheck()
	m.wakeExpiryLoop()
}

// ExpireDue also runs before admission so an already expired seat is available
// even when the timer goroutine has not run yet.
func (m *Monitor) ExpireDue() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offlineCheck()
}

func (m *Monitor) offlineCheck() {
	now := time.Now()
	for m.heap.Len() > 0 && !(*m.heap)[0].expiresAt.After(now) {
		node := heap.Pop(m.heap).(*Node)
		m.changeState(node, StateOffline)
	}
}

// Only the retained map entry remains after expiry. A live or replaced
// record must not be removed by cleanup of an earlier session.
func (m *Monitor) deathCheck(id string, n *Node, now time.Time) {
	if n.state != StateOffline || m.nodeMap[id] != n || now.Before(n.expiresAt.Add(m.maxOffline)) {
		return
	}
	delete(m.nodeMap, id)
	m.changeState(n, StateRemoved)
}

// EnforceLicenseLimit runs after the quota change commits, while admission is
// blocked. Keep the oldest uninterrupted leases, regardless of refresh order.
func (m *Monitor) EnforceLicenseLimit(licenseID uint, limit int) {
	if limit <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offlineCheck()
	type seat struct {
		node   *Node
		nodeID uint
	}
	var seats []seat
	for _, node := range *m.heap {
		key, err := From(node.ID)
		if err == nil && key.LicenseID == licenseID {
			seats = append(seats, seat{node, key.NodeID})
		}
	}
	if len(seats) <= limit {
		return
	}
	sort.Slice(seats, func(i, j int) bool {
		a, b := seats[i], seats[j]
		if a.node.joinedAt.Equal(b.node.joinedAt) {
			return a.nodeID < b.nodeID
		}
		return a.node.joinedAt.Before(b.node.joinedAt)
	})
	for _, excess := range seats[limit:] {
		m.remove(excess.node)
	}
	m.wakeExpiryLoop()
}

func (m *Monitor) remove(node *Node) {
	if node.index >= 0 {
		heap.Remove(m.heap, node.index)
	}
	delete(m.nodeMap, node.ID)
	m.changeState(node, StateRemoved)
}

// ReleaseMatching invalidates only the affected bindings after a committed
// administrative change. Match must not block or call back into the monitor.
func (m *Monitor) ReleaseMatching(match func(*OnlineNodeKey) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, node := range m.nodeMap {
		key, err := From(id)
		if err != nil || !match(key) {
			continue
		}
		m.remove(node)
	}
	m.wakeExpiryLoop()
}

func (m *Monitor) Start() {
	m.wg.Add(2)
	go m.expiryLoop()
	go m.cleanupLoop()
}

func (m *Monitor) expiryLoop() {
	defer m.wg.Done()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		m.mu.Lock()
		m.offlineCheck()
		var deadline <-chan time.Time
		if m.heap.Len() > 0 {
			timer.Reset((*m.heap)[0].Remaining())
			deadline = timer.C
		} else {
			timer.Stop()
		}
		m.mu.Unlock()

		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
		case <-deadline:
		}
	}
}

func (m *Monitor) cleanupLoop() {
	defer m.wg.Done()

	ticker := time.NewTicker(m.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.mu.Lock()
			m.offlineCheck()
			now := time.Now()
			for id, node := range m.nodeMap {
				m.deathCheck(id, node, now)
			}
			m.mu.Unlock()
		}
	}
}

func (m *Monitor) Stop() {
	m.cancel()
	m.wg.Wait()
	fmt.Println("Monitor stopped gracefully")
}

// -----------------------------
// 查询接口
// -----------------------------

func (m *Monitor) GetOnlineNodes() []Node {
	m.mu.Lock()
	defer m.mu.Unlock()

	nodes := make([]Node, 0, len(m.nodeMap))
	for _, node := range m.nodeMap {
		if node.state == StateOnline {
			nodes = append(nodes, *node)
		}
	}
	return nodes
}

func (m *Monitor) GetOfflineNodes() []Node {
	m.mu.Lock()
	defer m.mu.Unlock()

	nodes := make([]Node, 0, len(m.nodeMap))
	for _, node := range m.nodeMap {
		if node.state == StateOffline {
			nodes = append(nodes, *node)
		}
	}
	return nodes
}

var GlobalStat = NewOnlineStat()
var GlobalMonitor = NewMonitor(GlobalStat)
