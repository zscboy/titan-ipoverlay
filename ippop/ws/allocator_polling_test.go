package ws

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"titan-ipoverlay/ippop/model"
	"titan-ipoverlay/ippop/socks5"
)

type mockPollingSource struct {
	mu            sync.Mutex
	acquireCount  int32
	releaseCount  int32
	tunnels       map[string]*Tunnel
	releasedIPs   []string
	releasedNodes []string
	pollingNodes  []*Tunnel
	pollingIdx    int
}

func newMockPollingSource() *mockPollingSource {
	return &mockPollingSource{
		tunnels: make(map[string]*Tunnel),
	}
}

func (m *mockPollingSource) addTunnel(id, ip string) *Tunnel {
	return m.addTunnelWithRegion(id, ip, "")
}

func (m *mockPollingSource) addTunnelWithRegion(id, ip, region string) *Tunnel {
	m.mu.Lock()
	defer m.mu.Unlock()
	tun := &Tunnel{
		opts: &TunOptions{
			Id:     id,
			IP:     ip,
			Region: region,
		},
	}
	m.tunnels[id] = tun
	m.pollingNodes = append(m.pollingNodes, tun)
	return tun
}

func (m *mockPollingSource) removeTunnel(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tunnels, id)
}

func (m *mockPollingSource) AcquireExclusiveNode(ctx context.Context, criteria AllocationCriteria) (string, *Tunnel, error) {
	return "", nil, nil
}

func (m *mockPollingSource) ReleaseExclusiveNodes(nodeIDs []string, ips []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	atomic.AddInt32(&m.releaseCount, int32(len(nodeIDs)+len(ips)))
	m.releasedNodes = append(m.releasedNodes, nodeIDs...)
	m.releasedIPs = append(m.releasedIPs, ips...)
}

func (m *mockPollingSource) GetLocalTunnel(nodeID string) *Tunnel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tunnels[nodeID]
}

func (m *mockPollingSource) SwitchNodeForUser(user *model.User) error { return nil }

func (m *mockPollingSource) AcquirePollingNode(region string) (string, *Tunnel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if region != "" {
		var matched []*Tunnel
		for _, t := range m.pollingNodes {
			if t.opts.Region == region {
				matched = append(matched, t)
			}
		}
		if len(matched) == 0 {
			return "", nil, fmt.Errorf("no available IPs in region %q for polling", region)
		}
		tun := matched[m.pollingIdx%len(matched)]
		m.pollingIdx++
		atomic.AddInt32(&m.acquireCount, 1)
		return tun.opts.IP, tun, nil
	}

	if len(m.pollingNodes) == 0 {
		return "", nil, fmt.Errorf("no polling nodes available")
	}
	tun := m.pollingNodes[m.pollingIdx%len(m.pollingNodes)]
	m.pollingIdx++
	atomic.AddInt32(&m.acquireCount, 1)
	return tun.opts.IP, tun, nil
}

// 1. 测试未带 session 的请求：创建 isEphemeral 会话，连接关闭时立即释放且不归还 IP
func TestPollingAllocator_EphemeralSession(t *testing.T) {
	src := newMockPollingSource()
	src.addTunnel("node-poll-1", "10.0.1.1")
	sm := NewSessionManager(src, 30*time.Second)
	alloc := NewPollingAllocator(sm, src)

	user := &model.User{UserName: "test_poll_user"}
	target := &socks5.SocksTargetInfo{
		Username: "test_poll_user",
		Session:  "", // 无 session
	}

	tun, sess, err := alloc.Allocate(user, target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tun == nil || tun.opts.Id != "node-poll-1" {
		t.Fatalf("expected node-poll-1, got %v", tun)
	}
	if sess == nil {
		t.Fatalf("expected non-nil UserSession")
	}
	if !sess.isEphemeral {
		t.Fatalf("expected sess.isEphemeral to be true")
	}
	if sess.isExclusive {
		t.Fatalf("expected sess.isExclusive to be false")
	}
	if atomic.LoadInt32(&sess.connectCount) != 1 {
		t.Fatalf("expected connectCount=1, got %d", sess.connectCount)
	}

	// 模拟连接关闭
	sm.Decrement(sess)

	// 验证：连接归零后不调用 ReleaseExclusiveNodes
	if atomic.LoadInt32(&src.releaseCount) != 0 {
		t.Fatalf("expected releaseCount=0 for ephemeral polling session, got %d", src.releaseCount)
	}
}

// 2. 测试带 session 的请求：粘性绑定、并发安全、过期清理不归还 IP
func TestPollingAllocator_StickySession(t *testing.T) {
	src := newMockPollingSource()
	src.addTunnel("node-poll-1", "10.0.1.1")
	src.addTunnel("node-poll-2", "10.0.1.2")
	sm := NewSessionManager(src, 10*time.Millisecond)
	alloc := NewPollingAllocator(sm, src)

	user := &model.User{UserName: "test_sticky_user"}
	target := &socks5.SocksTargetInfo{
		Username: "test_sticky_user",
		Session:  "sess-poll-100",
		SessTime: 10 * time.Millisecond,
	}

	// 首次分配
	tun1, sess1, err := alloc.Allocate(user, target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sess1.isEphemeral {
		t.Fatalf("expected sticky session, got isEphemeral=true")
	}
	if sess1.isExclusive {
		t.Fatalf("expected isExclusive=false for polling session")
	}

	// 第二次带相同 session 分配，应复用同一个 tunnel 和 session
	tun2, sess2, err := alloc.Allocate(user, target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tun1.opts.Id != tun2.opts.Id {
		t.Fatalf("expected same tunnel %s, got %s", tun1.opts.Id, tun2.opts.Id)
	}
	if sess1 != sess2 {
		t.Fatalf("expected same session instance")
	}
	if atomic.LoadInt32(&sess1.connectCount) != 2 {
		t.Fatalf("expected connectCount=2, got %d", sess1.connectCount)
	}

	// 释放两次连接
	sm.Decrement(sess1)
	sm.Decrement(sess2)
	if atomic.LoadInt32(&sess1.connectCount) != 0 {
		t.Fatalf("expected connectCount=0")
	}

	// 等待过期
	time.Sleep(20 * time.Millisecond)

	// 触发过期清理
	nodes, ips, _ := sm.cleanBatch(10)
	// 验证：cleanBatch 不应收集该非独占会话的节点和 IP
	if len(nodes) != 0 || len(ips) != 0 {
		t.Fatalf("expected no nodes/ips to release, got nodes=%v, ips=%v", nodes, ips)
	}
	// 验证 session 已从 SessionManager 中清理
	if sm.GetSession(user.UserName, target.Session) != nil {
		t.Fatalf("expected session to be cleaned from SessionManager")
	}
	if atomic.LoadInt32(&src.releaseCount) != 0 {
		t.Fatalf("expected releaseCount=0, got %d", src.releaseCount)
	}
}

// 3. 测试节点不可用时直接报错，不进行重分配
func TestPollingAllocator_UnavailableNodeNoReallocation(t *testing.T) {
	src := newMockPollingSource()
	tun := src.addTunnel("node-poll-1", "10.0.1.1")
	sm := NewSessionManager(src, 30*time.Second)
	alloc := NewPollingAllocator(sm, src)

	user := &model.User{UserName: "test_unavail_user"}
	target := &socks5.SocksTargetInfo{
		Username: "test_unavail_user",
		Session:  "sess-poll-unavail",
		SessTime: 30 * time.Second,
	}

	_, sess, err := alloc.Allocate(user, target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sm.Decrement(sess) // 释放连接使 connectCount=0

	// 模拟节点下线
	src.removeTunnel(tun.opts.Id)

	// 再次请求该 session：应直接返回错误，不进行重分配
	_, _, err = alloc.Allocate(user, target)
	if err == nil {
		t.Fatalf("expected error when node is offline, but got nil")
	}
	t.Logf("Got expected error: %v", err)
}

// 4. 测试带 Region 参数的请求
func TestPollingAllocator_WithRegion(t *testing.T) {
	src := newMockPollingSource()
	src.addTunnelWithRegion("node-us-1", "10.0.1.1", "us")
	src.addTunnelWithRegion("node-hk-1", "10.0.2.1", "hk")
	sm := NewSessionManager(src, 30*time.Second)
	alloc := NewPollingAllocator(sm, src)

	user := &model.User{UserName: "test_region_user"}
	targetUS := &socks5.SocksTargetInfo{
		Username: "test_region_user",
		Region:   "us",
	}

	tun, sess, err := alloc.Allocate(user, targetUS)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tun.opts.Id != "node-us-1" {
		t.Fatalf("expected node-us-1, got %s", tun.opts.Id)
	}
	sm.Decrement(sess)

	// 请求不存在的 region
	targetJP := &socks5.SocksTargetInfo{
		Username: "test_region_user",
		Region:   "jp",
	}
	_, _, err = alloc.Allocate(user, targetJP)
	if err == nil {
		t.Fatalf("expected error for non-existent region jp, but got nil")
	}
}
