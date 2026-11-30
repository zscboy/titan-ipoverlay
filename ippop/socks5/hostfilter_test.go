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

