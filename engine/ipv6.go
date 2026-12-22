package engine

import (
	"net"
	"net/netip"
)

// routeProbes are a.root-servers.net per network; a UDP dial selects a route and sends nothing.
var routeProbes = map[string]string{
	"udp4": "198.41.0.4:53",
	"udp6": "[2001:503:ba3e::2:30]:53",
}

// dialFunc opens a connection, as net.Dial does.
type dialFunc func(network, address string) (net.Conn, error)

// shouldAutoDisableIPv6 reports whether a run with net.ipv6 enabled must turn it off.
func shouldAutoDisableIPv6(req RunRequest, enabled bool, dial dialFunc) bool {
	if req.IPv6 != nil || req.SkipIPv6Detect || !enabled {
		return false
	}
	_, ok := LocalSource("udp6", dial)
	return !ok
}

// LocalSource returns the usable source address dial picks for a global address on network udp4 or udp6.
func LocalSource(network string, dial func(network, address string) (net.Conn, error)) (netip.Addr, bool) {
	probe, ok := routeProbes[network]
	if !ok {
		return netip.Addr{}, false
	}
	conn, err := dial(network, probe)
	if err != nil {
		return netip.Addr{}, false
	}
	defer conn.Close()
	local, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(local.IP)
	if network == "udp4" {
		addr = addr.Unmap()
	}
	// Wrong family, or an IPv4-mapped address on an IPv6 socket.
	if !ok || addr.Is4() != (network == "udp4") || addr.Is4In6() {
		return netip.Addr{}, false
	}
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() {
		return netip.Addr{}, false
	}
	return addr, true
}
