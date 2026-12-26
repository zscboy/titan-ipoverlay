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

func normalizeHost(rawHost string) string {
	host := strings.ToLower(strings.TrimSpace(rawHost))
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimSpace(host[1 : len(host)-1])
	}
	return strings.TrimRight(host, ".")
}

// TargetAllowlist restricts proxy targets to an explicit set of domains,
// wildcard domains (*.example.com), IP addresses, or CIDR prefixes.
// A nil or empty allowlist imposes no restriction.
type TargetAllowlist struct {
	enabled    bool
	exactHosts map[string]struct{}
	suffixes   []string
	exactIPs   map[netip.Addr]struct{}
	prefixes   []netip.Prefix
}

// NewTargetAllowlist compiles a list of allowed target domains, wildcard domains
// (*.example.com or .example.com), IP addresses, or CIDR prefixes.
// Returns (nil, nil) when entries has no non-empty items (no restriction).
func NewTargetAllowlist(entries []string) (*TargetAllowlist, error) {
	al := &TargetAllowlist{
		exactHosts: make(map[string]struct{}),
		exactIPs:   make(map[netip.Addr]struct{}),
	}

	for _, raw := range entries {
		entry := normalizeHost(raw)
		if entry == "" {
			continue
		}
		al.enabled = true

		if strings.Contains(entry, "/") {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid AllowedTargets CIDR %q: %w", raw, err)
			}
			al.prefixes = append(al.prefixes, prefix.Masked())
			continue
		}

		if addr, err := netip.ParseAddr(entry); err == nil {
			if addr.Zone() != "" {
				return nil, fmt.Errorf("invalid AllowedTargets scoped ip %q", raw)
			}
			al.exactIPs[addr.Unmap()] = struct{}{}
			continue
		}

		if strings.HasPrefix(entry, "*.") || strings.HasPrefix(entry, ".") {
			suffix := strings.TrimPrefix(entry, "*")
			suffix = strings.TrimPrefix(suffix, ".")
			if suffix == "" || strings.ContainsAny(suffix, "* \t\r\n/\\") || strings.Contains(suffix, "..") {
				return nil, fmt.Errorf("invalid AllowedTargets wildcard domain %q", raw)
			}
			al.suffixes = append(al.suffixes, suffix)
			continue
		}

		if strings.ContainsAny(entry, "* \t\r\n/\\") || strings.Contains(entry, "..") {
			return nil, fmt.Errorf("invalid AllowedTargets domain %q", raw)
		}
		al.exactHosts[entry] = struct{}{}
	}

	if !al.enabled {
		return nil, nil
	}
	return al, nil
}

// Validate checks whether rawHost matches the allowlist.
// When the allowlist is nil or disabled, all hosts are permitted.
func (al *TargetAllowlist) Validate(rawHost string) error {
	if al == nil || !al.enabled {
		return nil
	}

	host := normalizeHost(rawHost)
	if host == "" {
		return fmt.Errorf("target host %q is not in AllowedTargets", rawHost)
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if _, ok := al.exactIPs[addr]; ok {
			return nil
		}
		for _, prefix := range al.prefixes {
			if prefix.Contains(addr) {
				return nil
			}
		}
		return fmt.Errorf("target ip %q is not in AllowedTargets", rawHost)
	}

	if _, ok := al.exactHosts[host]; ok {
		return nil
	}
	for _, suffix := range al.suffixes {
		if host == suffix || (len(host) > len(suffix) && strings.HasSuffix(host, suffix) && host[len(host)-len(suffix)-1] == '.') {
			return nil
		}
	}

	return fmt.Errorf("target domain %q is not in AllowedTargets", rawHost)
}

// ValidateTargetHost rejects localhost, local/internal/single-label hostnames,
// legacy numeric IPv4 notations, and non-public IP addresses before proxying.
func ValidateTargetHost(rawHost string) error {
	host := normalizeHost(rawHost)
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

