package socks5

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

var (
	// RFC 1122 "this network" (0.0.0.0/8)
	thisNetPrefix = netip.MustParsePrefix("0.0.0.0/8")
	// RFC 6598 Carrier-Grade NAT shared address space (100.64.0.0/10)
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	// RFC 1112 reserved / limited broadcast space (240.0.0.0/4)
	reservedV4Prefix = netip.MustParsePrefix("240.0.0.0/4")
)

// ValidateTargetHost rejects localhost, local/internal/single-label hostnames,
// legacy numeric IPv4 notations, and non-public IP addresses before proxying.
func ValidateTargetHost(rawHost string) error {
	host := strings.ToLower(strings.TrimSpace(rawHost))
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSpace(host[1 : len(host)-1])
	}
	host = strings.TrimRight(host, ".")
	if host == "" {
		return fmt.Errorf("empty target host")
	}

	if strings.ContainsAny(host, " \t\r\n/\\") {
		return fmt.Errorf("invalid target host %q", rawHost)
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		return validateTargetAddr(addr, rawHost)
	}

	if host == "localhost" ||
		host == "ip6-localhost" ||
		host == "ip6-loopback" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("forbidden local target host %q", rawHost)
	}

	// Public DNS hostnames must contain at least one dot (rejects single-label
	// names like "localhostwp-content", "intranet", or decimal/hex IPs like "2130706433").
	dotIdx := strings.LastIndexByte(host, '.')
	if dotIdx <= 0 || dotIdx == len(host)-1 {
		return fmt.Errorf("invalid non-public target host %q", rawHost)
	}

	// Reject malformed empty labels such as "a..b".
	if strings.Contains(host, "..") {
		return fmt.Errorf("invalid target host %q", rawHost)
	}

	// RFC 3696: valid public TLDs are never purely numeric (blocks legacy inet_aton
	// forms such as "127.1", "0177.0.0.1", and "0x7f.0.0.1").
	tld := host[dotIdx+1:]
	if isNumericLabel(tld) {
		return fmt.Errorf("invalid numeric TLD in target host %q", rawHost)
	}

	return nil
}

// ValidateTargetPort allows only ports 80 and 443 unless allowAllPorts is true.
func ValidateTargetPort(port int, allowAllPorts bool) error {
	if port <= 0 || port > 65535 {
		return fmt.Errorf("invalid target port %d", port)
	}
	if !allowAllPorts && port != 80 && port != 443 {
		return fmt.Errorf("forbidden target port %d (only 80 and 443 are allowed)", port)
	}
	return nil
}

// ValidateTargetIP rejects non-public IP addresses (e.g. after DNS resolution).
func ValidateTargetIP(ip net.IP) error {
	if len(ip) == 0 {
		return fmt.Errorf("empty target ip")
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return fmt.Errorf("invalid target ip %q", ip.String())
	}
	return validateTargetAddr(addr, ip.String())
}

func validateTargetAddr(rawAddr netip.Addr, rawInput string) error {
	if rawAddr.Zone() != "" {
		return fmt.Errorf("forbidden scoped ip %q", rawInput)
	}

	addr := rawAddr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsUnspecified() ||
		addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		thisNetPrefix.Contains(addr) ||
		cgnatPrefix.Contains(addr) ||
		reservedV4Prefix.Contains(addr) {
		return fmt.Errorf("forbidden non-public target ip %q", rawInput)
	}

	return nil
}

func isNumericLabel(label string) bool {
	if label == "" {
		return false
	}
	if strings.HasPrefix(label, "0x") && len(label) > 2 {
		for i := 2; i < len(label); i++ {
			c := label[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			return false
		}
	}
	return true
}

