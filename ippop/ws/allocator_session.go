package ws

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"titan-ipoverlay/ippop/model"
	"titan-ipoverlay/ippop/socks5"

	"github.com/golang/groupcache/singleflight"
	"github.com/zeromicro/go-zero/core/logx"
)

const (
	defaultMaxErrorCount  = 5
	defaultCleanBatchSize = 100
)

type sessionKey struct {
	username  string
	sessionID string
}

type SessionManager struct {
	lock           sync.RWMutex
	sessions       map[sessionKey]*UserSession
	userIndex      map[string]map[string]*UserSession // username -> sessionID -> session
	idleList       *list.List
	expireDuration time.Duration
	source         NodeSource
	maxErrorCount  int32

	ephemeralIPs ephemeralIPCounter
}

func NewSessionManager(source NodeSource, expire time.Duration) *SessionManager {
	sm := &SessionManager{
		sessions:       make(map[sessionKey]*UserSession),
		userIndex:      make(map[string]map[string]*UserSession),
		idleList:       list.New(),
		expireDuration: expire,
		source:         source,
		maxErrorCount:  defaultMaxErrorCount, // Default threshold
	}
	go sm.cleanerTask()
	return sm
}

func (sm *SessionManager) GetSession(username, sessionID string) *UserSession {
	sm.lock.RLock()
	defer sm.lock.RUnlock()
	return sm.sessions[sessionKey{username, sessionID}]
}

func (sm *SessionManager) SessionLen() int {
	sm.lock.RLock()
	defer sm.lock.RUnlock()
	return len(sm.sessions)
}

func (sm *SessionManager) GetAndActivate(username, sessionID string) (*UserSession, *Tunnel) {
	key := sessionKey{username, sessionID}
	sm.lock.Lock()
	defer sm.lock.Unlock()

	sess, ok := sm.sessions[key]
	if !ok {
		return nil, nil
	}

	// Double check tunnel status and error threshold inside lock
	tun := sm.source.GetLocalTunnel(sess.deviceID)
	if tun == nil || sess.GetErrorCount() >= sm.maxErrorCount {
		return sess, nil
	}

	// Increment ref count and remove from idle list atomically
	atomic.AddInt32(&sess.connectCount, 1)
	if sess.idleElement != nil {
		sm.idleList.Remove(sess.idleElement)
		sess.idleElement = nil
	}

	return sess, tun
}

// TakeForReallocation removes the session immediately from idleList to prevent cleanerTask from collecting it during slow reallocation;
// it also safely extracts and clears the old node/IP under lock to avoid duplicate release (Double Free) and data races (Data Race).
func (sm *SessionManager) TakeForReallocation(sess *UserSession) (oldNode, oldIP string, needRelease bool) {
	sm.lock.Lock()
	defer sm.lock.Unlock()

	// 1. If in idleList, remove immediately to prevent cleanerTask from collecting it as an expired session
	if sess.idleElement != nil {
		sm.idleList.Remove(sess.idleElement)
		sess.idleElement = nil
	}

	// 2. Extract and clear allocation info
	if sess.deviceID != "" || sess.exitIP != "" {
		oldNode = sess.deviceID
		oldIP = sess.exitIP
		sess.deviceID = ""
		sess.exitIP = ""
		needRelease = sess.isExclusive
	}

	return oldNode, oldIP, needRelease
}

// RevertToIdle safely puts the session back into idleList if reallocation failed and there are no active connections.
func (sm *SessionManager) RevertToIdle(sess *UserSession) {
	sm.lock.Lock()
	defer sm.lock.Unlock()

	if atomic.LoadInt32(&sess.connectCount) == 0 && sess.idleElement == nil {
		sess.disconnectAt = time.Now()
		sess.idleElement = sm.idleList.PushBack(sess)
	}
}

// UpdateAllocation safely updates the deviceID and exitIP of a session
func (sm *SessionManager) UpdateAllocation(sess *UserSession, deviceID, exitIP string) {
	sm.lock.Lock()
	defer sm.lock.Unlock()
	sess.deviceID = deviceID
	sess.exitIP = exitIP
}

func (sm *SessionManager) Create(username, sessionID, deviceID, exitIP string, sessionExpireDuration time.Duration, isExclusive bool) *UserSession {
	if sessionExpireDuration == 0 {
		sessionExpireDuration = sm.expireDuration
	}

	key := sessionKey{username, sessionID}
	sess := &UserSession{
		username:    username,
		sessionID:   sessionID,
		deviceID:    deviceID,
		exitIP:      exitIP,
		duration:    sessionExpireDuration,
		isExclusive: isExclusive,
	}

	sm.lock.Lock()
	sm.sessions[key] = sess
	byUser, ok := sm.userIndex[username]
	if !ok {
		byUser = make(map[string]*UserSession)
		sm.userIndex[username] = byUser
	}
	byUser[sessionID] = sess
	sm.lock.Unlock()

	return sess
}

// removeFromUserIndex removes a session from secondary user index, must be called while holding sm.lock write lock
func (sm *SessionManager) removeFromUserIndex(sess *UserSession) {
	byUser, ok := sm.userIndex[sess.username]
	if !ok {
		return
	}
	delete(byUser, sess.sessionID)
	if len(byUser) == 0 {
		delete(sm.userIndex, sess.username)
	}
}

// UserSessionCounts returns a snapshot of active sticky sessions (= exclusive exit IPs) per user,
// used by Prometheus Collector during scrape, with O(user count) complexity.
func (sm *SessionManager) UserSessionCounts() map[string]int {
	sm.lock.RLock()
	defer sm.lock.RUnlock()

	counts := make(map[string]int, len(sm.userIndex))
	for username, byUser := range sm.userIndex {
		counts[username] = len(byUser)
	}
	return counts
}

func (sm *SessionManager) EphemeralIPCounts() map[string]int64 {
	return sm.ephemeralIPs.snapshot()
}

func (sm *SessionManager) Decrement(sess *UserSession) {
	if sess == nil {
		return
	}

	// 1. Atomic decrement reference count
	newCount := atomic.AddInt32(&sess.connectCount, -1)

	// 2. If count reaches zero, enter delayed cleanup queue
	if newCount <= 0 {
		if sess.isEphemeral {
			if sess.isExclusive {
				var nodes []string
				var ips []string
				if sess.exitIP != "" {
					ips = append(ips, sess.exitIP)
				} else {
					nodes = append(nodes, sess.deviceID)
				}
				logx.Infof("SessionManager: immediate release ephemeral session for user %s, device %s", sess.username, sess.deviceID)
				sm.source.ReleaseExclusiveNodes(nodes, ips)
			} else {
				logx.Infof("SessionManager: immediate release ephemeral polling session for user %s, device %s", sess.username, sess.deviceID)
			}
			sm.ephemeralIPs.dec(sess.username)
			return
		}

		sm.lock.Lock()
		defer sm.lock.Unlock()

		// Double check to prevent race conditions
		if atomic.LoadInt32(&sess.connectCount) <= 0 {
			if sess.idleElement == nil {
				sess.disconnectAt = time.Now()
				sess.idleElement = sm.idleList.PushBack(sess)
			} else {
				// Should not happen in theory, but for robustness:
				sm.idleList.MoveToBack(sess.idleElement)
			}
		}
	}
}

// OnSessionIdle and OnSessionActive are now internal or replaced by Decrement.
// onSessionActive is now internal part of GetAndActivate and Activate.
func (sm *SessionManager) Activate(sess *UserSession) {
	sm.lock.Lock()
	defer sm.lock.Unlock()
	atomic.AddInt32(&sess.connectCount, 1)
	if sess.idleElement != nil {
		sm.idleList.Remove(sess.idleElement)
		sess.idleElement = nil
	}
}

func (sm *SessionManager) cleanerTask() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		sm.checkAndClean()
	}
}

func (sm *SessionManager) checkAndClean() {
	for {
		nodesToRelease, ipsToRelease, hasMore := sm.cleanBatch(defaultCleanBatchSize)
		// Call ReleaseExclusiveNodes outside the lock (involves slow I/O such as Redis) to avoid blocking worker goroutines
		if len(nodesToRelease) > 0 || len(ipsToRelease) > 0 {
			sm.source.ReleaseExclusiveNodes(nodesToRelease, ipsToRelease)
		}
		if !hasMore {
			break
		}
		// Briefly yield CPU and lock to prevent tight loop from starving concurrent read/write requests
		time.Sleep(time.Millisecond)
	}
}

func (sm *SessionManager) cleanBatch(batchSize int) (nodesToRelease []string, ipsToRelease []string, hasMore bool) {
	sm.lock.Lock()
	defer sm.lock.Unlock()

	now := time.Now()
	cleanedCount := 0

	nodesToRelease = make([]string, 0, batchSize)
	ipsToRelease = make([]string, 0, batchSize)

	for cleanedCount < batchSize {
		element := sm.idleList.Front()
		if element == nil {
			return nodesToRelease, ipsToRelease, false
		}

		sess := element.Value.(*UserSession)
		// Use per-session duration for expiry
		if now.Sub(sess.disconnectAt) < sess.duration {
			// Since it's ordered by time, if head is not expired, none is.
			return nodesToRelease, ipsToRelease, false
		}

		// Double check connectCount
		if atomic.LoadInt32(&sess.connectCount) == 0 {
			// Perform cleanup
			delete(sm.sessions, sessionKey{sess.username, sess.sessionID})
			sm.removeFromUserIndex(sess)
			sm.idleList.Remove(element)
			sess.idleElement = nil

			// Collect node IDs or IPs for batch release only for exclusive sessions
			if sess.isExclusive {
				if sess.exitIP != "" {
					ipsToRelease = append(ipsToRelease, sess.exitIP)
				} else if sess.deviceID != "" {
					nodesToRelease = append(nodesToRelease, sess.deviceID)
				}
			}
		} else {
			// Should have been removed by Activate, but for safety:
			sm.idleList.Remove(element)
			sess.idleElement = nil
		}
		cleanedCount++
	}

	if cleanedCount > 0 {
		logx.Infof("SessionManager: cleaned batch of %d expired sessions (nodes: %d, ips: %d), cost %v",
			cleanedCount, len(nodesToRelease), len(ipsToRelease), time.Since(now))
	}

	// Check if there are remaining elements and whether the head is expired
	element := sm.idleList.Front()
	if element != nil {
		sess := element.Value.(*UserSession)
		if now.Sub(sess.disconnectAt) >= sess.duration {
			hasMore = true
		}
	}
	return nodesToRelease, ipsToRelease, hasMore
}

// SessionAllocator implements NodeAllocator for Custom mode.
type SessionAllocator struct {
	sm     *SessionManager
	source NodeSource
	sf     singleflight.Group
}

func NewSessionAllocator(sm *SessionManager, source NodeSource) *SessionAllocator {
	return &SessionAllocator{sm: sm, source: source}
}

func (a *SessionAllocator) Allocate(user *model.User, target *socks5.SocksTargetInfo) (*Tunnel, *UserSession, error) {
	criteria := criteriaFromTarget(target)
	if target.Session == "" {
		exitIP, tun, err := a.source.AcquireExclusiveNode(context.Background(), criteria)
		if err != nil {
			return nil, nil, err
		}
		sess := &UserSession{
			username:    user.UserName,
			deviceID:    tun.opts.Id,
			exitIP:      exitIP,
			isEphemeral: true,
			isExclusive: true,
		}
		atomic.StoreInt32(&sess.connectCount, 1)
		a.sm.ephemeralIPs.inc(user.UserName)
		return tun, sess, nil
	}

	// 1. Fast Path: atomically query and activate existing healthy session.
	// GetAndActivate atomically increments ref count and removes from idleList only when tunnel is available and error threshold is not exceeded.
	sess, tun := a.sm.GetAndActivate(user.UserName, target.Session)
	if tun != nil {
		return tun, sess, nil
	}

	// 2. Slow Path: coalesce concurrent new/reallocation requests for the same session to eliminate thundering herd and duplicate allocations.
	sfKey := user.UserName + ":" + target.Session
	val, err := a.sf.Do(sfKey, func() (interface{}, error) {
		// Double-Check: verify if a concurrent goroutine has already created or repaired the session
		doubleSess := a.sm.GetSession(user.UserName, target.Session)
		if doubleSess != nil {
			doubleTun := a.source.GetLocalTunnel(doubleSess.deviceID)
			if doubleTun != nil && doubleSess.GetErrorCount() < a.sm.maxErrorCount {
				return doubleSess, nil
			}

			logx.Infof("SessionManager: session %s for user %s needs re-allocation (errorCount=%d)",
				target.Session, user.UserName, doubleSess.GetErrorCount())

			// Critical protection: remove from idleList immediately to avoid collection by cleanerTask during slow network I/O;
			// also extract and clear old node/IP under lock to prevent concurrent double free and data race.
			oldNode, oldIP, shouldRel := a.sm.TakeForReallocation(doubleSess)
			if shouldRel {
				if oldIP != "" {
					a.source.ReleaseExclusiveNodes(nil, []string{oldIP})
				} else if oldNode != "" {
					a.source.ReleaseExclusiveNodes([]string{oldNode}, nil)
				}
			}
		}

		// Acquire new exclusive node/IP (slow I/O)
		exitIP, newTun, err := a.source.AcquireExclusiveNode(context.Background(), criteria)
		if err != nil {
			if doubleSess != nil {
				a.sm.RevertToIdle(doubleSess)
			}
			return nil, err
		}

		if doubleSess == nil {
			// Create new Session (initial connectCount is 0, not in idleList, do not activate inside)
			doubleSess = a.sm.Create(user.UserName, target.Session, newTun.opts.Id, exitIP, target.SessTime, true)
		} else {
			// Update existing Session and reset error count
			a.sm.UpdateAllocation(doubleSess, newTun.opts.Id, exitIP)
			doubleSess.ResetError()
		}

		return doubleSess, nil
	})

	if err != nil {
		return nil, nil, err
	}

	allocatedSess := val.(*UserSession)

	// 3. Outside SingleFlight: every request (initiator and waiters) atomically increments active reference count once
	a.sm.Activate(allocatedSess)

	tun = a.source.GetLocalTunnel(allocatedSess.deviceID)
	if tun == nil {
		// Defensive fallback: if the newly assigned local tunnel is unavailable, roll back reference count
		a.sm.Decrement(allocatedSess)
		return nil, nil, fmt.Errorf("tunnel node %s unavailable for user %s", allocatedSess.deviceID, user.UserName)
	}

	return tun, allocatedSess, nil
}
