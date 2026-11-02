package ws

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"
	"titan-ipoverlay/ippop/model"
	"titan-ipoverlay/ippop/socks5"
)

// NodeSource defines the capabilities required from the tunnel provider.
type NodeSource interface {
	AcquireExclusiveNode(ctx context.Context, criteria AllocationCriteria) (string, *Tunnel, error)
	ReleaseExclusiveNodes(nodeIDs []string, ips []string)
	GetLocalTunnel(nodeID string) *Tunnel
	SwitchNodeForUser(user *model.User) error
	AcquirePollingNode(region string) (string, *Tunnel, error)
}

// UserSession tracks the binding between a user session and a node.
type UserSession struct {
	username     string
	sessionID    string
	deviceID     string
	exitIP       string
	connectCount int32         // Reference count of active connections
	disconnectAt time.Time     // Time when connectCount became zero
	duration     time.Duration // Session duration from socks5 client
	idleElement  *list.Element // Pointer to the element in SessionManager's idleList
	errorCount   int32         // Cumulative error count
	isEphemeral  bool          // If true, release node immediately when count reaches zero
	isExclusive  bool          // If true, exclusive mode requiring IP/node release to pool
}

func (s *UserSession) ReportError() int32 {
	return atomic.AddInt32(&s.errorCount, 1)
}

func (s *UserSession) ResetError() {
	atomic.StoreInt32(&s.errorCount, 0)
}

func (s *UserSession) GetSessionTime() time.Duration {
	return s.duration
}

func (s *UserSession) GetErrorCount() int32 {
	return atomic.LoadInt32(&s.errorCount)
}

// NodeAllocator is the interface for different node assignment strategies.
type NodeAllocator interface {
	Allocate(user *model.User, target *socks5.SocksTargetInfo) (*Tunnel, *UserSession, error)
}

// AllocatorRegistry manages different allocation strategies based on RouteMode.
type AllocatorRegistry struct {
	lock       sync.RWMutex
	allocators map[model.RouteMode]NodeAllocator
}

func NewAllocatorRegistry() *AllocatorRegistry {
	return &AllocatorRegistry{
		allocators: make(map[model.RouteMode]NodeAllocator),
	}
}

func (r *AllocatorRegistry) Register(mode model.RouteMode, alloc NodeAllocator) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.allocators[mode] = alloc
}

func (r *AllocatorRegistry) Get(mode model.RouteMode) NodeAllocator {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.allocators[mode]
}

// StaticAllocator handles modes where the node is pre-assigned to the user.
type StaticAllocator struct {
	source NodeSource
}

func NewStaticAllocator(source NodeSource) *StaticAllocator {
	return &StaticAllocator{source: source}
}

func (a *StaticAllocator) Allocate(user *model.User, target *socks5.SocksTargetInfo) (*Tunnel, *UserSession, error) {
	// Lazy switch for Timed mode
	if model.RouteMode(user.RouteMode) == model.RouteModeTimed {
		nextTime := user.CalculateNextRouteSwitchTime()
		if time.Now().Unix() >= nextTime {
			_ = a.source.SwitchNodeForUser(user)
		}
	}

	tun := a.source.GetLocalTunnel(user.RouteNodeID)
	if tun != nil {
		return tun, nil, nil
	}

	// Fallback switch if the assigned node is not available locally
	if user.RouteMode != int(model.RouteModeManual) {
		err := a.source.SwitchNodeForUser(user)
		if err != nil {
			return nil, nil, err
		}
	}

	tun = a.source.GetLocalTunnel(user.RouteNodeID)
	return tun, nil, nil
}

type AllocationCriteria struct {
	Region string
}

func criteriaFromTarget(target *socks5.SocksTargetInfo) AllocationCriteria {
	if target == nil {
		return AllocationCriteria{}
	}
	return AllocationCriteria{
		Region: target.Region,
	}
}
