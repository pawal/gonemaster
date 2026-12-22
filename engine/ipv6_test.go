package engine

import (
	"errors"
	"net"
	"slices"
	"testing"
)

// routeConn is a dialed UDP socket that only reports its source address.
type routeConn struct {
	net.Conn
	local net.Addr
}

func (c routeConn) LocalAddr() net.Addr { return c.local }
func (c routeConn) Close() error        { return nil }

// udpSource is a source address the kernel could pick for the probe.
func udpSource(ip string) net.Addr { return &net.UDPAddr{IP: net.ParseIP(ip), Port: 40000} }

// dialFrom returns a dialer whose socket has local as its source address.
func dialFrom(local net.Addr) dialFunc {
	return func(string, string) (net.Conn, error) { return routeConn{local: local}, nil }
}

// noRoute fails as connect(2) does without an IPv6 route.
func noRoute(string, string) (net.Conn, error) { return nil, errors.New("network is unreachable") }

func TestLocalSource(t *testing.T) {
	probeDials := map[string][]string{
		"udp4": {"udp4 198.41.0.4:53"},
		"udp6": {"udp6 [2001:503:ba3e::2:30]:53"},
	}
	ipv4Bytes := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1).To4(), Port: 40000}
	for _, tc := range []struct {
		name    string
		network string
		dial    dialFunc
		want    string
	}{
		{"global source", "udp6", dialFrom(udpSource("2001:db8::4")), "2001:db8::4"},
		{"ULA source behind NAT66", "udp6", dialFrom(udpSource("fd00:a605:ec08::4")), "fd00:a605:ec08::4"},
		{"no route", "udp6", noRoute, ""},
		{"link-local source", "udp6", dialFrom(udpSource("fe80::7e1e:52ff:fe3f:368c")), ""},
		{"loopback source", "udp6", dialFrom(udpSource("::1")), ""},
		{"unspecified source", "udp6", dialFrom(udpSource("::")), ""},
		{"IPv4-mapped source", "udp6", dialFrom(udpSource("::ffff:192.0.2.1")), ""},
		{"IPv4 source", "udp6", dialFrom(ipv4Bytes), ""},
		{"non-UDP source", "udp6", dialFrom(&net.TCPAddr{IP: net.ParseIP("2001:db8::4"), Port: 40000}), ""},
		{"IPv4 global source", "udp4", dialFrom(udpSource("192.0.2.1")), "192.0.2.1"},
		{"IPv4 four-byte source", "udp4", dialFrom(ipv4Bytes), "192.0.2.1"},
		{"IPv4 private source behind NAT", "udp4", dialFrom(udpSource("10.0.0.4")), "10.0.0.4"},
		{"IPv4 no route", "udp4", noRoute, ""},
		{"IPv4 link-local source", "udp4", dialFrom(udpSource("169.254.1.1")), ""},
		{"IPv4 loopback source", "udp4", dialFrom(udpSource("127.0.0.1")), ""},
		{"IPv4 unspecified source", "udp4", dialFrom(udpSource("0.0.0.0")), ""},
		{"IPv6 source on udp4", "udp4", dialFrom(udpSource("2001:db8::4")), ""},
		{"unknown network", "tcp", dialFrom(udpSource("2001:db8::4")), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials []string
			dial := func(network, address string) (net.Conn, error) {
				dials = append(dials, network+" "+address)
				return tc.dial(network, address)
			}
			got, ok := LocalSource(tc.network, dial)
			if ok != (tc.want != "") || (ok && got.String() != tc.want) {
				t.Fatalf("LocalSource(%q) = %v, %t, want %q", tc.network, got, ok, tc.want)
			}
			if !slices.Equal(dials, probeDials[tc.network]) {
				t.Fatalf("dials = %v, want %v", dials, probeDials[tc.network])
			}
		})
	}
}

func TestShouldAutoDisableIPv6(t *testing.T) {
	off := false
	probe := []string{"udp6 [2001:503:ba3e::2:30]:53"}
	for _, tc := range []struct {
		name      string
		req       RunRequest
		enabled   bool
		routed    bool
		want      bool
		wantDials []string
	}{
		{name: "routed", enabled: true, routed: true, want: false, wantDials: probe},
		{name: "not routed", enabled: true, want: true, wantDials: probe},
		{name: "profile has IPv6 off", enabled: false},
		{name: "request sets IPv6", req: RunRequest{IPv6: &off}, enabled: true},
		{name: "detection skipped", req: RunRequest{SkipIPv6Detect: true}, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials []string
			dial := func(network, address string) (net.Conn, error) {
				dials = append(dials, network+" "+address)
				if !tc.routed {
					return noRoute(network, address)
				}
				return routeConn{local: udpSource("fd00::4")}, nil
			}
			if got := shouldAutoDisableIPv6(tc.req, tc.enabled, dial); got != tc.want {
				t.Fatalf("shouldAutoDisableIPv6 = %t, want %t", got, tc.want)
			}
			if !slices.Equal(dials, tc.wantDials) {
				t.Fatalf("dials = %v, want %v", dials, tc.wantDials)
			}
		})
	}
}

func TestEffectiveProfileSkipIPv6DetectKeepsProfileValue(t *testing.T) {
	p, err := EffectiveProfile(RunRequest{SkipIPv6Detect: true})
	if err != nil {
		t.Fatalf("EffectiveProfile: %v", err)
	}
	if !p.Net.IPv6 {
		t.Fatalf("net.ipv6 = %t, want true", p.Net.IPv6)
	}
}
