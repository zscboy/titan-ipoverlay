package main

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
)

type SessionEntry struct {
	Backend    BackendInfo
	LastActive int64 // unix timestamp in seconds, updated atomically
}

type Router struct {
	mu          sync.RWMutex
	pools       map[string]*backendPool
	regionPools map[string]*backendPool
	cache       map[sessionKey]*SessionEntry
	timeout     time.Duration
	stopJanitor chan struct{}
}

type sessionKey struct {
	User     string
	Session  string
	Protocol string
	Region   string
}

type backendPool struct {
	backends []BackendInfo
	rrIndex  uint64
}

func NewRouter(backends []BackendInfo, timeout, cleanupInterval time.Duration, regionBackends ...[]BackendInfo) *Router {
	if cleanupInterval <= 0 {
		cleanupInterval = defaultRouterCleanupInterval
	}
	var rBackends []BackendInfo
	if len(regionBackends) > 0 {
		rBackends = regionBackends[0]
	}
	r := &Router{
		pools:       map[string]*backendPool{"": {backends: backends}},
		regionPools: map[string]*backendPool{"": {backends: rBackends}},
		cache:       make(map[sessionKey]*SessionEntry),
		timeout:     timeout,
		stopJanitor: make(chan struct{}),
	}
	for _, backend := range backends {
		pool := r.pools[backend.Type]
		if pool == nil {
			pool = &backendPool{}
			r.pools[backend.Type] = pool
		}
		pool.backends = append(pool.backends, backend)
	}
	for _, backend := range rBackends {
		pool := r.regionPools[backend.Type]
		if pool == nil {
			pool = &backendPool{}
			r.regionPools[backend.Type] = pool
		}
		pool.backends = append(pool.backends, backend)
	}
	go r.startJanitor(cleanupInterval)
	return r
}

func (r *Router) Close() {
	close(r.stopJanitor)
}

func (r *Router) SelectBackend(username, session string) (BackendInfo, error) {
	return r.SelectBackendForProtocol(username, session, "")
}

func (r *Router) HasBackendProtocol(protocol string) bool {
	pool := r.pools[protocol]
	return pool != nil && len(pool.backends) > 0
}

func parseRegion(username string) string {
	idx := strings.Index(username, "-region-")
	if idx == -1 {
		return ""
	}
	part := username[idx+len("-region-"):]
	if dashIdx := strings.Index(part, "-"); dashIdx != -1 {
		return part[:dashIdx]
	}
	return part
}

func (r *Router) pickBackend(protocol, region string) (BackendInfo, error) {
	if region != "" {
		if rPool := r.regionPools[protocol]; rPool != nil && len(rPool.backends) > 0 {
			idx := atomic.AddUint64(&rPool.rrIndex, 1) - 1
			backend := rPool.backends[idx%uint64(len(rPool.backends))]
			logx.Debugf("Router: pickBackend - region %q selected: %s://%s", region, backend.Type, backend.Addr)
			return backend, nil
		}
	}

	pool := r.pools[protocol]
	if pool == nil || len(pool.backends) == 0 {
		return BackendInfo{}, fmt.Errorf("no backends configured for protocol %q", protocol)
	}
	idx := atomic.AddUint64(&pool.rrIndex, 1) - 1
	backend := pool.backends[idx%uint64(len(pool.backends))]
	logx.Debugf("Router: pickBackend - default selected: %s://%s", backend.Type, backend.Addr)
	return backend, nil
}

func (r *Router) SelectBackendForProtocol(username, session, protocol string) (BackendInfo, error) {
	region := parseRegion(username)

	// Case 1: No session -> atomic Round-Robin, no mutex, maximum concurrency
	if session == "" {
		return r.pickBackend(protocol, region)
	}

	// Case 2: Session exists -> maintain exit IP
	realUser := username
	parts := strings.Split(username, "-")
	if len(parts) > 0 {
		realUser = parts[0]
	}
	cacheKey := sessionKey{User: realUser, Session: session, Protocol: protocol, Region: region}

	// 2.1 Read lock check
	r.mu.RLock()
	entry, ok := r.cache[cacheKey]
	if ok {
		atomic.StoreInt64(&entry.LastActive, time.Now().Unix())
		backend := entry.Backend
		r.mu.RUnlock()
		logx.Debugf("Router: SelectBackend - cache hit for user session %v: %s://%s", cacheKey, backend.Type, backend.Addr)
		return backend, nil
	}
	r.mu.RUnlock()

	// 2.2 Cache miss -> acquire Write Lock
	r.mu.Lock()
	defer r.mu.Unlock()

	// 2.3 Double-Checked Locking: concurrent requests with identical key will hit here
	if entry, ok = r.cache[cacheKey]; ok {
		atomic.StoreInt64(&entry.LastActive, time.Now().Unix())
		return entry.Backend, nil
	}

	// 2.4 Only pick and increment round-robin counter when genuinely creating a new session
	candidate, err := r.pickBackend(protocol, region)
	if err != nil {
		return BackendInfo{}, err
	}

	r.cache[cacheKey] = &SessionEntry{
		Backend:    candidate,
		LastActive: time.Now().Unix(),
	}

	logx.Infof("Router: SelectBackend - cache miss for user session %v, assigned and cached: %s://%s", cacheKey, candidate.Type, candidate.Addr)
	return candidate, nil
}

func (r *Router) startJanitor(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.cleanupExpired()
		case <-r.stopJanitor:
			return
		}
	}
}

func (r *Router) cleanupExpired() {
	r.mu.Lock()
	defer r.mu.Unlock()

	nowSec := time.Now().Unix()
	timeoutSec := int64(r.timeout.Seconds())

	for session, entry := range r.cache {
		lastActive := atomic.LoadInt64(&entry.LastActive)
		if nowSec-lastActive > timeoutSec {
			logx.Infof("Router: Session %v expired (idle for %ds), releasing mapping to %s://%s", session, nowSec-lastActive, entry.Backend.Type, entry.Backend.Addr)
			delete(r.cache, session)
		}
	}
}
