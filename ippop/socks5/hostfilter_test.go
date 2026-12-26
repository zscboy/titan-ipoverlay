package socks5

import (
	"bytes"
	"net"
	"testing"
)

func TestValidateTargetHost(t *testing.T) {
	blocked := []string{
		"",
		"   ",
		".",
		"localhost",
		"LOCALHOST",
		"localhost.",
		"LocalHost..",
		"www.localhost",
		"www.localhost.",
		"a.b.localhost",
		"ip6-localhost",
		"ip6-loopback",
		"printer.local",
		"metadata.google.internal",
		"host.docker.internal",
		"localhostwp-content",
		"intranet",
		"redis",
		"foo..bar.com",
		"example.com/path",
		"example.com evil",
		"127.0.0.1",
		"127.1.2.3",
		"127.1",
		"0177.0.0.1",
		"0x7f.0.0.1",
		"2130706433",
		"0x7f000001",
		"0.0.0.0",
		"0.1.2.3",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.255",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.127.255.254",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"::1",
		"[::1]",
		"::",
		"::ffff:127.0.0.1",
		"[::ffff:127.0.0.1]",
		"::ffff:10.0.0.1",
		"::ffff:192.168.1.1",
		"::ffff:100.64.0.1",
		"fe80::1",
		"fe80::1%eth0",
		"fc00::1",
		"fd12:3456:789a::1",
		"ff02::1",
	}

	for _, host := range blocked {
		if err := ValidateTargetHost(host); err == nil {
			t.Errorf("ValidateTargetHost(%q) = nil, want error", host)
		}
	}

	allowed := []string{
		"ipinfo.io",
		"google.com",
		"sub.example.com.",
		"sub.xn--fiqs8s",
		"localhost.example.com",
		"8.8.8.8",
		"1.1.1.1",
		"100.63.255.255",
		"100.128.0.1",
		"172.15.255.255",
		"172.32.0.1",
		"192.0.2.1",
		"2606:4700:4700::1111",
		"[2606:4700:4700::1111]",
		"::ffff:8.8.8.8",
	}

	for _, host := range allowed {
		if err := ValidateTargetHost(host); err != nil {
			t.Errorf("ValidateTargetHost(%q) = %v, want nil", host, err)
		}
	}
}

func TestValidateTargetIP(t *testing.T) {
	blocked := []net.IP{
		nil,
		net.ParseIP("127.0.0.1"),
		net.ParseIP("10.0.0.1"),
		net.ParseIP("172.16.0.1"),
		net.ParseIP("192.168.0.1"),
		net.ParseIP("169.254.169.254"),
		net.ParseIP("100.64.0.1"),
		net.ParseIP("0.0.0.0"),
		net.ParseIP("255.255.255.255"),
		net.ParseIP("::1"),
		net.ParseIP("::ffff:127.0.0.1"),
		net.ParseIP("fe80::1"),
		net.ParseIP("fd00::1"),
	}
	for _, ip := range blocked {
		if err := ValidateTargetIP(ip); err == nil {
			t.Errorf("ValidateTargetIP(%v) = nil, want error", ip)
		}
	}

	allowed := []net.IP{
		net.ParseIP("8.8.8.8"),
		net.ParseIP("1.1.1.1"),
		net.ParseIP("2606:4700:4700::1111"),
	}
	for _, ip := range allowed {
		if err := ValidateTargetIP(ip); err != nil {
			t.Errorf("ValidateTargetIP(%v) = %v, want nil", ip, err)
		}
	}
}

type fakeConn struct {
	net.Conn
	buf bytes.Buffer
}

func (f *fakeConn) Write(p []byte) (int, error) {
	return f.buf.Write(p)
}

func TestHandleSocks5ConnectRejectsLocalTargets(t *testing.T) {
	srv := &Socks5Server{}
	cases := []string{"localhost", "www.localhost", "localhost.", "localhostwp-content", "127.0.0.1", "::1"}
	for _, host := range cases {
		fc := &fakeConn{}
		req := &request{
			conn:     fc,
			destAddr: &addrSpec{fqdn: host, port: 80},
			user:     &User{username: "0716share"},
		}
		err := srv.handleSocks5Connect(req)
		if err == nil {
			t.Fatalf("handleSocks5Connect(%q) = nil, want error", host)
		}
		reply := fc.buf.Bytes()
		if len(reply) < 2 || reply[0] != socks5Version || reply[1] != ruleFailure {
			t.Fatalf("handleSocks5Connect(%q) wrote reply %x, want socks5 ruleFailure (%02x %02x)", host, reply, socks5Version, ruleFailure)
		}
	}
}

func TestValidateTargetPort(t *testing.T) {
	// Default (allowAllPorts=false): only 80 and 443 are allowed.
	for _, port := range []int{80, 443} {
		if err := ValidateTargetPort(port, false); err != nil {
			t.Errorf("ValidateTargetPort(%d, false) = %v, want nil", port, err)
		}
	}
	for _, port := range []int{-1, 0, 22, 25, 53, 81, 444, 8080, 8443, 65535, 65536} {
		if err := ValidateTargetPort(port, false); err == nil {
			t.Errorf("ValidateTargetPort(%d, false) = nil, want error", port)
		}
	}

	// Switch enabled (allowAllPorts=true): any valid TCP port 1..65535 is allowed.
	for _, port := range []int{1, 22, 25, 80, 443, 8080, 65535} {
		if err := ValidateTargetPort(port, true); err != nil {
			t.Errorf("ValidateTargetPort(%d, true) = %v, want nil", port, err)
		}
	}
	for _, port := range []int{-1, 0, 65536} {
		if err := ValidateTargetPort(port, true); err == nil {
			t.Errorf("ValidateTargetPort(%d, true) = nil, want error", port)
		}
	}
}

func TestHandleSocks5ConnectPortRestriction(t *testing.T) {
	// Default restricts non-80/443 ports with socks5 ruleFailure.
	restrictedSrv := &Socks5Server{opts: &Socks5ServerOptions{AllowAllPorts: false}}
	for _, port := range []int{22, 25, 8080, 8888, 10003} {
		fc := &fakeConn{}
		req := &request{
			conn:     fc,
			destAddr: &addrSpec{fqdn: "example.com", port: port},
			user:     &User{username: "0716share"},
		}
		err := restrictedSrv.handleSocks5Connect(req)
		if err == nil {
			t.Fatalf("handleSocks5Connect(example.com:%d) with AllowAllPorts=false = nil, want error", port)
		}
		reply := fc.buf.Bytes()
		if len(reply) < 2 || reply[0] != socks5Version || reply[1] != ruleFailure {
			t.Fatalf("handleSocks5Connect(example.com:%d) wrote reply %x, want socks5 ruleFailure", port, reply)
		}
	}

	// Ports 80 and 443 pass validation (and fail later only because fakeConn is not *net.TCPConn).
	for _, port := range []int{80, 443} {
		fc := &fakeConn{}
		req := &request{
			conn:     fc,
			destAddr: &addrSpec{fqdn: "example.com", port: port},
			user:     &User{username: "0716share"},
		}
		err := restrictedSrv.handleSocks5Connect(req)
		if err == nil || len(fc.buf.Bytes()) != 0 {
			t.Fatalf("handleSocks5Connect(example.com:%d) err=%v reply=%x, want pass port check and fail on non-TCPConn without ruleFailure", port, err, fc.buf.Bytes())
		}
	}

	// With AllowAllPorts=true, non-80/443 ports pass validation.
	openSrv := &Socks5Server{opts: &Socks5ServerOptions{AllowAllPorts: true}}
	fc := &fakeConn{}
	req := &request{
		conn:     fc,
		destAddr: &addrSpec{fqdn: "example.com", port: 8080},
		user:     &User{username: "0716share"},
	}
	err := openSrv.handleSocks5Connect(req)
	if err == nil || len(fc.buf.Bytes()) != 0 {
		t.Fatalf("handleSocks5Connect(example.com:8080) with AllowAllPorts=true err=%v reply=%x, want pass port check", err, fc.buf.Bytes())
	}
}

func TestTargetAllowlist(t *testing.T) {
	// Empty allowlist permits all targets.
	emptyAL, err := NewTargetAllowlist(nil)
	if err != nil {
		t.Fatalf("NewTargetAllowlist(nil) unexpected error: %v", err)
	}
	if emptyAL != nil {
		t.Fatalf("NewTargetAllowlist(nil) = %v, want nil", emptyAL)
	}
	if err := emptyAL.Validate("anything.example.com"); err != nil {
		t.Fatalf("nil allowlist Validate failed: %v", err)
	}

	emptySpacesAL, err := NewTargetAllowlist([]string{"", "   "})
	if err != nil || emptySpacesAL != nil {
		t.Fatalf("NewTargetAllowlist(blank) = (%v, %v), want (nil, nil)", emptySpacesAL, err)
	}

	al, err := NewTargetAllowlist([]string{
		"example.com",
		"*.youtube.com",
		".googlevideo.com",
		"1.1.1.1",
		"8.8.8.0/24",
		"2606:4700:4700::1111",
		"2606:4700::/32",
	})
	if err != nil {
		t.Fatalf("NewTargetAllowlist unexpected error: %v", err)
	}

	allowed := []string{
		"example.com",
		"EXAMPLE.COM.",
		"youtube.com",
		"www.youtube.com",
		"rr1.sn-abc.googlevideo.com",
		"1.1.1.1",
		"::ffff:1.1.1.1",
		"8.8.8.8",
		"8.8.8.254",
		"2606:4700:4700::1111",
		"[2606:4700:4700::1111]",
		"2606:4700:1234::1",
	}
	for _, host := range allowed {
		if err := al.Validate(host); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", host, err)
		}
	}

	blocked := []string{
		"",
		"sub.example.com",
		"evil-youtube.com",
		"notyoutube.com",
		"google.com",
		"1.1.1.2",
		"8.8.9.1",
		"2001:4860:4860::8888",
	}
	for _, host := range blocked {
		if err := al.Validate(host); err == nil {
			t.Errorf("Validate(%q) = nil, want error", host)
		}
	}

	// Invalid entries should fail at startup.
	for _, bad := range []string{"1.2.3.4/99", "*youtube.com", "foo..bar.com", "a.*.example.com"} {
		if _, err := NewTargetAllowlist([]string{bad}); err == nil {
			t.Errorf("NewTargetAllowlist([%q]) = nil error, want error", bad)
		}
	}
}

func TestHandleSocks5ConnectTargetAllowlist(t *testing.T) {
	al, err := NewTargetAllowlist([]string{"*.youtube.com", "1.1.1.1"})
	if err != nil {
		t.Fatalf("NewTargetAllowlist error: %v", err)
	}
	srv := &Socks5Server{opts: &Socks5ServerOptions{TargetAllowlist: al}}

	// Non-listed targets are rejected with socks5 ruleFailure.
	for _, host := range []string{"google.com", "8.8.8.8", "evil-youtube.com"} {
		fc := &fakeConn{}
		req := &request{
			conn:     fc,
			destAddr: &addrSpec{fqdn: host, port: 443},
			user:     &User{username: "0716share"},
		}
		err := srv.handleSocks5Connect(req)
		if err == nil {
			t.Fatalf("handleSocks5Connect(%q) = nil, want error", host)
		}
		reply := fc.buf.Bytes()
		if len(reply) < 2 || reply[0] != socks5Version || reply[1] != ruleFailure {
			t.Fatalf("handleSocks5Connect(%q) wrote reply %x, want socks5 ruleFailure", host, reply)
		}
	}

	// Listed targets pass allowlist check (failing later only on non-*net.TCPConn without ruleFailure).
	for _, host := range []string{"www.youtube.com", "1.1.1.1"} {
		fc := &fakeConn{}
		req := &request{
			conn:     fc,
			destAddr: &addrSpec{fqdn: host, port: 443},
			user:     &User{username: "0716share"},
		}
		err := srv.handleSocks5Connect(req)
		if err == nil || len(fc.buf.Bytes()) != 0 {
			t.Fatalf("handleSocks5Connect(%q) err=%v reply=%x, want pass allowlist check", host, err, fc.buf.Bytes())
		}
	}
}

