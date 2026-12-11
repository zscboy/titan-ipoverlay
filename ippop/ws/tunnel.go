package ws

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"titan-ipoverlay/ippop/socks5"
	"titan-ipoverlay/ippop/ws/pb"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/zeromicro/go-zero/core/logx"
	"golang.org/x/mod/semver"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	netDelayCount   = 5
	limitRateBurst  = 128 * 1024
	failureCostTime = 600 // 600ms
	waitPongTimeout = 15
	wsWriteTimeout  = 3 * time.Second
)

type TunOptions struct {
	Id      string
	OS      string
	VMAPI   string
	IP      string
	Version string
	// CountryCode string // 国家码，如 "US"
	// seconds
	UDPTimeout        int
	TCPTimeout        int
	DownloadRateLimti int64
	UploadRateLimit   int64
	IsBlacklisted     bool
	LocalIP           string
	Region            string
}

type TrafficStats struct {
	ReadStartTime atomic.Pointer[time.Time]
	ReadDuration  atomic.Int64
	ReadBytes     atomic.Int64

	DataProcessStartTime atomic.Pointer[time.Time]
	DataProcessDuration  atomic.Int64

	WriteDuration atomic.Int64
	WriteBytes    atomic.Int64
}

type DownloadBucketStats struct {
	Count1M    int64 `json:"count_1m"`
	Count5M    int64 `json:"count_5m"`
	Count10M   int64 `json:"count_10m"`
	Count50M   int64 `json:"count_50m"`
	Count100M  int64 `json:"count_100m"`
	Count250M  int64 `json:"count_250m"`
	Count500M  int64 `json:"count_500m"`
	Count1000M int64 `json:"count_1000m"`
	CountMore  int64 `json:"count_more"`
}

// UploadTester handles upload bandwidth test state
type UploadTester struct {
	IsTesting  atomic.Bool
	SessionID  string
	TotalBytes atomic.Uint64
	StartTime  time.Time
	ResultChan chan *pb.UploadTestResult
	Timer      *time.Timer
}

// Tunnel Tunnel
type Tunnel struct {
	conn      *websocket.Conn
	writeLock sync.Mutex
	// transmit is accessed only while writeLock is held.
	transmit transmitBuffers
	waitPong atomic.Int32
	closed   atomic.Bool

	proxys ProxyMap

	opts     *TunOptions
	waitList sync.Map
	tunMgr   *TunnelManager
	ctx      context.Context
	// netDelays   []uint64
	//  bytes/sec
	readLimiter *rate.Limiter
	//  bytes/sec
	writeLimiter    *rate.Limiter
	rateLimiterLock sync.Mutex
	// if socks5 client connect with session
	userSessionID string
	delay         int64
	// This must be performed as a locking operation within addTunnel or swap tunnel
	index int

	trafficStats *TrafficStats

	IdleStartTime *time.Time

	uploadTester *UploadTester

	// QoS: 该节点当前的 Strike 计数 (0-3)
	strikeCount atomic.Uint32

	downloadBuckets sync.Map
}

func newTunnel(conn *websocket.Conn, tunMgr *TunnelManager, opts *TunOptions, ctx context.Context) *Tunnel {
	t := &Tunnel{
		conn:            conn,
		opts:            opts,
		tunMgr:          tunMgr,
		rateLimiterLock: sync.Mutex{},
		trafficStats:    &TrafficStats{},
		ctx:             ctx,
		uploadTester:    &UploadTester{},
	}
	t.setRateLimit(opts.DownloadRateLimti, opts.UploadRateLimit)

	conn.SetPingHandler(func(data string) error {
		t.waitPong.Store(0)

		if err := t.writePong([]byte(data)); err != nil {
			logx.Errorf("Tunnel %s %s writePong error:%s", t.opts.Id, t.opts.IP, err.Error())
		}
		return nil
	})

	conn.SetPongHandler(func(data string) error {
		t.onPong([]byte(data))
		return nil
	})

	return t
}

func (t *Tunnel) version() string {
	return t.opts.Version
}

func (t *Tunnel) setRateLimit(downloadRateLimit, uploadRateLimit int64) {
	t.rateLimiterLock.Lock()
	defer t.rateLimiterLock.Unlock()

	if downloadRateLimit <= 0 {
		t.readLimiter = nil
	} else {
		if t.readLimiter == nil || t.readLimiter.Limit() != rate.Limit(downloadRateLimit) {
			t.readLimiter = rate.NewLimiter(rate.Limit(downloadRateLimit), limitRateBurst)
		}
	}

	if uploadRateLimit <= 0 {
		t.writeLimiter = nil
	} else {
		if t.writeLimiter == nil || t.writeLimiter.Limit() != rate.Limit(uploadRateLimit) {
			t.writeLimiter = rate.NewLimiter(rate.Limit(uploadRateLimit), limitRateBurst)
			logx.Debugf("tun %s new writeLimiter", t.opts.Id)
		}
	}
}

func (t *Tunnel) writePong(msg []byte) error {
	if t.closed.Load() {
		return net.ErrClosed
	}
	if !t.writeLock.TryLock() {
		return nil
	}
	defer t.writeLock.Unlock()

	if t.closed.Load() {
		return net.ErrClosed
	}
	if t.conn == nil {
		return fmt.Errorf("writePong, t.conn == nil, id:%s", t.opts.Id)
	}

	_ = t.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	err := t.conn.WriteMessage(websocket.PongMessage, msg)
	if err != nil {
		t.close()
	}
	return err
}

func (t *Tunnel) writePing(msg []byte) error {
	if t.closed.Load() {
		return net.ErrClosed
	}
	if !t.writeLock.TryLock() {
		return nil
	}
	defer t.writeLock.Unlock()

	if t.closed.Load() {
		return net.ErrClosed
	}
	if t.conn == nil {
		return fmt.Errorf("writePing, t.conn == nil, id:%s", t.opts.Id)
	}

	_ = t.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	err := t.conn.WriteMessage(websocket.PingMessage, msg)
	if err != nil {
		t.close()
	}
	return err
}

func (t *Tunnel) onPong(data []byte) {
	if len(data) != 8 {
		logx.Errorf("Tunnel %s %s Invalid pong data", t.opts.Id, t.opts.IP)
		return
	}

	timestamp := int64(binary.LittleEndian.Uint64(data))
	t.delay = time.Since(time.UnixMicro(timestamp)).Milliseconds()
	// metrics.TunnelDelay.WithLabelValues(t.opts.Id, t.tunMgr.config.GetNodeID()).Set(float64(t.delay))

	t.waitPong.Store(0)
}

// QoSProxy 具有性能统计接口的代理对象
type QoSProxy interface {
	GetPerfStats() *SessionPerfStats
}

func (t *Tunnel) qosMonitor() {
	if !t.tunMgr.config.QoS.EnableBandwidthBlacklist {
		return
	}

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-t.ctx.Done():
			return
		case <-ticker.C:
			if t.closed.Load() {
				return
			}
			t.proxys.Range(func(key, value any) bool {
				proxy, ok := value.(QoSProxy)
				if !ok {
					return true
				}

				stats := proxy.GetPerfStats()
				if stats == nil {
					return true
				}

				// 宽容期跳过监测
				if stats.IsInPatienceWindow() {
					return true
				}

				speedMBps := stats.GetT3SpeedEWMA()
				circuitBreakerMBps := float64(t.tunMgr.config.QoS.CircuitBreakerKbps) / 1024.0

				if speedMBps < circuitBreakerMBps {
					now := time.Now().UnixNano()
					lowStart := stats.lowSpeedStart.Load()
					if lowStart == 0 {
						stats.lowSpeedStart.Store(now)
					} else {
						duration := time.Duration(now - lowStart)
						if duration > 30*time.Second {
							logx.Errorf("QoS: Hard Circuit Breaker triggered for session %s on node %s (Speed: %.2f KBps < %d KBps for 30s)",
								stats.SessionID, t.opts.Id, speedMBps*1024, t.tunMgr.config.QoS.CircuitBreakerKbps)

							// 极端熔断：如果开启了自动黑名单，则拉黑
							t.tunMgr.BlacklistNode(t.opts.IP, t.opts.Id, fmt.Sprintf("Hard Circuit Breaker: Speed %.2fKBps < %dKBps for 30s", speedMBps*1024, t.tunMgr.config.QoS.CircuitBreakerKbps))

							return false // 停止遍历
						}
					}
				} else {
					// 速率恢复，清空监测计时
					stats.lowSpeedStart.Store(0)
				}

				return true
			})
		}
	}
}

func (t *Tunnel) serve() {
	// The single reader owns this buffer. onMessage must finish before reuse.
	var receive receiveBuffer
	go t.qosMonitor()
	for {
		// T1 开始：由 readMessageWithLimitRate 内部精确捕获消息到达时间
		_, message, t1StartTime, t1EndTime, err := t.readMessageWithLimitRate(&receive)
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
				logx.Infof("Tunnel %s %s closed: %v", t.opts.Id, t.opts.IP, err)
			} else if errors.Is(err, net.ErrClosed) {
				logx.Infof("Tunnel %s %s connection closed", t.opts.Id, t.opts.IP)
			} else {
				logx.Errorf("Tunnel %s %s read failed: %v", t.opts.Id, t.opts.IP, err)
			}
			break
		}

		rawMessageSize := int64(len(message))

		// T2 开始：protobuf 解码和消息处理
		err = t.onMessage(message, t1StartTime, t1EndTime, rawMessageSize)
		receive.release()
		if err != nil {
			logx.Errorf("Tunnel %s %s onMessage failed: %v", t.opts.Id, t.opts.IP, err)
		}
	}

	t.close()
}

func (t *Tunnel) onMessage(data []byte, t1StartTime time.Time, t1EndTime time.Time, rawMessageSize int64) error {
	// msg := &pb.Message{}
	// err := proto.Unmarshal(data, msg)
	// if err != nil {
	// 	return err
	// }
	var msgType pb.MessageType
	var sessionIDBytes []byte
	var payload []byte
	// 遍历解码 Protobuf 数据流
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return fmt.Errorf("invalid tag")
		}
		data = data[n:]
		switch num {
		case 1: // type (Varint)
			v, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return fmt.Errorf("invalid varint")
			}
			msgType = pb.MessageType(v)
			data = data[n:]
		case 2: // session_id (Length-delimited string)
			v, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return fmt.Errorf("invalid bytes for session_id")
			}
			sessionIDBytes = v
			data = data[n:]
		case 3: // payload (Length-delimited bytes)
			v, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return fmt.Errorf("invalid bytes for payload")
			}
			// 核心优化：这里是真正的零拷贝，v 直接是指向 data 内部的切片
			payload = v
			data = data[n:]
		default:
			// 跳过未知字段
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return fmt.Errorf("invalid field")
			}
			data = data[n:]
		}
	}

	// Upload tests only need the payload length. Do not copy the session ID
	// or payload, and keep the existing protobuf validation and accounting.
	if msgType == pb.MessageType_UPLOAD_TEST_DATA {
		t.uploadTester.TotalBytes.Add(uint64(len(payload)))
		return nil
	}

	// Own the string: it may be retained by error/logging paths after the
	// receive buffer is reused. Other payload consumers are synchronous,
	// except notifySessionCreateRequest, which clones before handoff.
	sessionID := string(sessionIDBytes)
	switch msgType {
	case pb.MessageType_COMMAND:
		// return t.onControlMessage(msg.GetSessionId(), msg.Payload)
	case pb.MessageType_PROXY_SESSION_CREATE:
		return t.onProxySessionCreateReply(sessionID, payload)
	case pb.MessageType_PROXY_SESSION_DATA:
		return t.onProxySessionDataFromTunnel(sessionID, payload, t1StartTime, t1EndTime, rawMessageSize)
	case pb.MessageType_PROXY_SESSION_CLOSE:
		return t.onProxySessionClose(sessionID)
	case pb.MessageType_PROXY_SESSION_HALF_CLOSE:
		return t.onProxySessionHalfClose(sessionID)
	case pb.MessageType_PROXY_UDP_DATA:
		return t.onProxyUDPDataFromTunnel(sessionID, payload)
	case pb.MessageType_UPLOAD_TEST_REQ:
		return t.onUploadTestRequest(sessionID, payload)
	default:
		logx.Errorf("Tunnel %s %s onMessage, unsupported message type:%d", t.opts.Id, t.opts.IP, msgType)

	}
	return nil
}

func (t *Tunnel) notifySessionCreateRequest(sessionID string, payload []byte) error {
	v, ok := t.waitList.Load(sessionID)
	if !ok || v == nil {
		return fmt.Errorf("Tunnel.onProxySessionCreateReply not found session:%s", sessionID)
	}

	ch := v.(chan []byte)
	select {
	case ch <- bytes.Clone(payload):
	default:
		logx.Errorf("Tunnel %s %s onProxySessionCreateReply: channel full or no listener for session %s", t.opts.Id, t.opts.IP, sessionID)
	}
	return nil
}

func (t *Tunnel) onProxySessionCreateReply(sessionID string, payload []byte) error {
	if !t.isNodeVersionGreatThanV100() {
		return t.notifySessionCreateRequest(sessionID, payload)
	}

	v, ok := t.proxys.Load(sessionID)
	if !ok || v == nil {
		return fmt.Errorf("Tunnel.onProxySessionCreateReply not found session:%s", sessionID)
	}

	reply := &pb.CreateSessionReply{}
	err := proto.Unmarshal(payload, reply)
	if err != nil {
		return fmt.Errorf("can not unmarshal CreateSessionReply:%s", err.Error())
	}

	if reply.Success {
		logx.Debugf("Tunnel %s %s onProxySessionCreateReply, create session %s success", t.opts.Id, t.opts.IP, sessionID)
	} else {
		logx.Errorf("Tunnel %s %s onProxySessionCreateReply, create session %s failed: %s", t.opts.Id, t.opts.IP, sessionID, reply.ErrMsg)
		if v, loaded := t.proxys.LoadAndDelete(sessionID); loaded && v != nil {
			if session, ok := v.(*TCPProxy); ok {
				session.closeByIotClient()
			}
		}
	}
	return nil
}
func (t *Tunnel) onProxySessionClose(sessionID string) error {
	logx.Infof("[ProxySession: %s] Tunnel %s %s onProxySessionClose", sessionID, t.opts.Id, t.opts.IP)
	v, load := t.proxys.LoadAndDelete(sessionID)
	if !load {
		logx.Debugf("[ProxySession: %s] Tunnel %s %s onProxySessionClose, cannot find session", sessionID, t.opts.Id, t.opts.IP)
		return nil
	}

	session := v.(*TCPProxy)
	session.closeByIotClient()
	return nil
}

// onProxySessionHalfClose 处理 Client 发来的半关闭请求
func (t *Tunnel) onProxySessionHalfClose(sessionID string) error {
	v, ok := t.proxys.Load(sessionID)
	if !ok {
		logx.Errorf("Tunnel.onProxySessionHalfClose not found session:%s", sessionID)
		return nil
	}

	proxy := v.(*TCPProxy)
	return proxy.closeWrite()
}

func (t *Tunnel) onProxySessionDataFromTunnel(sessionID string, data []byte, t1StartTime, t1EndTime time.Time, rawMessageSize int64) error {
	v, ok := t.proxys.Load(sessionID)
	if !ok {
		logx.Debugf("Tunnel %s %s onProxySessionDataFromTunnel, can not found session %s", t.opts.Id, t.opts.IP, sessionID)
		t.closeRemoteSession(sessionID)
		return nil
	}

	proxy := v.(*TCPProxy)

	// 记录 T1 统计（Client → IPPop，WebSocket 读取）
	// 使用原始 WebSocket 消息大小（包含 protobuf 编码）
	if proxy.perfStats != nil {
		t1Duration := t1EndTime.Sub(t1StartTime)
		proxy.perfStats.AddT1Read(rawMessageSize, t1Duration)
	}

	// T2 开始时间 = T1 结束时间（WebSocket 读取完成）
	// T2 包括：protobuf 解码、消息路由、查找 session
	// proxy.write() 会记录 T2 和 T3
	return proxy.write(data, t1EndTime)
}

func (t *Tunnel) closeRemoteSession(sessionID string) {
	msg := &pb.Message{}
	msg.Type = pb.MessageType_PROXY_SESSION_CLOSE
	msg.SessionId = sessionID
	msg.Payload = nil

	buf, err := proto.Marshal(msg)
	if err != nil {
		logx.Errorf("Tunnel %s %s closeRemoteSession, EncodeMessage failed:%s", t.opts.Id, t.opts.IP, err.Error())
		return
	}

	if err = t.write(buf); err != nil {
		logx.Errorf("Tunnel %s %s closeRemoteSession, write message to tunnel failed:%s", t.opts.Id, t.opts.IP, err.Error())
	}
}

func (t *Tunnel) onProxyTCPConnClose(sessionID string) {
	logx.Infof("[ProxySession: %s] Tunnel %s %s onProxyTCPConnClose", sessionID, t.opts.Id, t.opts.IP)
	if _, loaded := t.proxys.LoadAndDelete(sessionID); !loaded {
		return // already closed
	}

	msg := &pb.Message{}
	msg.Type = pb.MessageType_PROXY_SESSION_CLOSE
	msg.SessionId = sessionID
	msg.Payload = nil

	buf, err := proto.Marshal(msg)
	if err != nil {
		logx.Errorf("[ProxySession: %s] Tunnel %s %s onProxyConnClose, EncodeMessage failed:%s", sessionID, t.opts.Id, t.opts.IP, err.Error())
		return
	}

	if err = t.write(buf); err != nil {
		logx.Errorf("[ProxySession: %s] Tunnel %s %s onProxyConnClose, write message to tunnel failed:%s", sessionID, t.opts.Id, t.opts.IP, err.Error())
	}
}

// onProxyTCPConnHalfClose 处理 SOCKS5半关闭
func (t *Tunnel) onProxyTCPConnHalfClose(sessionID string) {
	msg := &pb.Message{}
	msg.Type = pb.MessageType_PROXY_SESSION_HALF_CLOSE
	msg.SessionId = sessionID
	msg.Payload = nil

	buf, err := proto.Marshal(msg)
	if err != nil {
		logx.Errorf("Tunnel.onProxyTCPConnHalfClose, EncodeMessage failed:%s", err.Error())
		return
	}

	if err = t.write(buf); err != nil {
		logx.Errorf("Tunnel.onProxyTCPConnHalfClose, write message to tunnel failed:%s", err.Error())
	}
}

func (t *Tunnel) forwardTCPDataToTunnel(sessionID string, data []byte) {
	if err := t.writeProxyData(sessionID, data); err != nil {
		logx.Errorf("Tunnel %s %s onProxyDataFromProxy, write message to tunnel failed:%s", t.opts.Id, t.opts.IP, err.Error())
	}
}

func (t *Tunnel) acceptSocks5TCPConn(conn net.Conn, targetInfo *socks5.SocksTargetInfo, sessionID string) error {
	// logx.Infof("[ProxySession: %s] acceptSocks5TCPConn: start connection setup to dest %s:%d", sessionID, targetInfo.DomainName, targetInfo.Port)
	if t.proxys.Count() == 0 {
		now := time.Now()
		t.trafficStats.ReadStartTime.Store(&now)
	}

	now := time.Now()

	// 确定统计维度使用的目标标识（SOCKS5 库中 DomainName 会包含域名或 IP 字符串）
	targetIdentifier := targetInfo.DomainName
	if targetIdentifier == "" {
		targetIdentifier = "unknown"
	}

	proxyTCP := newTCPProxy(sessionID, conn, t, targetInfo.Username, targetIdentifier)

	t.proxys.Store(sessionID, proxyTCP)

	addr := fmt.Sprintf("%s:%d", targetInfo.DomainName, targetInfo.Port)
	err := t.createClientWithDest(&pb.DestAddr{Addr: addr}, sessionID)
	if err != nil {
		t.proxys.Delete(sessionID)
		proxyTCP.close()
		return fmt.Errorf("Tunnel.acceptSocks5TCPConn client create by Domain failed, user:%s, socks5-session:%s, region:%s, cost:%dms, target:%s, source:%s, tun:%s, err:%v,", targetInfo.Username, targetInfo.Session, t.opts.Region, time.Since(now).Milliseconds(), addr, conn.RemoteAddr().String(), t.opts.Id, err)
	}

	if len(targetInfo.ExtraBytes) > 0 {
		logx.Infof("[ProxySession: %s] forwarding %d bytes of initial targetInfo.ExtraBytes to proxy", sessionID, len(targetInfo.ExtraBytes))
		t.forwardTCPDataToTunnel(sessionID, targetInfo.ExtraBytes)
	}

	// logx.Infof("[ProxySession: %s] acceptSocks5TCPConn: setup successful, starting proxy transfer loop", sessionID)
	return proxyTCP.proxyConn()
}

func (t *Tunnel) createClientWithDest(dest *pb.DestAddr, sessionID string) error {
	if t.isNodeVersionGreatThanV100() {
		return t.createClientWithDestV2(dest, sessionID)
	}
	return t.createClientWithDestV1(dest, sessionID)
}

func (t *Tunnel) createClientWithDestV2(dest *pb.DestAddr, sessionID string) error {
	buf, err := proto.Marshal(dest)
	if err != nil {
		return err
	}

	msg := &pb.Message{}
	msg.Type = pb.MessageType_PROXY_SESSION_CREATE
	msg.SessionId = sessionID
	msg.Payload = buf

	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}

	return t.write(data)
}

func (t *Tunnel) createClientWithDestV1(dest *pb.DestAddr, sessionID string) error {
	logx.Debugf("Tunnel.createClientWithDestV1, session %s dest %s", sessionID, dest.Addr)

	buf, err := proto.Marshal(dest)
	if err != nil {
		return err
	}

	msg := &pb.Message{}
	msg.Type = pb.MessageType_PROXY_SESSION_CREATE
	msg.SessionId = sessionID
	msg.Payload = buf

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(t.opts.TCPTimeout)*time.Second)
	defer cancel()

	reply, err := t.requestCreateProxySession(ctx, msg)
	if err != nil {
		return err
	}

	if !reply.Success {
		return fmt.Errorf(reply.ErrMsg)
	}

	return nil

}

func (t *Tunnel) requestCreateProxySession(ctx context.Context, in *pb.Message) (*pb.CreateSessionReply, error) {
	data, err := proto.Marshal(in)
	if err != nil {
		return nil, err
	}

	ch := make(chan []byte)
	t.waitList.Store(in.GetSessionId(), ch)
	defer t.waitList.Delete(in.GetSessionId())

	err = t.write(data)
	if err != nil {
		return nil, err
	}

	for {
		select {
		case data := <-ch:
			out := &pb.CreateSessionReply{}
			err = proto.Unmarshal(data, out)
			if err != nil {
				return nil, fmt.Errorf("can not unmarshal replay:%s", err.Error())
			}
			return out, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

}

func (t *Tunnel) onProxyUDPDataFromTunnel(sessionID string, data []byte) error {
	proxy, ok := t.proxys.Load(sessionID)
	if !ok {
		logx.Debugf("Tunnel %s %s onProxyUDPDataFromTunnel session %s not exist", t.opts.Id, t.opts.IP, sessionID)
		return nil
	}
	udp := proxy.(*UDPProxy)

	return udp.writeToSrc(data)
}

func (t *Tunnel) acceptSocks5UDPData(conn socks5.UDPConn, udpInfo *socks5.Socks5UDPInfo, data []byte) error {
	sessionID := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(fmt.Sprintf("%s%s%s", udpInfo.UDPServerID, udpInfo.Src, udpInfo.Dest))).String()
	v, ok := t.proxys.Load(sessionID)
	if ok {
		return v.(*UDPProxy).writeToDest(data)
	}

	udp := newProxyUDP(sessionID, conn, udpInfo, t, t.opts.UDPTimeout)
	go udp.waitTimeout()

	logx.Debugf("Tunnel %s %s acceptSocks5UDPData new UDPProxy %s", t.opts.Id, t.opts.IP, sessionID)

	// 异步上报 UDP 会话开始 (补全监控数据，防止 ActiveSessions 计数不平衡)
	if t.tunMgr.perfCollector != nil {
		t.tunMgr.perfCollector.ReportSessionStart(udpInfo.UserName)
	}

	t.proxys.Store(sessionID, udp)
	return udp.writeToDest(data)
}

func (t *Tunnel) keepalive() {
	if t.waitPong.Load() > waitPongTimeout {
		logx.Errorf("keepalive timeout, close tunnel %s connection", t.opts.Id)
		t.close()
		return
	}

	// If waitPong is 0, it means a message was received recently (passive keepalive).
	// We can skip sending an active Ping this time and increment waitPong.
	if t.waitPong.Add(1) == 1 {
		return
	}

	b := make([]byte, 8)
	now := time.Now().UnixMicro()
	binary.LittleEndian.PutUint64(b, uint64(now))

	if err := t.writePing(b); err != nil {
		logx.Errorf("Tunnel %s %s keepalive writePing failed:%v", t.opts.Id, t.opts.IP, err.Error())
	}
}

func (t *Tunnel) write(msg []byte) error {
	return t.writeMessageWithLimitRate(websocket.BinaryMessage, msg)
}

func (t *Tunnel) readMessageWithLimitRate(receive *receiveBuffer) (int, []byte, time.Time, time.Time, error) {
	if t.closed.Load() {
		return 0, nil, time.Time{}, time.Time{}, net.ErrClosed
	}

	// 使用 NextReader 等待下一帧的到来，以此区分空闲等待时间与传输时间
	messageType, r, err := t.conn.NextReader()
	if err != nil {
		return 0, nil, time.Time{}, time.Time{}, err
	}

	// 此时 header 已收到，记录为 T1 (传输) 的开始时间
	startTime := time.Now()
	t.trafficStats.ReadStartTime.Store(&startTime)

	// 读取实际负载数据
	data, err := receive.read(r)
	endTime := time.Now()
	if err != nil {
		return messageType, nil, startTime, endTime, err
	}

	t.trafficStats.ReadDuration.Add(int64(endTime.Sub(startTime)))
	t.trafficStats.ReadBytes.Add(int64(len(data)))
	t.trafficStats.DataProcessStartTime.Store(&endTime)

	t.waitPong.Store(0)

	readLimiter := t.readLimiter
	if readLimiter != nil {
		readLimiter.WaitN(context.TODO(), len(data))
		// 将限速等待时间也计入 T1 总耗时（反映出真实的用户感知速度）
		endTime = time.Now()
	}

	return messageType, data, startTime, endTime, nil
}

func (t *Tunnel) waitWriteLimit(n int) {
	if n <= 0 {
		return
	}
	writeLimiter := t.writeLimiter
	if writeLimiter != nil {
		_ = writeLimiter.WaitN(context.TODO(), n)
	}
}

func (t *Tunnel) writeMessageLocked(messageType int, data []byte) error {
	if t.closed.Load() {
		return net.ErrClosed
	}

	_ = t.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	err := t.conn.WriteMessage(messageType, data)
	if err != nil {
		t.close()
	}
	return err
}

func (t *Tunnel) writeMessageWithLimitRate(messageType int, data []byte) error {
	if t.closed.Load() {
		return net.ErrClosed
	}

	t.waitWriteLimit(len(data))

	t.writeLock.Lock()
	defer t.writeLock.Unlock()

	return t.writeMessageLocked(messageType, data)
}

func (t *Tunnel) waitClose() {
	t.close()
	<-t.ctx.Done()
	logx.Debugf("tunnel %s wait close", t.opts.Id)
}

func (t *Tunnel) close() {
	if t.closed.Swap(true) {
		return
	}
	t.conn.Close()
	t.clearProxys()
}

func (t *Tunnel) clearProxys() {
	count := t.proxys.Count()
	if count > 0 {
		logx.Infof("Tunnel %s %s disconnected, cleaning up %d proxies", t.opts.Id, t.opts.IP, count)
	}

	t.proxys.Range(func(key, value any) bool {
		// Try TCPProxy
		if session, ok := value.(*TCPProxy); ok {
			logx.Errorf("Tunnel %s %s disconnected, closing TCPProxy session %s for user %s", t.opts.Id, t.opts.IP, session.id, session.userName)
			session.close()
			return true
		}

		// Try UDPProxy
		if session, ok := value.(*UDPProxy); ok {
			logx.Errorf("Tunnel %s %s disconnected, closing UDPProxy session %s for user %s", t.opts.Id, t.opts.IP, session.id, session.udpInfo.UserName)
			session.stop()
			return true
		}

		return true
	})
	t.proxys.Clear()
}

func (t *Tunnel) getTrafficStats() *TrafficStats {
	return t.trafficStats
}

func (t *Tunnel) addTrafficStats(writeBytes int, writeDuration time.Duration) {
	t.trafficStats.WriteBytes.Add(int64(writeBytes))
	t.trafficStats.WriteDuration.Add(int64(writeDuration))

	if startTime := t.trafficStats.DataProcessStartTime.Load(); startTime != nil {
		duration := time.Since(*startTime) - writeDuration
		t.trafficStats.DataProcessDuration.Add(int64(duration))
	}
}

func (t *Tunnel) StartUploadTest(ctx context.Context, duration int) (*pb.UploadTestResult, error) {
	if t.uploadTester.IsTesting.Swap(true) {
		return nil, fmt.Errorf("tunnel %s already in testing", t.opts.Id)
	}

	sessionID := uuid.NewString()
	t.uploadTester.SessionID = sessionID
	t.uploadTester.StartTime = time.Now()
	t.uploadTester.TotalBytes.Store(0)
	t.uploadTester.ResultChan = make(chan *pb.UploadTestResult, 1)

	// Start timer for safety
	t.uploadTester.Timer = time.AfterFunc(time.Duration(duration+3)*time.Second, func() {
		if t.uploadTester.IsTesting.Load() && t.uploadTester.SessionID == sessionID {
			logx.Errorf("Tunnel %s upload test timeout", t.opts.Id)
			t.stopUploadTest(false, "timeout")
		}
	})

	// Send START command to Node
	req := &pb.UploadTestRequest{
		Action:    pb.UploadTestRequest_START,
		Duration:  int32(duration),
		SessionId: sessionID,
	}
	payload, _ := proto.Marshal(req)
	msg := &pb.Message{
		Type:      pb.MessageType_UPLOAD_TEST_REQ,
		SessionId: sessionID,
		Payload:   payload,
	}
	data, _ := proto.Marshal(msg)
	if err := t.write(data); err != nil {
		t.uploadTester.IsTesting.Store(false)
		return nil, err
	}

	logx.Infof("Tunnel %s started upload test, session:%s, duration:%ds", t.opts.Id, sessionID, duration)

	select {
	case result := <-t.uploadTester.ResultChan:
		return result, nil
	case <-ctx.Done():
		t.stopUploadTest(false, "context cancelled")
		return nil, ctx.Err()
	}
}

func (t *Tunnel) onUploadTestRequest(sessionID string, payload []byte) error {
	req := &pb.UploadTestRequest{}
	if err := proto.Unmarshal(payload, req); err != nil {
		return err
	}

	if req.Action == pb.UploadTestRequest_STOP {
		if t.uploadTester.IsTesting.Load() && t.uploadTester.SessionID == req.SessionId {
			t.stopUploadTest(true, "")
		}
	}
	return nil
}

func (t *Tunnel) stopUploadTest(success bool, errMsg string) {
	if !t.uploadTester.IsTesting.Swap(false) {
		return
	}

	if t.uploadTester.Timer != nil {
		t.uploadTester.Timer.Stop()
	}

	durationMs := time.Since(t.uploadTester.StartTime).Milliseconds()
	totalBytes := t.uploadTester.TotalBytes.Load()
	mbps := 0.0
	if durationMs > 0 {
		mbps = float64(totalBytes*8) / float64(durationMs*1000)
	}

	result := &pb.UploadTestResult{
		SessionId:  t.uploadTester.SessionID,
		NodeId:     t.opts.Id,
		TotalBytes: totalBytes,
		DurationMs: int32(durationMs),
		Mbps:       mbps,
		Success:    success,
		ErrorMsg:   errMsg,
	}

	logx.Infof("Tunnel %s upload test finished, session:%s, success:%v, mbps:%.2f", t.opts.Id, t.uploadTester.SessionID, success, mbps)

	select {
	case t.uploadTester.ResultChan <- result:
	default:
	}
}

// great than 0.1.1
func (t *Tunnel) isNodeVersionGreatThanV100() bool {
	return semver.Compare("v"+t.opts.Version, "v1.0.0") > 0
}

func (t *Tunnel) addUserTrafficStats(username string, downloadTraffic int64, uploadTraffic int64) {
	t.tunMgr.addUserTrafficStats(username, downloadTraffic, uploadTraffic)
}

func (t *Tunnel) getOrCreateUserBuckets(userName string) *DownloadBucketStats {
	v, _ := t.downloadBuckets.LoadOrStore(userName, &DownloadBucketStats{})
	return v.(*DownloadBucketStats)
}

func (t *Tunnel) getUserBuckets(userName string) *DownloadBucketStats {
	v, ok := t.downloadBuckets.Load(userName)
	if !ok {
		return nil
	}
	return v.(*DownloadBucketStats)
}
