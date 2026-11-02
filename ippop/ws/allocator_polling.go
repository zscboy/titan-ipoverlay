package ws

import (
	"fmt"
	"sync/atomic"
	"titan-ipoverlay/ippop/model"
	"titan-ipoverlay/ippop/socks5"

	"github.com/golang/groupcache/singleflight"
)

// PollingAllocator implements NodeAllocator for Polling mode.
type PollingAllocator struct {
	sm     *SessionManager
	source NodeSource
	sf     singleflight.Group
}

func NewPollingAllocator(sm *SessionManager, source NodeSource) *PollingAllocator {
	return &PollingAllocator{
		sm:     sm,
		source: source,
	}
}

func (a *PollingAllocator) Allocate(user *model.User, target *socks5.SocksTargetInfo) (*Tunnel, *UserSession, error) {
	region := ""
	if target != nil {
		region = target.Region
	}

	// 1. 无 session 请求：创建 isEphemeral 临时会话，连接关闭时立即释放
	if target == nil || target.Session == "" {
		exitIP, tun, err := a.source.AcquirePollingNode(region)
		if err != nil {
			return nil, nil, err
		}

		sess := &UserSession{
			username:    user.UserName,
			deviceID:    tun.opts.Id,
			exitIP:      exitIP,
			isEphemeral: true,
			isExclusive: false,
		}
		atomic.StoreInt32(&sess.connectCount, 1)
		a.sm.ephemeralIPs.inc(user.UserName)
		return tun, sess, nil
	}

	// 2. 带 session 请求：
	// Fast Path: 查询并激活已有会话
	sess, tun := a.sm.GetAndActivate(user.UserName, target.Session)
	if sess != nil {
		if tun == nil {
			// 该 session 绑定的节点不可用或错误数超限，非独占模式不进行自动重分配，需用户更换 session
			return nil, nil, fmt.Errorf("session %s tunnel %s is unavailable, please switch session", target.Session, sess.deviceID)
		}
		return tun, sess, nil
	}

	// Slow Path: session 不存在，使用 singleflight 避免并发重复分配
	sfKey := user.UserName + ":" + target.Session
	val, err := a.sf.Do(sfKey, func() (interface{}, error) {
		// Double-Check 避免并发请求已创建会话
		doubleSess := a.sm.GetSession(user.UserName, target.Session)
		if doubleSess != nil {
			return doubleSess, nil
		}

		exitIP, newTun, err := a.source.AcquirePollingNode(region)
		if err != nil {
			return nil, err
		}

		// 创建非独占会话（isExclusive = false）
		newSess := a.sm.Create(user.UserName, target.Session, newTun.opts.Id, exitIP, target.SessTime, false)
		return newSess, nil
	})

	if err != nil {
		return nil, nil, err
	}

	allocatedSess := val.(*UserSession)
	tun = a.source.GetLocalTunnel(allocatedSess.deviceID)
	if tun == nil || allocatedSess.GetErrorCount() >= a.sm.maxErrorCount {
		return nil, nil, fmt.Errorf("session %s tunnel %s is unavailable, please switch session", target.Session, allocatedSess.deviceID)
	}

	a.sm.Activate(allocatedSess)
	return tun, allocatedSess, nil
}
