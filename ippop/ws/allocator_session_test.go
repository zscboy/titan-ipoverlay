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

type mockAllocSource struct {
	mu           sync.Mutex
	acquireCount int32
	releaseCount int32
	tunnels      map[string]*Tunnel
	releasedIPs  []string
	releasedNodes []string
}

func newMockAllocSource() *mockAllocSource {
	return &mockAllocSource{
		tunnels: make(map[string]*Tunnel),
	}
}

func (m *mockAllocSource) addTunnel(id, ip string) *Tunnel {
	m.mu.Lock()
	defer m.mu.Unlock()
	tun := &Tunnel{
		opts: &TunOptions{
			Id: id,
			IP: ip,
		},
	}
	m.tunnels[id] = tun
	return tun
}

func (m *mockAllocSource) AcquireExclusiveNode(ctx context.Context, criteria AllocationCriteria) (string, *Tunnel, error) {
	num := atomic.AddInt32(&m.acquireCount, 1)
	nodeID := fmt.Sprintf("node-%d", num)
	exitIP := fmt.Sprintf("10.0.0.%d", num)
	tun := m.addTunnel(nodeID, exitIP)
	// 模拟慢速 I/O
	time.Sleep(10 * time.Millisecond)
	return exitIP, tun, nil
}

func (m *mockAllocSource) ReleaseExclusiveNodes(nodeIDs []string, ips []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	atomic.AddInt32(&m.releaseCount, int32(len(nodeIDs)+len(ips)))
	m.releasedNodes = append(m.releasedNodes, nodeIDs...)
	m.releasedIPs = append(m.releasedIPs, ips...)
}

func (m *mockAllocSource) GetLocalTunnel(nodeID string) *Tunnel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tunnels[nodeID]
}

func (m *mockAllocSource) SwitchNodeForUser(user *model.User) error      { return nil }
func (m *mockAllocSource) AcquirePollingNode(region string) (string, *Tunnel, error) { return "", nil, nil }

// TestConcurrentAllocateSameSession 测试相同 SessionID 高并发创建
func TestConcurrentAllocateSameSession(t *testing.T) {
	src := newMockAllocSource()
	sm := NewSessionManager(src, 30*time.Second)
	alloc := NewSessionAllocator(sm, src)

	concurrency := 20
	var wg sync.WaitGroup
	wg.Add(concurrency)

	tunnels := make([]*Tunnel, concurrency)
	sessions := make([]*UserSession, concurrency)
	errors := make([]error, concurrency)

	user := &model.User{UserName: "test_user"}
	target := &socks5.SocksTargetInfo{
		Username: "test_user",
		Session:  "sess-concurrent-1",
		SessTime: 30 * time.Second,
	}

	for i := 0; i < concurrency; i++ {
		idx := i
		go func() {
			defer wg.Done()
			tun, sess, err := alloc.Allocate(user, target)
			tunnels[idx] = tun
			sessions[idx] = sess
			errors[idx] = err
		}()
	}

	wg.Wait()

	// 1. 验证所有请求都成功
	for i := 0; i < concurrency; i++ {
		if errors[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errors[i])
		}
	}

	// 2. 验证并发请求只申请了 1 次独占节点 (SingleFlight 成功合并)
	if atomic.LoadInt32(&src.acquireCount) != 1 {
		t.Fatalf("expected exactly 1 node acquisition, got %d", src.acquireCount)
	}

	// 3. 验证所有协程拿到的是同一个 Session 和同一个 Tunnel (会话粘性)
	firstSess := sessions[0]
	firstTun := tunnels[0]
	for i := 1; i < concurrency; i++ {
		if sessions[i] != firstSess {
			t.Fatalf("goroutine %d got different session", i)
		}
		if tunnels[i] != firstTun {
			t.Fatalf("goroutine %d got different tunnel", i)
		}
	}

	// 4. 验证引用计数正好等于并发数
	if count := atomic.LoadInt32(&firstSess.connectCount); count != int32(concurrency) {
		t.Fatalf("expected connectCount to be %d, got %d", concurrency, count)
	}

	// 5. 模拟各连接结束释放 Decrement
	for i := 0; i < concurrency; i++ {
		sm.Decrement(firstSess)
	}

	// 6. 验证引用计数已归零并挂入 idleList
	if count := atomic.LoadInt32(&firstSess.connectCount); count != 0 {
		t.Fatalf("expected connectCount to be 0 after all decrements, got %d", count)
	}
	if firstSess.idleElement == nil {
		t.Fatalf("expected session to be in idleList after connectCount reaches 0")
	}
}

// TestReallocationProtectionAgainstCleaner 测试重分配期间防止被 cleanerTask 误删
func TestReallocationProtectionAgainstCleaner(t *testing.T) {
	src := newMockAllocSource()
	// 设置极短的过期时间 5ms
	sm := NewSessionManager(src, 5*time.Millisecond)
	alloc := NewSessionAllocator(sm, src)

	user := &model.User{UserName: "test_user"}
	target := &socks5.SocksTargetInfo{
		Username: "test_user",
		Session:  "sess-realloc-1",
		SessTime: 5 * time.Millisecond,
	}

	// 1. 初始分配
	tun, sess, err := alloc.Allocate(user, target)
	if err != nil || tun == nil || sess == nil {
		t.Fatalf("initial allocate failed: %v", err)
	}

	// 2. 连接释放，进入 idleList
	sm.Decrement(sess)
	if sess.idleElement == nil {
		t.Fatalf("expected session in idleList")
	}

	// 3. 模拟节点发生多次错误，超过阈值
	for i := 0; i < int(defaultMaxErrorCount); i++ {
		sess.ReportError()
	}

	// 等待超过过期时间
	time.Sleep(10 * time.Millisecond)

	// 4. 发起重分配
	newTun, newSess, err := alloc.Allocate(user, target)
	if err != nil {
		t.Fatalf("re-allocate failed: %v", err)
	}
	if newSess != sess {
		t.Fatalf("expected re-used session object")
	}
	if newTun == tun {
		t.Fatalf("expected new tunnel assigned")
	}
	if newSess.GetErrorCount() != 0 {
		t.Fatalf("expected error count reset to 0, got %d", newSess.GetErrorCount())
	}

	// 5. 验证旧 IP 已被正确释放且未发生重复释放
	if len(src.releasedIPs) != 1 {
		t.Fatalf("expected exactly 1 IP released, got %d", len(src.releasedIPs))
	}

	// 清理
	sm.Decrement(newSess)
}

// TestCheckAndCleanBatching 测试分批清理机制
func TestCheckAndCleanBatching(t *testing.T) {
	src := newMockAllocSource()
	sm := NewSessionManager(src, 5*time.Millisecond)

	// 创建 25 个已过期的会话
	totalSessions := 25
	for i := 0; i < totalSessions; i++ {
		sessID := fmt.Sprintf("sess-batch-%d", i)
		nodeID := fmt.Sprintf("node-batch-%d", i)
		exitIP := fmt.Sprintf("10.1.0.%d", i)
		sess := sm.Create("user_batch", sessID, nodeID, exitIP, 5*time.Millisecond, true)
		// 挂入 idleList
		sess.disconnectAt = time.Now().Add(-10 * time.Millisecond) // 已过期
		sess.idleElement = sm.idleList.PushBack(sess)
	}

	if sm.SessionLen() != totalSessions {
		t.Fatalf("expected %d sessions, got %d", totalSessions, sm.SessionLen())
	}

	// 批次大小设为 10，测试 cleanBatch
	nodes, ips, hasMore := sm.cleanBatch(10)
	if len(ips) != 10 {
		t.Fatalf("expected 10 ips in first batch, got %d", len(ips))
	}
	if !hasMore {
		t.Fatalf("expected hasMore to be true after 1st batch")
	}

	// 第二批 10 个
	nodes2, ips2, hasMore2 := sm.cleanBatch(10)
	if len(ips2) != 10 {
		t.Fatalf("expected 10 ips in second batch, got %d", len(ips2))
	}
	if !hasMore2 {
		t.Fatalf("expected hasMore to be true after 2nd batch")
	}

	// 第三批 5 个
	nodes3, ips3, hasMore3 := sm.cleanBatch(10)
	if len(ips3) != 5 {
		t.Fatalf("expected 5 ips in third batch, got %d", len(ips3))
	}
	if hasMore3 {
		t.Fatalf("expected hasMore to be false after 3rd batch")
	}

	// 验证所有会话都被清理完毕
	if sm.SessionLen() != 0 {
		t.Fatalf("expected 0 sessions left, got %d", sm.SessionLen())
	}
	_ = nodes
	_ = nodes2
	_ = nodes3
}

