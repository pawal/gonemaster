package vantage

import (
	"fmt"
	"net"
	"net/netip"

	"codeberg.org/pawal/gonemaster/engine"
)

// DetectSource returns the source address this host uses on network udp4 or udp6, empty when it has none.
// A non-empty source is the configured address; no packet is sent.
func DetectSource(network, source string) (string, error) {
	dialer, err := sourceDialer(network, source)
	if err != nil {
		return "", err
	}
	addr, ok := engine.LocalSource(network, dialer.Dial)
	if !ok {
		return "", nil
	}
	return addr.String(), nil
}

func sourceDialer(network, source string) (*net.Dialer, error) {
	if source == "" {
		return &net.Dialer{}, nil
	}
	addr, err := netip.ParseAddr(source)
	if err != nil {
		return nil, fmt.Errorf("source address: %w", err)
	}
	if addr.Is4() != (network == "udp4") {
		return nil, fmt.Errorf("source address %s is not usable on %s", source, network)
	}
	return &net.Dialer{LocalAddr: net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, 0))}, nil
}
