package address

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/internal/testhelpers"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/nsdiscovery"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/recursor"
	"codeberg.org/pawal/gonemaster/engine/recursor/recursortest"
	"codeberg.org/pawal/gonemaster/engine/test/internal/tctest"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

func TestAddress01DocumentationAddr(t *testing.T) {
	ctx := testContext(t)
	z := tctest.ZoneWithAddrs(t, "example", map[string][]string{
		"ns1.example": {"192.0.2.1"},
	})

	entries, err := Address01(ctx, z)
	if err != nil {
		t.Fatalf("address01: %v", err)
	}
	tctest.RequireTags(t, entries, "A01_DOCUMENTATION_ADDR", "A01_NO_GLOBALLY_REACHABLE_ADDR")
	tctest.RequireNoTag(t, entries, "A01_GLOBALLY_REACHABLE_ADDR")
	entry := tctest.RequireTag(t, entries, "A01_DOCUMENTATION_ADDR")
	if _, ok := entry.Args["ns_list"]; ok {
		t.Fatalf("did not expect legacy ns_list key in args")
	}
	endpoints := tctest.ServerEndpoints(t, entry.Args)
	if len(endpoints) != 1 || endpoints[0] != "ns1.example/192.0.2.1" {
		t.Fatalf("expected typed servers [ns1.example/192.0.2.1], got %v", endpoints)
	}
}

func TestAddress01NestedBlockGloballyReachable(t *testing.T) {
	ctx := testContext(t)
	z := tctest.ZoneWithAddrs(t, "example", map[string][]string{
		"blackhole.as112.arpa": {"2001:4:112::1"},
	})

	entries, err := Address01(ctx, z)
	if err != nil {
		t.Fatalf("address01: %v", err)
	}
	tctest.RequireNoTag(t, entries, "A01_ADDR_NOT_GLOBALLY_REACHABLE")
	entry := tctest.RequireTag(t, entries, "A01_GLOBALLY_REACHABLE_ADDR")
	endpoints := tctest.ServerEndpoints(t, entry.Args)
	if !slices.Equal(endpoints, []string{"blackhole.as112.arpa/2001:4:112::1"}) {
		t.Fatalf("servers = %v, want [blackhole.as112.arpa/2001:4:112::1]", endpoints)
	}
}

func TestAddress01IPv4Embedded(t *testing.T) {
	tests := []struct {
		name     string
		addr     string
		endpoint string
	}{
		{"IPv4-mapped embedding a documentation address", "::ffff:192.0.2.1", "ns1.example/::ffff:192.0.2.1"},
		{"IPv4-compatible", "::198.51.100.1", "ns1.example/::c633:6401"},
		{"NAT64 well-known prefix", "64:ff9b::198.51.100.1", "ns1.example/64:ff9b::c633:6401"},
		{"NAT64 local-use prefix", "64:ff9b:1::c633:6401", "ns1.example/64:ff9b:1::c633:6401"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			z := tctest.ZoneWithAddrs(t, "example", map[string][]string{
				"ns1.example": {tt.addr},
			})

			entries, err := Address01(ctx, z)
			if err != nil {
				t.Fatalf("address01: %v", err)
			}
			entry := tctest.RequireTag(t, entries, "A01_IPV4_EMBEDDED_IPV6_ADDR")
			if endpoints := tctest.ServerEndpoints(t, entry.Args); !slices.Equal(endpoints, []string{tt.endpoint}) {
				t.Fatalf("servers = %v, want [%s]", endpoints, tt.endpoint)
			}
			tctest.RequireTag(t, entries, "A01_NO_GLOBALLY_REACHABLE_ADDR")
			tctest.RequireNoTag(t, entries, "A01_GLOBALLY_REACHABLE_ADDR", "A01_ADDR_NOT_GLOBALLY_REACHABLE",
				"A01_DOCUMENTATION_ADDR", "A01_LOCAL_USE_ADDR")
		})
	}
}

func TestAddress01IPv4EmbeddedBesideOtherCategories(t *testing.T) {
	ctx := testContext(t)
	z := tctest.ZoneWithAddrs(t, "example", map[string][]string{
		"ns1.example": {"::ffff:8.8.8.8"},
		"ns2.example": {"2001:db8::1"},
		"ns3.example": {"8.8.8.8"},
	})

	entries, err := Address01(ctx, z)
	if err != nil {
		t.Fatalf("address01: %v", err)
	}
	want := []string{"A01_GLOBALLY_REACHABLE_ADDR", "A01_DOCUMENTATION_ADDR", "A01_IPV4_EMBEDDED_IPV6_ADDR"}
	if tags := tctest.TagsWithPrefix(entries, "A01_"); !slices.Equal(tags, want) {
		t.Fatalf("tags = %v, want %v", tags, want)
	}
	for tag, endpoint := range map[string]string{
		"A01_GLOBALLY_REACHABLE_ADDR": "ns3.example/8.8.8.8",
		"A01_DOCUMENTATION_ADDR":      "ns2.example/2001:db8::1",
		"A01_IPV4_EMBEDDED_IPV6_ADDR": "ns1.example/::ffff:8.8.8.8",
	} {
		if endpoints := tctest.ServerEndpoints(t, tctest.RequireTag(t, entries, tag).Args); !slices.Equal(endpoints, []string{endpoint}) {
			t.Fatalf("%s servers = %v, want [%s]", tag, endpoints, endpoint)
		}
	}
}

// TestAddress01IPv4MappedAAAAFromWire pins that an unpacked AAAA record keeps the IPv4-mapped form.
func TestAddress01IPv4MappedAAAAFromWire(t *testing.T) {
	ctx := testContext(t)
	wire := tctest.Wire(t, tctest.Response(tctest.Additional(tctest.AAAARR("ns1.example.", "::ffff:192.0.2.1"))))
	rrs := wire.GetRecords("AAAA", "additional")
	if len(rrs) != 1 {
		t.Fatalf("AAAA records = %d, want 1", len(rrs))
	}
	aaaa, ok := rrs[0].(*dns.AAAA)
	if !ok {
		t.Fatalf("record = %T, want *dns.AAAA", rrs[0])
	}
	z := tctest.ZoneWithAddrs(t, "example", map[string][]string{
		"ns1.example": {aaaa.Addr.String()},
	})

	entries, err := Address01(ctx, z)
	if err != nil {
		t.Fatalf("address01: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "A01_IPV4_EMBEDDED_IPV6_ADDR")
	if endpoints := tctest.ServerEndpoints(t, entry.Args); !slices.Equal(endpoints, []string{"ns1.example/::ffff:192.0.2.1"}) {
		t.Fatalf("servers = %v, want [ns1.example/::ffff:192.0.2.1]", endpoints)
	}
}

func TestAddress01NoNameServersFound(t *testing.T) {
	ctx := testContext(t)
	z := tctest.ZoneWithAddrs(t, "example", map[string][]string{
		"ns.other": {},
	})

	entries, err := Address01(ctx, z)
	if err != nil {
		t.Fatalf("address01: %v", err)
	}
	tctest.RequireTags(t, entries, "A01_NO_NAME_SERVERS_FOUND")
}

// TestAddress01EmitsCNAMETagForUnresolvableNS verifies that when the
// delegation/zone NS discovery returns an address-less NSItem carrying a
// *recursor.CNAMEError, Address01 emits the matching CNAME_* tag. The same
// failing name appears in both the delegation and zone views, so the test
// also asserts the tag is logged exactly once (dedup by query_name).
func TestAddress01EmitsCNAMETagForUnresolvableNS(t *testing.T) {
	ctx := testContext(t)

	cnameErr := &recursor.CNAMEError{
		Reason: recursor.CNAMEUnresolved,
		Name:   "ns.outside.test",
		Target: "loop.outside.test",
		Detail: "loop",
	}
	delItems := []nsdiscovery.NSItem{
		{Name: dnsname.New("ns1.example"), Address: netip.MustParseAddr("192.0.2.1"), HasAddress: true},
		{Name: dnsname.New("ns.outside.test"), Err: cnameErr},
	}
	zoneItems := []nsdiscovery.NSItem{
		{Name: dnsname.New("ns.outside.test"), Err: cnameErr},
	}
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return delItems, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return zoneItems, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("new zone: %v", err)
	}

	entries, err := Address01(ctx, &z)
	if err != nil {
		t.Fatalf("address01: %v", err)
	}

	count := 0
	for _, e := range entries {
		if e != nil && e.Tag == "CNAME_TARGET_UNRESOLVED" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one CNAME_TARGET_UNRESOLVED entry, got %d", count)
	}

	entry := tctest.RequireTag(t, entries, "CNAME_TARGET_UNRESOLVED")
	if got := entry.Args["query_name"]; got != "ns.outside.test" {
		t.Fatalf("query_name: got %#v, want ns.outside.test", got)
	}
	if got := entry.Args["cname_target"]; got != "loop.outside.test" {
		t.Fatalf("cname_target: got %#v, want loop.outside.test", got)
	}
}

func TestAddress02NameserversIPWithReverse(t *testing.T) {
	ctx := testContext(t)
	ptrName := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.1"))

	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		if strings.EqualFold(q.Name, ptrName) && strings.EqualFold(q.Type, "PTR") {
			return ptrPacket(q.Name, "a.root.")
		}
		return packet.Packet{}
	})

	entries, err := Address02(ctx, z)
	if err != nil {
		t.Fatalf("address02: %v", err)
	}
	tctest.RequireTags(t, entries, "NAMESERVERS_IP_WITH_REVERSE")
}

func TestAddress02NameserverIPWithoutReverse(t *testing.T) {
	ctx := testContext(t)
	ptrName := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.1"))

	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		if strings.EqualFold(q.Name, ptrName) && strings.EqualFold(q.Type, "PTR") {
			return noAnswerPacket(q.Name, "PTR")
		}
		return packet.Packet{}
	})

	entries, err := Address02(ctx, z)
	if err != nil {
		t.Fatalf("address02: %v", err)
	}
	tctest.RequireTags(t, entries, "NAMESERVER_IP_WITHOUT_REVERSE")
}

// A reverse lookup may run through a CNAME (RFC 2181 section 10.2): Address02
// must follow it and report NAMESERVERS_IP_WITH_REVERSE. The target is kept
// in-bailiwick so the fake recursor resolves it without cross-zone delegation.
func TestAddress02ReverseThroughCNAME(t *testing.T) {
	ctx := testContext(t)
	ptrName := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.1"))
	const cnameTarget = "host.1.2.0.192.in-addr.arpa."

	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		if strings.EqualFold(q.Name, ptrName) && strings.EqualFold(q.Type, "PTR") {
			return cnamePacket(q.Name, cnameTarget)
		}
		if strings.EqualFold(q.Name, cnameTarget) && strings.EqualFold(q.Type, "PTR") {
			return ptrPacket(cnameTarget, "a.root.")
		}
		return packet.Packet{}
	})

	entries, err := Address02(ctx, z)
	if err != nil {
		t.Fatalf("address02: %v", err)
	}
	tctest.RequireTags(t, entries, "NAMESERVERS_IP_WITH_REVERSE")
	tctest.RequireNoTag(t, entries, "NAMESERVER_IP_WITHOUT_REVERSE", "NO_RESPONSE_PTR_QUERY")
}

// cnameNSZones returns zone "tested" with NS names ns.self, a CNAME to itself, and ns1.tested.
func cnameNSZones(t *testing.T) []recursortest.Zone {
	t.Helper()
	var zones []recursortest.Zone
	for _, shape := range recursortest.Shapes() {
		if shape.Name == "cname self-loop" {
			zones = shape.Zones
		}
	}
	if len(zones) == 0 {
		t.Fatalf("no cname self-loop shape")
	}
	return append(zones, recursortest.Zone{
		Name: "tested", NS: []string{"ns.self", "ns1.tested"}, Glue: map[string]string{"ns1.tested": "192.0.2.50"},
		Answer: func(qname string, qtype string) packet.Packet {
			switch {
			case qname == "tested" && qtype == "NS":
				return tctest.Response(tctest.Answers(tctest.NSRR("tested", "ns.self"), tctest.NSRR("tested", "ns1.tested")))
			case qname == "ns1.tested" && qtype == "A":
				return tctest.Response(tctest.Answers(tctest.ARR(qname, "192.0.2.50")))
			}
			return tctest.Response(tctest.Authority(tctest.SOARR("tested")))
		},
	})
}

func TestAddressCNAMEOnNSName(t *testing.T) {
	tests := []struct {
		name string
		run  func(context.Context, *zone.Zone) ([]*logger.Entry, error)
	}{
		{"address02", Address02},
		{"address03", Address03},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			r, _ := recursortest.Recursor(t, ctx, cnameNSZones(t)...)
			z := tctest.Zone(t, "tested", r)

			entries, err := tt.run(ctx, z)
			if err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			var cname []*logger.Entry
			for _, e := range entries {
				if e.Tag == "CNAME_TARGET_UNRESOLVED" {
					cname = append(cname, e)
				}
			}
			if len(cname) != 1 {
				t.Fatalf("CNAME_TARGET_UNRESOLVED entries = %d, want 1", len(cname))
			}
			if got := cname[0].Args["query_name"]; got != "ns.self" {
				t.Fatalf("query_name = %v, want ns.self", got)
			}
			tctest.RequireTags(t, entries, "TEST_CASE_END")
		})
	}
}

func TestAddress02NonCNAMEErrorAborts(t *testing.T) {
	ctx := testContext(t)
	boom := errors.New("resolver failure")
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, boom
	})
	z := tctest.ZoneWithAddrs(t, "example", map[string][]string{"ns1.example": {"192.0.2.1"}})

	entries, err := Address02(ctx, z)
	if !errors.Is(err, boom) {
		t.Fatalf("expected the non-CNAME error to propagate, got: %v", err)
	}
	tctest.RequireNoTag(t, entries, "CNAME_TARGET_UNRESOLVED")
}

func TestAddress03PTRMatch(t *testing.T) {
	ctx := testContext(t)
	ptrName := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.1"))

	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		if strings.EqualFold(q.Name, ptrName) && strings.EqualFold(q.Type, "PTR") {
			return ptrPacket(q.Name, "a.root.")
		}
		return packet.Packet{}
	})

	entries, err := Address03(ctx, z)
	if err != nil {
		t.Fatalf("address03: %v", err)
	}
	tctest.RequireTags(t, entries, "NAMESERVER_IP_PTR_MATCH")
}

func TestAddress03PTRMismatch(t *testing.T) {
	ctx := testContext(t)
	ptrName := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.1"))

	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		if strings.EqualFold(q.Name, ptrName) && strings.EqualFold(q.Type, "PTR") {
			return ptrPacket(q.Name, "ptr.example.")
		}
		return packet.Packet{}
	})

	entries, err := Address03(ctx, z)
	if err != nil {
		t.Fatalf("address03: %v", err)
	}
	tctest.RequireTags(t, entries, "NAMESERVER_IP_PTR_MISMATCH")
}

// parallelPTRRoots refers PTR queries from two roots to a gated server answering with ptr.
func parallelPTRRoots(t *testing.T, ctx context.Context, ptr func(name string) packet.Packet) (*recursor.Recursor, *tctest.Gate) {
	t.Helper()
	r := tctest.Recursor(t, map[string]map[string][]string{
		".": {"a.root": {"192.0.2.1"}, "b.root": {"192.0.2.2"}},
	})
	referral := func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "PTR") {
			return tctest.Response(tctest.NotAuthoritative(),
				tctest.Authority(tctest.NSRR("in-addr.arpa", "ns.in-addr.arpa.")),
				tctest.Additional(tctest.ARR("ns.in-addr.arpa", "192.0.2.3")))
		}
		return packet.Packet{}
	}
	tctest.NSOn(t, ctx, r, "a.root", "192.0.2.1", referral)
	tctest.NSOn(t, ctx, r, "b.root", "192.0.2.2", referral)
	gate := tctest.NewGate()
	tctest.NSOn(t, ctx, r, "ns.in-addr.arpa", "192.0.2.3", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "PTR") {
			gate.Arrive(q.Name)
			return ptr(q.Name)
		}
		return packet.Packet{}
	})
	return r, gate
}

func TestAddress02ParallelPTRQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		baseCtx, prof, _ := testhelpers.Context(t)
		prof.Resolver.Defaults.Parallel = 2

		r, gate := parallelPTRRoots(t, baseCtx, func(name string) packet.Packet { return noAnswerPacket(name, "PTR") })

		z := tctest.Zone(t, ".", r)

		done := make(chan struct{})
		var entries []*logger.Entry
		var addrErr error
		go func() {
			entries, addrErr = Address02(baseCtx, z)
			close(done)
		}()

		ptr1 := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.1"))
		ptr2 := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.2"))

		synctest.Wait()
		gate.RequireInFlight(t, ptr1, ptr2)
		gate.Release()

		<-done
		if addrErr != nil {
			t.Fatalf("address02: %v", addrErr)
		}

		var ips []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "NAMESERVER_IP_WITHOUT_REVERSE" {
				continue
			}
			if ip, ok := entry.Args["address"].(string); ok {
				ips = append(ips, ip)
			}
		}
		if len(ips) != 2 {
			t.Fatalf("expected 2 reverse-missing entries, got %v", ips)
		}
		if ips[0] != "192.0.2.1" || ips[1] != "192.0.2.2" {
			t.Fatalf("expected deterministic log order, got %v", ips)
		}
	})
}

func TestAddress03ParallelPTRQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		baseCtx, prof, _ := testhelpers.Context(t)
		prof.Resolver.Defaults.Parallel = 2

		r, gate := parallelPTRRoots(t, baseCtx, func(name string) packet.Packet { return ptrPacket(name, "ptr.example.") })

		z := tctest.Zone(t, ".", r)

		done := make(chan struct{})
		var entries []*logger.Entry
		var addrErr error
		go func() {
			entries, addrErr = Address03(baseCtx, z)
			close(done)
		}()

		ptr1 := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.1"))
		ptr2 := dnsutil.ReverseAddr(netip.MustParseAddr("192.0.2.2"))

		synctest.Wait()
		gate.RequireInFlight(t, ptr1, ptr2)
		gate.Release()

		<-done
		if addrErr != nil {
			t.Fatalf("address03: %v", addrErr)
		}

		var ips []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "NAMESERVER_IP_PTR_MISMATCH" {
				continue
			}
			if ip, ok := entry.Args["address"].(string); ok {
				ips = append(ips, ip)
			}
		}
		if len(ips) != 2 {
			t.Fatalf("expected 2 mismatch entries, got %v", ips)
		}
		if ips[0] != "192.0.2.1" || ips[1] != "192.0.2.2" {
			t.Fatalf("expected deterministic log order, got %v", ips)
		}
	})
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, _, _ := testhelpers.Context(t)
	return ctx
}

// These responses come from a recursor, so none of them set the AA bit.
func nsPacket(zoneName string, nsName string) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Answers(tctest.NSRR(zoneName, nsName)))
}

func ptrPacket(owner string, targets ...string) packet.Packet {
	rrs := make([]dns.RR, 0, len(targets))
	for _, target := range targets {
		rrs = append(rrs, tctest.PTRRR(owner, target))
	}
	return tctest.Response(tctest.NotAuthoritative(), tctest.Answers(rrs...))
}

func cnamePacket(owner string, target string) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Answers(tctest.CNAMERR(owner, target)))
}

func noAnswerPacket(owner string, qtype string) packet.Packet {
	if qtype == "" {
		qtype = "A"
	}
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Question(owner, dns.StringToType[strings.ToUpper(qtype)]))
}
