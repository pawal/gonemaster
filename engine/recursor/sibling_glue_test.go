package recursor

import (
	"maps"
	"net/netip"
	"slices"
	"testing"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
)

func TestSiblingGlue(t *testing.T) {
	referral := dnstest.From(dnstest.Referral("child.com", "ns.child.com", "ns.sib.com", "ns.other.org"), dnstest.Additional(
		dnstest.ARR("ns.child.com", "192.0.2.1"),
		dnstest.ARR("ns.sib.com", "192.0.2.3"),
		dnstest.ARR("ns.sib.com", "192.0.2.2"),
		dnstest.ARR("ns.sib.com", "192.0.2.2"),
		dnstest.AAAARR("ns.sib.com", "2001:db8::2"),
		dnstest.ARR("ns.other.org", "192.0.2.4"),
		dnstest.ARR("stray.com", "192.0.2.5"),
	))
	nsNames := map[string]string{"ns.child.com": "ns.child.com", "ns.sib.com": "ns.sib.com", "ns.other.org": "ns.other.org"}
	inDomain := map[string]bool{"ns.child.com": true}
	tests := []struct {
		name   string
		parent string
		want   map[string][]string
	}{
		{"below the parent zone", "com", map[string][]string{"ns.sib.com": {"192.0.2.2", "192.0.2.3", "2001:db8::2"}}},
		{"root parent", ".", map[string][]string{"ns.sib.com": {"192.0.2.2", "192.0.2.3", "2001:db8::2"}, "ns.other.org": {"192.0.2.4"}}},
		{"unknown parent", "", map[string][]string{}},
		{"parent without the names", "net", map[string][]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := siblingGlue(referral, nsNames, inDomain, tt.parent)
			if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(tt.want))) {
				t.Fatalf("names = %v, want %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(tt.want)))
			}
			for name, want := range tt.want {
				var addrs []string
				for _, addr := range got[name] {
					addrs = append(addrs, netip.Addr.String(addr))
				}
				if !slices.Equal(addrs, want) {
					t.Fatalf("%s = %v, want %v", name, addrs, want)
				}
			}
		})
	}
}
