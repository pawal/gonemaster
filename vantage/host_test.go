package vantage

import "testing"

func TestSourceDialer(t *testing.T) {
	tests := []struct {
		name      string
		network   string
		source    string
		wantLocal string
		wantErr   string
	}{
		{name: "chosen by the host", network: "udp4"},
		{name: "IPv4", network: "udp4", source: "198.51.100.7", wantLocal: "198.51.100.7:0"},
		{name: "IPv6", network: "udp6", source: "2001:db8:7::7", wantLocal: "[2001:db8:7::7]:0"},
		{name: "IPv6 on udp4", network: "udp4", source: "2001:db8:7::7", wantErr: "source address 2001:db8:7::7 is not usable on udp4"},
		{name: "IPv4 on udp6", network: "udp6", source: "198.51.100.7", wantErr: "source address 198.51.100.7 is not usable on udp6"},
		{name: "not an address", network: "udp4", source: "eth0", wantErr: `source address: ParseAddr("eth0"): unable to parse IP`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialer, err := sourceDialer(tt.network, tt.source)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("error = %v, want %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			local := ""
			if dialer.LocalAddr != nil {
				local = dialer.LocalAddr.String()
			}
			if local != tt.wantLocal {
				t.Fatalf("local address = %q, want %q", local, tt.wantLocal)
			}
		})
	}
}

func TestDetectSourceNotOnHost(t *testing.T) {
	// A real UDP socket; the bind fails and nothing is sent.
	got, err := DetectSource("udp4", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("source = %q, want none", got)
	}
}

func TestDetectSourceInvalid(t *testing.T) {
	if _, err := DetectSource("udp6", "eth0"); err == nil {
		t.Fatal("error = nil, want an address error")
	}
}
