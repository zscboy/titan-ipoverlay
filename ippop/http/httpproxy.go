package http

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"titan-ipoverlay/ippop/socks5"
	"titan-ipoverlay/ippop/ws"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	maxBodySize = 8 << 20 // 8MB
)

type HttpProxy struct {
	tunMgr          *ws.TunnelManager
	allowAllPorts   bool
	targetAllowlist *socks5.TargetAllowlist
}

func NewHttProxy(tunMgr *ws.TunnelManager, allowAllPorts bool, targetAllowlist *socks5.TargetAllowlist) *HttpProxy {
	return &HttpProxy{
		tunMgr:          tunMgr,
		allowAllPorts:   allowAllPorts,
		targetAllowlist: targetAllowlist,
	}
}

func (p *HttpProxy) HandleProxy(w http.ResponseWriter, r *http.Request) {
	logx.Debug("HttpProxy.HandleProxy")
	user, passwdBytes, err := p.parseUserPassword(r.Header.Get("Proxy-Authorization"))
	if err == nil {
		err = p.tunMgr.HandleUserAuth(user.username, string(passwdBytes))
	}

	if err != nil {
		if strings.Contains(err.Error(), "not include Proxy-Authorization") {
			logx.Debugf("user auth challenge: %v, remote:%s", err.Error(), r.RemoteAddr)
		} else {
			logx.Errorf("user auth failed: %v, remote:%s", err.Error(), r.RemoteAddr)
		}
		w.Header().Set("Proxy-Authenticate", `Basic realm="Restricted"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		_, _ = w.Write([]byte("407 Proxy Authentication Required\n"))
		return
	}

	if r.Method == http.MethodConnect {
		p.handleHTTPS(w, r, user)
	} else {
		p.handleHTTP(w, r, user)
	}
}

func (p *HttpProxy) handleHTTPS(w http.ResponseWriter, r *http.Request, user *User) {
	logx.Debug("HttpProxy.handleHTTPS")
	host, port, err := p.parseHostPort(r.Host, 443)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := socks5.ValidateTargetHost(host); err != nil {
		logx.Errorf("HttpProxy.handleHTTPS rejected target %s:%d user %s remote %s: %v", host, port, user.username, r.RemoteAddr, err)
		http.Error(w, "Forbidden target host", http.StatusForbidden)
		return
	}
	if err := p.targetAllowlist.Validate(host); err != nil {
		logx.Errorf("HttpProxy.handleHTTPS rejected target %s:%d user %s remote %s: %v", host, port, user.username, r.RemoteAddr, err)
		http.Error(w, "Forbidden target host", http.StatusForbidden)
		return
	}
	if err := socks5.ValidateTargetPort(port, p.allowAllPorts); err != nil {
		logx.Errorf("HttpProxy.handleHTTPS rejected target %s:%d user %s remote %s: %v", host, port, user.username, r.RemoteAddr, err)
		http.Error(w, "Forbidden target port", http.StatusForbidden)
		return
	}

	hij, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}

	conn, _, err := hij.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Time{})

	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		logx.Errorf("not a tcp connection")
		return
	}

	_ = tcpConn.SetKeepAlive(true)
	_ = tcpConn.SetKeepAlivePeriod(5 * time.Second)
	_ = tcpConn.SetNoDelay(true)

	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}

	p.tunMgr.HandleTCPConnect(tcpConn, &socks5.SocksTargetInfo{
		DomainName:     host,
		Port:           port,
		Username:       user.username,
		Session:        user.session,
		SessTime:       user.sessTime,
		Region:         user.region,
		ConnCreateTime: time.Now(),
	})
}

func (p *HttpProxy) handleHTTP(w http.ResponseWriter, r *http.Request, user *User) {
	logx.Debug("HttpProxy.handleHTTP")
	host, port, err := p.parseHostPort(r.Host, 80)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := socks5.ValidateTargetHost(host); err != nil {
		logx.Errorf("HttpProxy.handleHTTP rejected target %s:%d user %s remote %s: %v", host, port, user.username, r.RemoteAddr, err)
		http.Error(w, "Forbidden target host", http.StatusForbidden)
		return
	}
	if err := p.targetAllowlist.Validate(host); err != nil {
		logx.Errorf("HttpProxy.handleHTTP rejected target %s:%d user %s remote %s: %v", host, port, user.username, r.RemoteAddr, err)
		http.Error(w, "Forbidden target host", http.StatusForbidden)
		return
	}
	if err := socks5.ValidateTargetPort(port, p.allowAllPorts); err != nil {
		logx.Errorf("HttpProxy.handleHTTP rejected target %s:%d user %s remote %s: %v", host, port, user.username, r.RemoteAddr, err)
		http.Error(w, "Forbidden target port", http.StatusForbidden)
		return
	}

	hij, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}

	conn, _, err := hij.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Time{})

	// Reconstruct the request
	r.Header.Del("Proxy-Authorization")
	r.RequestURI = "" // Let r.Write use r.URL

	var buf bytes.Buffer
	if err := r.Write(&buf); err != nil {
		logx.Errorf("r.Write failed: %v", err)
		return
	}

	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		logx.Errorf("not a tcp connection")
		return
	}

	_ = tcpConn.SetKeepAlive(true)
	_ = tcpConn.SetKeepAlivePeriod(5 * time.Second)
	_ = tcpConn.SetNoDelay(true)

	err = p.tunMgr.HandleTCPConnect(tcpConn, &socks5.SocksTargetInfo{
		DomainName:     host,
		Port:           port,
		Username:       user.username,
		Session:        user.session,
		SessTime:       user.sessTime,
		Region:         user.region,
		ExtraBytes:     buf.Bytes(),
		ConnCreateTime: time.Now(),
	})
	if err != nil {
		logx.Errorf("handleHTTP tcp error:%s", err.Error())
	}
}

func (p *HttpProxy) parseHostPort(hostPort string, defaultPort int) (string, int, error) {
	host, portStr, err := net.SplitHostPort(hostPort)
	if err != nil {
		if strings.Contains(err.Error(), "missing port") {
			host = strings.TrimSpace(hostPort)
			if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
				host = host[1 : len(host)-1]
			}
			return host, defaultPort, nil
		}
		return hostPort, 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return host, 0, err
	}
	return host, port, nil
}

// return userName
func (p *HttpProxy) parseUserPassword(auth string) (*User, []byte, error) {
	if !strings.HasPrefix(auth, "Basic ") {
		return nil, nil, fmt.Errorf("client not include Proxy-Authorization Basic ")
	}
	payload, err := base64.StdEncoding.DecodeString(auth[len("Basic "):])
	if err != nil {
		return nil, nil, fmt.Errorf("decode Basic failed:%v", err.Error())
	}
	pair := strings.SplitN(string(payload), ":", 2)
	if len(pair) != 2 {
		return nil, nil, fmt.Errorf("invalid user and password")
	}

	username := pair[0]
	if len(username) == 0 {
		return nil, nil, fmt.Errorf("invalid user")
	}

	password := pair[1]
	if len(password) == 0 {
		return nil, nil, fmt.Errorf("invalid password")
	}

	uesr, err := paserUsername(username)
	if err != nil {
		return nil, nil, err
	}

	return uesr, []byte(password), nil

}
