package socks5

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	// acceptMinSleep is the initial duration to wait after an Accept error (e.g., EMFILE).
	acceptMinSleep = 5 * time.Millisecond
	// acceptMaxSleep is the maximum duration to wait between retries to avoid long-term blocking.
	acceptMaxSleep = 1 * time.Second
)

type Socks5Handler interface {
	HandleTCPConnect(*net.TCPConn, *SocksTargetInfo) error
	HandleSocks5UDP(udpConn UDPConn, udpInfo *Socks5UDPInfo, data []byte) error
	HandleUserAuth(username, password string) error
}

type Socks5ServerOptions struct {
	Address         string
	UDPServerIP     string
	UDPPortStart    int
	UDPPortEnd      int
	EnableAuth      bool
	AllowAllPorts   bool
	TargetAllowlist *TargetAllowlist
	// UseBypass bool
	Handler Socks5Handler
	// TransportHandler meta.HTTPSocks5TransportHandler
	// BypassHandler    meta.Bypass
}

type SocksTargetInfo struct {
	DomainName string
	Port       int

	ExtraBytes []byte
	Username   string
	Session    string
	Region     string
	SessTime   time.Duration

	ConnCreateTime time.Time
}

type UDPConn interface {
	WriteToUDP(b []byte, addr *net.UDPAddr) (int, error)
}

type Socks5UDPInfo struct {
	UDPServerID string
	Src         string
	Dest        string
	UserName    string
}

type Socks5Server struct {
	opts           *Socks5ServerOptions
	userUDPServers sync.Map
	listener       *net.TCPListener
	userIPCount    *userIPCount
	userUDPCount   *userUDPCount
	ipBlacklist    *IPBlacklist
}

func New(opts *Socks5ServerOptions) (*Socks5Server, error) {
	if len(opts.Address) == 0 {
		return nil, fmt.Errorf("must set option Address")
	}

	if opts.Handler == nil {
		return nil, fmt.Errorf("must set option Handler")
	}

	socks5Server := &Socks5Server{
		opts:        opts,
		userIPCount: newUserIPCount(),
		ipBlacklist: newIPBlacklist(),
	}

	userUDPCount := newUserUDPCount(socks5Server)
	socks5Server.userUDPCount = userUDPCount

	return socks5Server, nil
}

func (socks5Server *Socks5Server) AddIPBlacklist(ips []net.IP) {
	socks5Server.ipBlacklist.Add(ips)
}

func (socks5Server *Socks5Server) RemoveIPBlacklist(ips []net.IP) {
	socks5Server.ipBlacklist.Remove(ips)
}

func (socks5Server *Socks5Server) IPBlacklist() []string {
	return socks5Server.ipBlacklist.List()
}

func (socks5Server *Socks5Server) Start() {
	if socks5Server.listener != nil {
		panic("localsocks5.Socks5Server already startup")
		// return fmt.Errorf("localsocks5.Socks5Server already startup")
	}

	var err error
	addr, err := net.ResolveTCPAddr("tcp", socks5Server.opts.Address)
	if err != nil {
		// return fmt.Errorf("localsocks5.Socks5Server resolve tcp address error:%s", err)
		panic(fmt.Errorf("localsocks5.Socks5Server resolve tcp address error:%s", err))
	}

	socks5Server.listener, err = net.ListenTCP("tcp", addr)
	if err != nil {
		// return fmt.Errorf("localsocks5.Socks5Server ListenTCP error:%s", err)
		panic(fmt.Errorf("localsocks5.Socks5Server ListenTCP error:%s", err))
	}

	logx.Infof("Socks5 server start at:%s", socks5Server.opts.Address)
	go socks5Server.serveSocks5()

	// return nil
}

func (socks5Server *Socks5Server) Stop() {
	if socks5Server.listener == nil {
		// return fmt.Errorf("localsocks5.Socks5Server isn't running")
		panic("localsocks5.Socks5Server isn't running")
	}

	err := socks5Server.listener.Close()
	if err != nil {
		logx.Errorf("localsocks5.Socks5Server shutdown TCP server failed:%s", err)
	}

	logx.Info("Socks5 server shutdown")
	// return nil
}

func (socks5Server *Socks5Server) serveSocks5() {
	var tempDelay time.Duration // Current backoff delay
	for {
		conn, err := socks5Server.listener.Accept()
		if err != nil {
			// 1. If the listener is closed, stop the service loop normally.
			// This typically happens when the server is shutting down.
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// 2. Handle temporary errors or resource exhaustion like "too many open files" (EMFILE).
			// We use exponential backoff to prevent a high-CPU loop and log flooding.
			logx.Errorf("Socks5Server Accept error: %v", err)
			if tempDelay == 0 {
				tempDelay = acceptMinSleep
			} else {
				tempDelay *= 2
			}
			if tempDelay > acceptMaxSleep {
				tempDelay = acceptMaxSleep
			}
			time.Sleep(tempDelay)
			continue
		}
		// 3. Reset backoff delay upon a successful connection.
		// This ensures that the next error starts from the minimum delay again.
		tempDelay = 0

		// Handle the connection asynchronously to keep the main acceptor loop responsive.
		go socks5Server.serveSocks5Conn(conn)
	}
}

func (socks5Server *Socks5Server) serveSocks5Conn(conn net.Conn) {
	connCreateTime := time.Now()

	var handled = false
	defer func() {
		if r := recover(); r != nil {
			logx.Errorf("serveSocks5Conn Recovered. Error:%s", r)
		}

		if !handled {
			conn.Close()
		}
	}()

	if socks5Server.isClientIPBlacklisted(conn) {
		logx.Errorf("Socks5Server rejected blacklisted client %s", conn.RemoteAddr().String())
		return
	}

	bufConn := bufio.NewReader(conn)

	// Read the version byte
	version := []byte{0}
	if _, err := bufConn.Read(version); err != nil {
		logx.Errorf("Socks5Server.serveSocks5Conn failed to get socks5 version byte: %v", err)
		return
	}

	// Ensure we are compatible
	if version[0] != socks5Version {
		logx.Errorf("Socks5Server.serveSocks5Conn Unsupported SOCKS version: %v", version)
		return
	}

	var user, err = socks5Server.authenticate(conn, bufConn)
	if err != nil {
		logx.Errorf("Socks5Server.serveSocks5Conn auth failed: %v, remote:%s", err, conn.RemoteAddr().String())
		return
	}

	r1, err := newRequest(bufConn, conn)
	if err != nil {
		logx.Errorf("Socks5Server.serveSocks5Conn newRequest error: %v", err)
		return
	}

	r1.connCreateTime = connCreateTime

	if user != nil {
		r1.user = user
	}

	err = socks5Server.handleSocks5Request(r1)
	if err != nil {
		logx.Errorf("Socks5Server.serveSocks5Conn handleSocks5Request error: %v", err)
		return
	}

	handled = true
}

func (socks5Server *Socks5Server) authenticate(conn io.Writer, bufConn io.Reader) (*User, error) {
	// Get the methods
	methods, err := readAuthMethods(bufConn)
	if err != nil {
		return nil, fmt.Errorf("failed to get auth methods: %v", err)
	}

	authMethod := noAuth
	if socks5Server.opts.EnableAuth {
		authMethod = userPassAuth
	}

	got := false
	for _, method := range methods {
		if method == authMethod {
			got = true
			break
		}
	}

	if !got {
		return nil, noAcceptableAuth(conn)
	}

	if authMethod == userPassAuth {
		if err := socks5Server.replyClientNeedPassword(conn); err != nil {
			logx.Errorf("replyClientNeedPassword error:%s", err.Error())
			return nil, err
		}
		username, pass, err := socks5Server.readUserAndPassword(bufConn)
		if err != nil {
			logx.Errorf("readUserAndPassword error:%s", err.Error())
			e := replyAuthFailure(conn)
			return nil, fmt.Errorf("auth failed:%v, reply error:%v", err, e)
		}

		user, err := paserUsername(string(username))
		if err != nil {
			logx.Errorf("paserUsername error:%s", err.Error())
			e := replyAuthFailure(conn)
			return nil, fmt.Errorf("auth failed:%v, reply error:%v", err, e)
		}

		if err := socks5Server.opts.Handler.HandleUserAuth(string(user.username), string(pass)); err != nil {
			logx.Errorf("HandleUserAuth error:%s", err.Error())
			e := replyAuthFailure(conn)
			return nil, fmt.Errorf("auth failed:%v, reply error:%v", err, e)
		}

		if err := userPassAuthSuccess(conn); err != nil {
			return nil, err
		}
		return user, nil
	}

	return nil, noAuthAuthenticator{}.authenticate(conn)
}

func (socks5Server *Socks5Server) replyClientNeedPassword(writer io.Writer) error {
	_, err := writer.Write([]byte{socks5Version, userPassAuth})
	return err
}

func (socks5Server *Socks5Server) readUserAndPassword(reader io.Reader) (username []byte, password []byte, err error) {
	// Get the version and username length
	header := []byte{0, 0}
	if _, err := io.ReadAtLeast(reader, header, 2); err != nil {
		return nil, nil, err
	}

	// Ensure we are compatible
	if header[0] != userAuthVersion {
		return nil, nil, fmt.Errorf("unsupported auth version: %v", header[0])
	}

	// Get the user name
	userLen := int(header[1])
	user := make([]byte, userLen)
	if _, err := io.ReadAtLeast(reader, user, userLen); err != nil {
		return nil, nil, err
	}

	// Get the password length
	if _, err := reader.Read(header[:1]); err != nil {
		return nil, nil, err
	}

	// Get the password
	passLen := int(header[0])
	pass := make([]byte, passLen)
	if _, err := io.ReadAtLeast(reader, pass, passLen); err != nil {
		return nil, nil, err
	}

	return user, pass, nil
}

func (socks5Server *Socks5Server) handleSocks5Request(r *request) error {
	// switch on the command
	switch r.command {
	case connectCommand:
		return socks5Server.handleSocks5Connect(r)
	case bindCommand:
		return socks5Server.handleSocks5Bind(r)
	case associateCommand:
		return socks5Server.handleSocks5Associate(r)
	default:
		if err := replySocks5Client(r.conn, commandNotSupported, nil); err != nil {
			return fmt.Errorf("failed to send reply: %v", err)
		}
		return fmt.Errorf("unsupported command: %v", r.command)
	}
}

func (socks5Server *Socks5Server) isClientIPBlacklisted(conn net.Conn) bool {
	host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
	if err != nil {
		return false
	}
	return socks5Server.ipBlacklist.Contains(net.ParseIP(host))
}

func (socks5Server *Socks5Server) allowAllPorts() bool {
	return socks5Server != nil && socks5Server.opts != nil && socks5Server.opts.AllowAllPorts
}

func (socks5Server *Socks5Server) validateAllowedTarget(host string) error {
	if socks5Server == nil || socks5Server.opts == nil || socks5Server.opts.TargetAllowlist == nil {
		return nil
	}
	return socks5Server.opts.TargetAllowlist.Validate(host)
}

// NOTE: if error occurs, conn of the 'req' object must be closed in outer
func (socks5Server *Socks5Server) handleSocks5Connect(req *request) error {
	if err := ValidateTargetHost(req.destAddr.fqdn); err != nil {
		_ = replySocks5Client(req.conn, ruleFailure, nil)
		return fmt.Errorf("Socks5Server.handleSocks5Connect rejected target %s: %w", req.destAddr.fqdn, err)
	}
	if err := socks5Server.validateAllowedTarget(req.destAddr.fqdn); err != nil {
		_ = replySocks5Client(req.conn, ruleFailure, nil)
		return fmt.Errorf("Socks5Server.handleSocks5Connect rejected target %s: %w", req.destAddr.fqdn, err)
	}
	if err := ValidateTargetPort(req.destAddr.port, socks5Server.allowAllPorts()); err != nil {
		_ = replySocks5Client(req.conn, ruleFailure, nil)
		return fmt.Errorf("Socks5Server.handleSocks5Connect rejected target %s:%d: %w", req.destAddr.fqdn, req.destAddr.port, err)
	}

	var extraBytes []byte

	if req.bufreader != nil {
		buffered := req.bufreader.Buffered()
		if buffered > 0 {
			extraBytes = make([]byte, buffered)
			n, err := req.bufreader.Read(extraBytes)
			if err != nil {
				return err
			}

			if n != buffered {
				return fmt.Errorf("handleConnect drain bufreader failed:%s", err)
			}
		}
	}

	// cfg := socks5Server.opts
	targetInfo := &SocksTargetInfo{
		Port:           req.destAddr.port,
		DomainName:     req.destAddr.fqdn,
		ExtraBytes:     extraBytes,
		Username:       req.user.username,
		Session:        req.user.session,
		Region:         req.user.region,
		SessTime:       req.user.sessTime,
		ConnCreateTime: req.connCreateTime,
	}

	tcpConn, ok := req.conn.(*net.TCPConn)
	if !ok {
		return fmt.Errorf("handleConnect socks5 conn isn't tcp conn")
	}

	tcpConn.SetKeepAlivePeriod(5 * time.Second)
	tcpConn.SetNoDelay(true)
	tcpConn.SetKeepAlive(true)

	local := tcpConn.LocalAddr().(*net.TCPAddr)
	bind := addrSpec{ip: local.IP, port: local.Port}
	if err := replySocks5Client(req.conn, successReply, &bind); err != nil {
		return fmt.Errorf("failed to send reply to socks5 client: %v", err)
	}

	return socks5Server.opts.Handler.HandleTCPConnect(tcpConn, targetInfo)
}

func (socks5Server *Socks5Server) handleSocks5Bind(req *request) error {
	// TODO: Support bind
	if err := replySocks5Client(req.conn, commandNotSupported, nil); err != nil {
		return fmt.Errorf("failed to send reply: %v", err)
	}

	return fmt.Errorf("unsupport socks5 Bind command")
}

func (socks5Server *Socks5Server) handleSocks5Associate(req *request) error {
	username := req.user.username
	keyUserIPCount := fmt.Sprintf("%s:%s", username, req.srcIP)
	socks5Server.userIPCount.incr(keyUserIPCount)
	defer socks5Server.userIPCount.decr(keyUserIPCount)

	socks5Server.userUDPCount.incr(username)
	defer socks5Server.userUDPCount.decr(username)

	udpServer, err := socks5Server.loadOrNewUserUDPServer(username)
	if err != nil {
		return err
	}

	logx.Debugf("Socks5Server.handleSocks5Associate udp server ip:%s, port:%d for user %s", socks5Server.opts.UDPServerIP, udpServer.port, username)
	ip := net.ParseIP(socks5Server.opts.UDPServerIP)
	if ip == nil {
		return fmt.Errorf("parse ip %s failed", socks5Server.opts.UDPServerIP)
	}

	bind := addrSpec{ip: ip, port: udpServer.port}
	if err := replySocks5Client(req.conn, successReply, &bind); err != nil {
		return fmt.Errorf("Socks5Server.handleSocks5Associate failed to send reply to socks5 client: %v", err)
	}

	io.Copy(io.Discard, req.conn)
	return nil
}

func (socks5Server *Socks5Server) loadOrNewUserUDPServer(username string) (*UDPServer, error) {
	server, ok := socks5Server.userUDPServers.Load(username)
	if ok {
		return server.(*UDPServer), nil
	}

	udpServer, err := newUDPServer(socks5Server.opts.UDPPortStart, socks5Server.opts.UDPPortEnd, socks5Server, username)
	if err != nil {
		return nil, err
	}

	actual, loaded := socks5Server.userUDPServers.LoadOrStore(username, udpServer)
	if loaded {
		udpServer.stop()
		return actual.(*UDPServer), nil
	}

	logx.Debugf("Socks5Server.loadOrNewUserUDPServer new udp server ip:%s, port:%d for user %s", socks5Server.opts.UDPServerIP, udpServer.port, username)

	go udpServer.serve()
	return udpServer, nil
}
