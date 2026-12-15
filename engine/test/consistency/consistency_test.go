package consistency

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/constants"
	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/recursor/recursortest"
	"codeberg.org/pawal/gonemaster/engine/test/internal/tctest"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

func TestConsistency01MultipleSerials(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "ns1.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 2, "ns2.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency01(ctx, &z)
	if err != nil {
		t.Fatalf("consistency01: %v", err)
	}
	tctest.RequireTags(t, entries, "MULTIPLE_SOA_SERIALS", "SOA_SERIAL_VARIATION", "SOA_SERIAL")
	entry := tctest.RequireTag(t, entries, "SOA_SERIAL")
	if _, ok := entry.Args["servers"]; !ok {
		t.Fatalf("expected typed servers in SOA_SERIAL args: %#v", entry.Args)
	}
	if _, ok := entry.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
	}
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 1 || servers[0]["address"] != "192.0.2.1" {
		t.Fatalf("expected endpoint-preserving typed server for SOA_SERIAL, got %#v", entry.Args["servers"])
	}
}

// Serials 9 and 100 must be ordered numerically: a lexicographic string sort ranks
// "100" before "9" and computes a negative delta, which previously hid the variation
// entirely. The oldest must be 9, the newest 100, and ns1 (serving 9) is the laggard.
func TestConsistency01LexicalTrapSerialVariation(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 9, "ns1.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 100, "ns2.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency01(ctx, &z)
	if err != nil {
		t.Fatalf("consistency01: %v", err)
	}

	entry := tctest.RequireTag(t, entries, "SOA_SERIAL_VARIATION")
	if got := entry.Args["serial_min"]; got != "9" {
		t.Fatalf("expected serial_min=9 (oldest), got %#v", got)
	}
	if got := entry.Args["serial_max"]; got != "100" {
		t.Fatalf("expected serial_max=100 (newest), got %#v", got)
	}
	behind := tctest.EndpointsAt(entry.Args, "servers_behind")
	if len(behind) != 1 || behind[0] != "ns1.example/192.0.2.1" {
		t.Fatalf("expected servers_behind to name ns1.example/192.0.2.1, got %v", behind)
	}
}

// Near the 32-bit wrap boundary serial 1 is newer than 4294967294 under RFC 1982,
// so newest/oldest selection and the wrap-safe distance must treat 1 as the newest.
func TestConsistency01SerialWraparound(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 4294967294, "ns1.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "ns2.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency01(ctx, &z)
	if err != nil {
		t.Fatalf("consistency01: %v", err)
	}

	entry := tctest.RequireTag(t, entries, "SOA_SERIAL_VARIATION")
	if got := entry.Args["serial_min"]; got != "4294967294" {
		t.Fatalf("expected serial_min=4294967294 (oldest under RFC 1982), got %#v", got)
	}
	if got := entry.Args["serial_max"]; got != "1" {
		t.Fatalf("expected serial_max=1 (newest under RFC 1982), got %#v", got)
	}
	behind := tctest.EndpointsAt(entry.Args, "servers_behind")
	if len(behind) != 1 || behind[0] != "ns1.example/192.0.2.1" {
		t.Fatalf("expected servers_behind to name ns1.example/192.0.2.1 (serving the older serial), got %v", behind)
	}
}

func TestConsistency02MultipleRnames(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "ns1.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "ns2.example", "admin.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency02(ctx, &z)
	if err != nil {
		t.Fatalf("consistency02: %v", err)
	}
	tctest.RequireTags(t, entries, "MULTIPLE_SOA_RNAMES", "SOA_RNAME")
	entry := tctest.RequireTag(t, entries, "SOA_RNAME")
	if _, ok := entry.Args["servers"]; !ok {
		t.Fatalf("expected typed servers in SOA_RNAME args: %#v", entry.Args)
	}
	if _, ok := entry.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
	}
}

func TestConsistency03MultipleTimeSets(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "ns1.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "ns2.example", "hostmaster.example", 7200, 600, 86400, 60)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency03(ctx, &z)
	if err != nil {
		t.Fatalf("consistency03: %v", err)
	}
	tctest.RequireTags(t, entries, "MULTIPLE_SOA_TIME_PARAMETER_SET", "SOA_TIME_PARAMETER_SET")
	entry := tctest.RequireTag(t, entries, "SOA_TIME_PARAMETER_SET")
	if _, ok := entry.Args["servers"]; !ok {
		t.Fatalf("expected typed servers in SOA_TIME_PARAMETER_SET args: %#v", entry.Args)
	}
	if _, ok := entry.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
	}
}

func TestConsistency04MultipleNSSets(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "NS") {
			return nsPacket("example", []string{"ns1.example"})
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "NS") {
			return nsPacket("example", []string{"ns1.example", "ns2.example"})
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency04(ctx, &z)
	if err != nil {
		t.Fatalf("consistency04: %v", err)
	}
	tctest.RequireTags(t, entries, "MULTIPLE_NS_SET", "NS_SET")
	entry := tctest.RequireTag(t, entries, "NS_SET")
	if _, ok := entry.Args["nsname_list"]; ok {
		t.Fatalf("legacy key nsname_list should not be present: %#v", entry.Args)
	}
	nsSet, ok := entry.Args["ns_set_servers"].([]map[string]any)
	if !ok || len(nsSet) == 0 {
		t.Fatalf("expected typed ns_set_servers for NS_SET, got %#v", entry.Args["ns_set_servers"])
	}
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 1 || servers[0]["address"] != "192.0.2.1" {
		t.Fatalf("expected endpoint-preserving typed servers for NS_SET, got %#v", entry.Args["servers"])
	}
}

func TestConsistency04OneNSSetTypedServers(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "NS") {
			return nsPacket("example", []string{"ns1.example", "ns2.example"})
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "NS") {
			return nsPacket("example", []string{"ns1.example", "ns2.example"})
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency04(ctx, &z)
	if err != nil {
		t.Fatalf("consistency04: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "ONE_NS_SET")
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 2 {
		t.Fatalf("expected typed server list for ONE_NS_SET, got %#v", entry.Args["servers"])
	}
	if servers[0]["ns"] != "ns1.example" || servers[1]["ns"] != "ns2.example" {
		t.Fatalf("expected sorted typed servers for ONE_NS_SET, got %#v", servers)
	}
	if _, ok := entry.Args["nsname_list"]; ok {
		t.Fatalf("legacy key nsname_list should not be present: %#v", entry.Args)
	}
	tctest.RequireNoTag(t, entries, "INCONSISTENT_NS_TTL")
}

func TestConsistency04ParallelNSQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		gate := tctest.NewGate()
		hook := func(id string, nsNames []string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if strings.EqualFold(q.Type, "NS") {
					gate.Arrive(id)
					return nsPacket(q.Name, nsNames)
				}
				return packet.Packet{}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", hook("ns1", []string{"ns1.example"}))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", hook("ns2", []string{"ns1.example", "ns2.example"}))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns1}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns2}, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var consErr error
		go func() {
			entries, consErr = Consistency04(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if consErr != nil {
			t.Fatalf("consistency04: %v", consErr)
		}

		var order []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "NS_SET" {
				continue
			}
			if name := tctest.FirstServerName(entry.Args); name != "" {
				order = append(order, name)
			}
		}
		if len(order) != 2 {
			t.Fatalf("expected 2 NS_SET entries, got %v", order)
		}
		if order[0] != "ns1.example" || order[1] != "ns2.example" {
			t.Fatalf("expected deterministic log order, got %v", order)
		}
	})
}

// Two servers serving the same NS names but with different apex NS RRset TTLs must
// raise INCONSISTENT_NS_TTL with the observed min/max bounds, while the name-set
// comparison still reports a single consistent NS set.
func TestConsistency04InconsistentNSTTL(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "NS") {
			return nsPacketTTL("example", []string{"ns1.example", "ns2.example"}, 3600)
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "NS") {
			return nsPacketTTL("example", []string{"ns1.example", "ns2.example"}, 86400)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency04(ctx, &z)
	if err != nil {
		t.Fatalf("consistency04: %v", err)
	}

	tctest.RequireTags(t, entries, "ONE_NS_SET")
	entry := tctest.RequireTag(t, entries, "INCONSISTENT_NS_TTL")
	if got := entry.Args["count"]; got != 2 {
		t.Fatalf("expected count=2, got %#v", got)
	}
	if got := entry.Args["ttl_min"]; got != 3600 {
		t.Fatalf("expected ttl_min=3600, got %#v", got)
	}
	if got := entry.Args["ttl_max"]; got != 86400 {
		t.Fatalf("expected ttl_max=86400, got %#v", got)
	}
}

func TestConsistency05AddressesMatch(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example"), dnsname.New("ns2.example")}, nil
	})

	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		switch strings.ToUpper(q.Type) {
		case "A":
			switch strings.ToLower(q.Name) {
			case "ns1.example":
				return addrPacket(q.Name, "A", "192.0.2.1")
			case "ns2.example":
				return addrPacket(q.Name, "A", "192.0.2.2")
			}
		case "AAAA":
			switch strings.ToLower(q.Name) {
			case "ns1.example":
				return addrPacket(q.Name, "AAAA", "2001:db8::1")
			case "ns2.example":
				return addrPacket(q.Name, "AAAA", "2001:db8::2")
			}
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})

	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{nsPacketWithGlue(name, map[string][]string{
				"ns1.example": {"192.0.2.1", "2001:db8::1"},
				"ns2.example": {"192.0.2.2", "2001:db8::2"},
			})}, nil
		}
		return []packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

func TestConsistency05ChildZoneLame(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example")}, nil
	})

	nonAAPacket := func() packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		return packet.Packet{Msg: msg}
	}

	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		return nonAAPacket()
	})

	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})

	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, _ string, _ string) ([]packet.Packet, error) {
		return []packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")
	entry := tctest.RequireTag(t, entries, "CHILD_NS_FAILED")
	tctest.RequireArgShape(t, entry, tctest.ArgShape{NS: "auth.example", Address: "192.0.2.53"})
	tctest.RequireTags(t, entries, "CHILD_ZONE_LAME")
}

func TestConsistency05InBailiwickMismatch(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example")}, nil
	})

	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "A") && strings.EqualFold(q.Name, "ns1.example") {
			return addrPacket(q.Name, "A", "192.0.2.2")
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})

	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{nsPacketWithGlue(name, map[string][]string{
				"ns1.example": {"192.0.2.1"},
			})}, nil
		}
		return []packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")
	mismatch := tctest.RequireTag(t, entries, "IN_DOMAIN_ADDR_MISMATCH")
	if got := mismatch.Args["ns"]; got != "ns1.example" {
		t.Fatalf("expected ns=ns1.example, got %#v", got)
	}
	parent := tctest.EndpointsAt(mismatch.Args, "parent_servers")
	if len(parent) != 1 || parent[0] != "ns1.example/192.0.2.1" {
		t.Fatalf("expected parent_servers [ns1.example/192.0.2.1], got %v", parent)
	}
	zoneServers := tctest.EndpointsAt(mismatch.Args, "zone_servers")
	if !slices.Equal(zoneServers, []string{"ns1.example/192.0.2.2"}) {
		t.Fatalf("expected zone_servers [ns1.example/192.0.2.2], got %v", zoneServers)
	}
	if _, ok := mismatch.Args["parent_addresses"]; ok {
		t.Fatalf("legacy key parent_addresses should not be present: %#v", mismatch.Args)
	}
	if _, ok := mismatch.Args["zone_addresses"]; ok {
		t.Fatalf("legacy key zone_addresses should not be present: %#v", mismatch.Args)
	}
	// The mismatch already lists the child address.
	tctest.RequireNoTag(t, entries, "EXTRA_ADDRESS_CHILD")
}

func TestConsistency05ExtraAddressChild(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example")}, nil
	})

	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "A") && strings.EqualFold(q.Name, "ns1.example") {
			return tctest.Response(tctest.Answers(tctest.ARR(q.Name, "192.0.2.1"), tctest.ARR(q.Name, "192.0.2.2")))
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})

	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{nsPacketWithGlue(name, map[string][]string{
				"ns1.example": {"192.0.2.1"},
			})}, nil
		}
		return []packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "IN_DOMAIN_ADDR_MISMATCH", "ADDRESSES_MATCH")
	entry := tctest.RequireTag(t, entries, "EXTRA_ADDRESS_CHILD")
	if addresses := tctest.Strings(t, entry.Args, "addresses"); !slices.Equal(addresses, []string{"192.0.2.2"}) {
		t.Fatalf("expected addresses [192.0.2.2], got %v", addresses)
	}
	if _, ok := entry.Args["ns_ip_list"]; ok {
		t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
	}
}

func TestConsistency05DisjointParentChildNSDoesNotReportLame(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example")}, nil
	})

	tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, "example") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(q.Name, []string{"ns2.example"})
		}
		if strings.EqualFold(q.Name, "ns1.example") {
			return nxdomainPacket(q.Name)
		}
		if strings.EqualFold(q.Name, "ns2.example") {
			switch strings.ToUpper(q.Type) {
			case "A":
				return addrPacket(q.Name, "A", "192.0.2.2")
			case "AAAA":
				return addrPacket(q.Name, "AAAA", "2001:db8::2")
			}
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{nsPacketWithGlue(name, map[string][]string{
				"ns1.example": {"192.0.2.1"},
			})}, nil
		}
		return []packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "CHILD_ZONE_LAME")
	// The parent glues ns1 and the child answers NXDOMAIN for it, so the
	// child serves no address for a glued name. That is a missing record,
	// not glue pointing at the wrong address.
	missing := tctest.RequireTag(t, entries, "MISSING_ADDRESS_CHILD")
	if got := missing.Args["ns"]; got != "ns1.example" {
		t.Fatalf("expected ns=ns1.example, got %#v", got)
	}
	tctest.RequireNoTag(t, entries, "IN_DOMAIN_ADDR_MISMATCH")
	// ns2 is served only by the child and carries no glue, so it is outside
	// the address comparison. The parent/child NS disagreement is reported
	// by the NS set comparison, not as an extra address here.
	tctest.RequireNoTag(t, entries, "EXTRA_ADDRESS_CHILD")
}

// stubOutOfDomainDelegation stubs an empty child, parent glue, and recurse with lookup.
func stubOutOfDomainDelegation(t *testing.T, glue map[string][]string, lookup func(context.Context, *zone.Zone, string, string) (packet.Packet, error)) {
	t.Helper()
	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{}, nil
	})
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{}, nil
	})
	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{nsPacketWithGlue(name, glue)}, nil
		}
		return []packet.Packet{}, nil
	})
	tctest.Stub(t, &recurse, lookup)
}

func TestConsistency05OutOfBailiwickMismatch(t *testing.T) {
	ctx := tctest.Context(t)

	stubOutOfDomainDelegation(t, map[string][]string{"ns1.other": {"192.0.2.1"}},
		func(_ context.Context, _ *zone.Zone, name string, _ string) (packet.Packet, error) {
			return nxdomainPacket(name), nil
		})

	entries := runConsistency05(t, ctx, "example")
	mismatch := tctest.RequireTag(t, entries, "NOT_IN_DOMAIN_ADDR_MISMATCH")
	parent := tctest.EndpointsAt(mismatch.Args, "parent_servers")
	if len(parent) != 1 || parent[0] != "ns1.other/192.0.2.1" {
		t.Fatalf("expected parent_servers [ns1.other/192.0.2.1], got %v", parent)
	}
	if zoneServers := tctest.EndpointsAt(mismatch.Args, "zone_servers"); len(zoneServers) != 0 {
		t.Fatalf("expected empty zone_servers for OOB mismatch, got %v", zoneServers)
	}
	if _, ok := mismatch.Args["parent_addresses"]; ok {
		t.Fatalf("legacy key parent_addresses should not be present: %#v", mismatch.Args)
	}
	if _, ok := mismatch.Args["zone_addresses"]; ok {
		t.Fatalf("legacy key zone_addresses should not be present: %#v", mismatch.Args)
	}
}

func TestConsistency05OutOfDomainLookupSettlement(t *testing.T) {
	nonAANXDOMAIN := nxdomainPacket("ns1.other")
	nonAANXDOMAIN.Msg.Authoritative = false
	nodata := tctest.Response(tctest.Authority(tctest.SOARR("other", tctest.MName("ns1.other"),
		tctest.RName("hostmaster.other"), tctest.Serial(0), tctest.SOATimers(0, 0, 0, 0))))

	cases := []struct {
		name     string
		resp     packet.Packet
		err      error
		mismatch bool
	}{
		{name: "no response", resp: packet.Packet{}},
		{name: "lookup error", resp: packet.Packet{}, err: errors.New("timeout")},
		{name: "servfail", resp: tctest.Response(tctest.Rcode(dns.RcodeServerFailure))},
		{name: "non-authoritative nxdomain", resp: nonAANXDOMAIN},
		{name: "authoritative referral", resp: tctest.Response(tctest.Authority(tctest.NSRRs("other", "ns1.other")...))},
		{name: "authoritative nxdomain", resp: nxdomainPacket("ns1.other"), mismatch: true},
		{name: "authoritative nodata", resp: nodata, mismatch: true},
		{name: "other address", resp: addrPacket("ns1.other", "A", "192.0.2.9"), mismatch: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			stubOutOfDomainDelegation(t, map[string][]string{"ns1.other": {"192.0.2.1"}},
				func(_ context.Context, _ *zone.Zone, _ string, _ string) (packet.Packet, error) {
					return tc.resp, tc.err
				})

			entries := runConsistency05(t, ctx, "example")
			if tc.mismatch {
				tctest.RequireTag(t, entries, "NOT_IN_DOMAIN_ADDR_MISMATCH")
				return
			}
			tctest.RequireNoTag(t, entries, "NOT_IN_DOMAIN_ADDR_MISMATCH")
		})
	}
}

func TestConsistency05OutOfDomainComparesSettledFamilyOnly(t *testing.T) {
	cases := []struct {
		name     string
		aaaa     packet.Packet
		mismatch bool
	}{
		{name: "aaaa unanswered", aaaa: packet.Packet{}},
		{name: "aaaa authoritative nodata", aaaa: tctest.Response(tctest.Authority(tctest.SOARR("other", tctest.MName("ns1.other"),
			tctest.RName("hostmaster.other"), tctest.Serial(0), tctest.SOATimers(0, 0, 0, 0)))), mismatch: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			stubOutOfDomainDelegation(t, map[string][]string{"ns1.other": {"192.0.2.1", "2001:db8::1"}},
				func(_ context.Context, _ *zone.Zone, name string, qtype string) (packet.Packet, error) {
					if strings.EqualFold(qtype, "A") {
						return addrPacket(name, "A", "192.0.2.1"), nil
					}
					return tc.aaaa, nil
				})

			entries := runConsistency05(t, ctx, "example")
			if !tc.mismatch {
				tctest.RequireNoTag(t, entries, "NOT_IN_DOMAIN_ADDR_MISMATCH")
				return
			}
			mismatch := tctest.RequireTag(t, entries, "NOT_IN_DOMAIN_ADDR_MISMATCH")
			zoneServers := tctest.EndpointsAt(mismatch.Args, "zone_servers")
			if !slices.Equal(zoneServers, []string{"ns1.other/192.0.2.1"}) {
				t.Fatalf("expected zone_servers [ns1.other/192.0.2.1], got %v", zoneServers)
			}
		})
	}
}

func TestConsistency05SiblingGlue(t *testing.T) {
	cases := []struct {
		name    string
		zone    string
		parent  string
		known   bool
		glue    map[string][]string
		servers []string
	}{
		{name: "sibling under the root", zone: "example", parent: ".", known: true,
			glue:    map[string][]string{"ns1.other": {"192.0.2.1", "2001:db8::1"}},
			servers: []string{"ns1.other/192.0.2.1", "ns1.other/2001:db8::1"}},
		{name: "unrelated glue left out", zone: "child.parent", parent: "parent", known: true,
			glue:    map[string][]string{"ns1.sibling.parent": {"192.0.2.1"}, "ns1.unrelated": {"192.0.2.2"}},
			servers: []string{"ns1.sibling.parent/192.0.2.1"}},
		{name: "sibling equal to the parent apex", zone: "child.parent", parent: "parent", known: true,
			glue:    map[string][]string{"parent": {"192.0.2.3"}},
			servers: []string{"parent/192.0.2.3"}},
		{name: "unrelated glue only", zone: "child.parent", parent: "parent", known: true,
			glue: map[string][]string{"ns1.unrelated": {"192.0.2.2"}}},
		{name: "parent unknown", zone: "example", parent: ".", known: false,
			glue: map[string][]string{"ns1.other": {"192.0.2.1"}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			stubOutOfDomainDelegation(t, tc.glue,
				func(_ context.Context, _ *zone.Zone, _ string, _ string) (packet.Packet, error) {
					return packet.Packet{}, nil
				})
			tctest.Stub(t, &parentZoneName, func(_ *zone.Zone) (dnsname.Name, bool) {
				return dnsname.New(tc.parent), tc.known
			})

			entries := runConsistency05(t, ctx, tc.zone)
			tctest.RequireTag(t, entries, "ADDRESSES_MATCH")
			if tc.servers == nil {
				tctest.RequireNoTag(t, entries, "SIBLING_GLUE_PRESENT")
				return
			}
			tctest.RequireCount(t, entries, "SIBLING_GLUE_PRESENT", 1)
			got := tctest.EndpointsAt(tctest.First(entries, "SIBLING_GLUE_PRESENT").Args, "servers")
			if !slices.Equal(got, tc.servers) {
				t.Fatalf("expected servers %v, got %v", tc.servers, got)
			}
		})
	}
}

func TestConsistency05SiblingGlueSkipsUndelegatedInput(t *testing.T) {
	ctx := tctest.Context(t)
	glue := map[string][]string{"ns1.other": {"192.0.2.1"}}
	stubOutOfDomainDelegation(t, glue,
		func(_ context.Context, _ *zone.Zone, _ string, _ string) (packet.Packet, error) {
			return packet.Packet{}, nil
		})
	tctest.Stub(t, &parentZoneName, func(_ *zone.Zone) (dnsname.Name, bool) {
		return dnsname.New("."), true
	})

	entries, err := Consistency05(ctx, tctest.ZoneWithAddrs(t, "example", glue))
	if err != nil {
		t.Fatalf("consistency05: %v", err)
	}
	tctest.RequireTag(t, entries, "ADDRESSES_MATCH")
	tctest.RequireNoTag(t, entries, "SIBLING_GLUE_PRESENT")
}

func TestConsistency05SiblingGlueWithLameChild(t *testing.T) {
	ctx := tctest.Context(t)
	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example")}, nil
	})
	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(tctest.Query) packet.Packet {
		return tctest.Response(tctest.NotAuthoritative())
	})
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})
	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, _ string) ([]packet.Packet, error) {
		return []packet.Packet{nsPacketWithGlue(name, map[string][]string{"ns1.other": {"192.0.2.1"}})}, nil
	})
	tctest.Stub(t, &parentZoneName, func(_ *zone.Zone) (dnsname.Name, bool) {
		return dnsname.New("."), true
	})

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireTags(t, entries, "CHILD_ZONE_LAME", "SIBLING_GLUE_PRESENT")
}

func TestDefaultParentZoneName(t *testing.T) {
	ctx := tctest.Context(t)

	unresolved := tctest.Zone(t, "example", tctest.Recursor(t, nil))
	if _, ok := defaultParentZoneName(unresolved); ok {
		t.Fatalf("expected no parent name before the parent lookup")
	}

	root := tctest.Zone(t, ".", tctest.Recursor(t, nil))
	if _, err := root.Parent(ctx); err != nil {
		t.Fatalf("root parent: %v", err)
	}
	name, ok := defaultParentZoneName(root)
	if !ok || name.String() != "." {
		t.Fatalf("expected parent name . after the lookup, got %q, %t", name.String(), ok)
	}
}

// cycleShape returns the recursortest shape called name.
func cycleShape(t *testing.T, name string) recursortest.Shape {
	t.Helper()
	for _, shape := range recursortest.Shapes() {
		if shape.Name == name {
			return shape
		}
	}
	t.Fatalf("no shape %q", name)
	return recursortest.Shape{}
}

func TestConsistency05SiblingGlueCycle(t *testing.T) {
	cases := []struct {
		name        string
		shape       string
		zone        string
		ns          string
		parent      string
		known       bool
		glue        []string
		undelegated bool
		servers     []map[string]any
	}{
		{name: "mutual glueless delegation", shape: "mutual glueless delegation", zone: "mx", ns: "ns.my", parent: ".", known: true,
			servers: []map[string]any{{"ns": "ns.my", "loop_name": "ns.mx"}}},
		{name: "delegation ring", shape: "delegation ring", zone: "ga", ns: "ns.gb", parent: ".", known: true,
			servers: []map[string]any{{"ns": "ns.gb", "loop_name": "ns.ga"}}},
		{name: "glue present", shape: "mutual glueless delegation", zone: "mx", ns: "ns.my", parent: ".", known: true,
			glue: []string{"192.0.2.9"}},
		{name: "outcome not a loop", shape: "nxdomain", zone: "example", ns: "ns.nx", parent: ".", known: true},
		{name: "not a sibling", shape: "mutual glueless delegation", zone: "child.parent", ns: "ns.my", parent: "parent", known: true},
		{name: "undelegated input", shape: "mutual glueless delegation", zone: "mx", ns: "ns.my", parent: ".", known: true,
			undelegated: true},
		{name: "parent unknown", shape: "mutual glueless delegation", zone: "mx", ns: "ns.my", parent: ".", known: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			r, queries := recursortest.Recursor(t, ctx, cycleShape(t, tc.shape).Zones...)
			if _, err := r.GetAddressesFor(ctx, tc.ns); err != nil {
				t.Fatalf("address lookup: %v", err)
			}
			if tc.undelegated {
				if err := r.AddFakeAddresses(tc.zone, map[string][]string{tc.ns: {"192.0.2.9"}}); err != nil {
					t.Fatalf("fake addresses: %v", err)
				}
			}
			stubOutOfDomainDelegation(t, map[string][]string{tc.ns: tc.glue},
				func(_ context.Context, _ *zone.Zone, _ string, _ string) (packet.Packet, error) {
					return packet.Packet{}, nil
				})
			tctest.Stub(t, &parentZoneName, func(_ *zone.Zone) (dnsname.Name, bool) {
				return dnsname.New(tc.parent), tc.known
			})

			before := queries.Load()
			entries, err := Consistency05(ctx, tctest.Zone(t, tc.zone, r))
			if err != nil {
				t.Fatalf("consistency05: %v", err)
			}
			if sent := queries.Load() - before; sent != 0 {
				t.Fatalf("consistency05 sent %d queries, want 0", sent)
			}
			tctest.RequireNoTag(t, entries, "SIBLING_GLUE_DEPENDENCY")
			if tc.servers == nil {
				tctest.RequireNoTag(t, entries, "SIBLING_GLUE_CYCLE")
				return
			}
			tctest.RequireCount(t, entries, "SIBLING_GLUE_CYCLE", 1)
			entry := tctest.First(entries, "SIBLING_GLUE_CYCLE")
			tctest.RequireArgShape(t, entry, tctest.ArgShape{})
			if got := tctest.Servers(t, entry.Args["servers"]); !slices.EqualFunc(got, tc.servers, maps.Equal) {
				t.Fatalf("expected servers %v, got %v", tc.servers, got)
			}
		})
	}
}

// siblingZone delegates name to nsNames with glue; its servers answer the apex NS and SOA and the A records in addrs.
func siblingZone(name string, nsNames []string, glue map[string]string, addrs map[string]string) recursortest.Zone {
	return recursortest.Zone{Name: name, NS: nsNames, Glue: glue, Answer: func(qname string, qtype string) packet.Packet {
		switch {
		case qname == name && qtype == "NS":
			return tctest.Response(tctest.Answers(tctest.NSRRs(name, nsNames...)...))
		case qname == name && qtype == "SOA":
			return tctest.Response(tctest.Answers(tctest.SOARR(name)))
		case qtype == "A" && addrs[qname] != "":
			return tctest.Response(tctest.Answers(tctest.ARR(qname, addrs[qname])))
		}
		return tctest.Response(tctest.Authority(tctest.SOARR(name)))
	}}
}

// runSiblingZones runs Consistency05 for za with servers as the parent nameservers the sibling referral is read from.
func runSiblingZones(t *testing.T, zones []recursortest.Zone, servers func(context.Context, *zone.Zone) []nameserver.Nameserver) ([]*logger.Entry, int64) {
	t.Helper()
	ctx := tctest.Context(t)
	// One query at a time, in server order.
	profile.Effective().Resolver.Defaults.Parallel = 1
	profile.Effective().Resolver.Defaults.Unordered = false
	r, queries := recursortest.Recursor(t, ctx, zones...)
	tctest.Stub(t, &parentServers, func(z *zone.Zone) []nameserver.Nameserver {
		return servers(ctx, z)
	})

	entries, err := Consistency05(ctx, tctest.Zone(t, "za", r))
	if err != nil {
		t.Fatalf("consistency05: %v", err)
	}
	return entries, queries.Load()
}

// The sibling referral is read from the cache of the parent queries the run already sent.
func TestConsistency05SiblingGlueDependency(t *testing.T) {
	mutualZA := siblingZone("za", []string{"ns.zb"}, map[string]string{"ns.zb": "192.0.2.101"}, map[string]string{"ns.za": "192.0.2.102"})
	mutualZB := siblingZone("zb", []string{"ns.za"}, map[string]string{"ns.za": "192.0.2.102"}, map[string]string{"ns.zb": "192.0.2.101"})
	cases := []struct {
		name      string
		zones     []recursortest.Zone
		elsewhere bool
		cycle     []map[string]any
		servers   []string
	}{
		{name: "mutual sibling glue", zones: []recursortest.Zone{mutualZA, mutualZB},
			servers: []string{"ns.za/192.0.2.102", "ns.zb/192.0.2.101"}},
		{name: "glue only in the zone referral", zones: []recursortest.Zone{mutualZA, {Name: "zb", NS: []string{"ns.za"}}},
			servers: []string{"ns.zb/192.0.2.101"}},
		{name: "glue only in the sibling referral", zones: []recursortest.Zone{{Name: "za", NS: []string{"ns.zb"}}, mutualZB},
			servers: []string{"ns.za/192.0.2.102"}},
		{name: "no sibling glue", zones: []recursortest.Zone{{Name: "za", NS: []string{"ns.zb"}}, {Name: "zb", NS: []string{"ns.za"}}},
			cycle: []map[string]any{{"ns": "ns.zb", "loop_name": "ns.za"}}},
		{name: "one-directional dependency", zones: []recursortest.Zone{
			mutualZA,
			siblingZone("zb", []string{"ns1.zb"}, map[string]string{"ns1.zb": "192.0.2.103"}, map[string]string{"ns.zb": "192.0.2.101", "ns1.zb": "192.0.2.103"}),
		}},
		{name: "sibling zone name server outside both zones", zones: []recursortest.Zone{
			mutualZA,
			siblingZone("zb", []string{"ns.za", "ns.zc"}, map[string]string{"ns.za": "192.0.2.102"}, map[string]string{"ns.zb": "192.0.2.101"}),
			siblingZone("zc", []string{"ns.zc"}, map[string]string{"ns.zc": "192.0.2.104"}, map[string]string{"ns.zc": "192.0.2.104"}),
		}},
		{name: "zone name server outside both zones", zones: []recursortest.Zone{
			siblingZone("za", []string{"ns.zb", "ns.zc"}, map[string]string{"ns.zb": "192.0.2.101"}, map[string]string{"ns.za": "192.0.2.102"}),
			mutualZB,
			siblingZone("zc", []string{"ns.zc"}, map[string]string{"ns.zc": "192.0.2.104"}, map[string]string{"ns.zc": "192.0.2.104"}),
		}},
		{name: "sibling zone with in-domain glue", zones: []recursortest.Zone{
			mutualZA,
			siblingZone("zb", []string{"ns.za", "ns1.zb"}, map[string]string{"ns.za": "192.0.2.102", "ns1.zb": "192.0.2.103"},
				map[string]string{"ns.zb": "192.0.2.101", "ns1.zb": "192.0.2.103"}),
		}},
		{name: "zone with in-domain glue", zones: []recursortest.Zone{
			siblingZone("za", []string{"ns.zb", "ns1.za"}, map[string]string{"ns.zb": "192.0.2.101", "ns1.za": "192.0.2.103"},
				map[string]string{"ns.za": "192.0.2.102", "ns1.za": "192.0.2.103"}),
			mutualZB,
		}},
		{name: "sibling referral not in the cache", zones: []recursortest.Zone{mutualZA, mutualZB}, elsewhere: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int64
			read := func(_ context.Context, z *zone.Zone) []nameserver.Nameserver { return defaultParentServers(z) }
			if tc.elsewhere {
				read = func(ctx context.Context, z *zone.Zone) []nameserver.Nameserver {
					return []nameserver.Nameserver{tctest.NSOn(t, ctx, z.Recursor(), "a.elsewhere", "192.0.2.9", func(tctest.Query) packet.Packet {
						asked.Add(1)
						return packet.Packet{}
					})}
				}
			}
			var without, with []*logger.Entry
			var sentWithout, sentWith int64
			t.Run("without read", func(t *testing.T) {
				without, sentWithout = runSiblingZones(t, tc.zones, func(context.Context, *zone.Zone) []nameserver.Nameserver { return nil })
			})
			t.Run("with read", func(t *testing.T) {
				with, sentWith = runSiblingZones(t, tc.zones, read)
			})
			if sentWith != sentWithout || asked.Load() != 0 {
				t.Fatalf("the sibling referral read sent %d queries and %d elsewhere, want 0", sentWith-sentWithout, asked.Load())
			}
			tctest.RequireNoTag(t, without, "SIBLING_GLUE_DEPENDENCY")
			if tc.cycle == nil {
				tctest.RequireNoTag(t, with, "SIBLING_GLUE_CYCLE")
			} else if got := tctest.Servers(t, tctest.RequireTag(t, with, "SIBLING_GLUE_CYCLE").Args["servers"]); !slices.EqualFunc(got, tc.cycle, maps.Equal) {
				t.Fatalf("expected cycle servers %v, got %v", tc.cycle, got)
			}
			if tc.servers == nil {
				tctest.RequireNoTag(t, with, "SIBLING_GLUE_DEPENDENCY")
				return
			}
			tctest.RequireCount(t, with, "SIBLING_GLUE_DEPENDENCY", 1)
			entry := tctest.First(with, "SIBLING_GLUE_DEPENDENCY")
			tctest.RequireArg(t, entry, "domain", "za")
			tctest.RequireArg(t, entry, "zone", "zb")
			if got := tctest.EndpointsAt(entry.Args, "servers"); !slices.Equal(got, tc.servers) {
				t.Fatalf("expected servers %v, got %v", tc.servers, got)
			}
		})
	}
}

// A cache miss sends no query; after the recursor walk the read is a cache hit.
func TestCachedSiblingReferral(t *testing.T) {
	ctx := tctest.Context(t)
	r, queries := recursortest.Recursor(t, ctx,
		siblingZone("za", []string{"ns.zb"}, map[string]string{"ns.zb": "192.0.2.101"}, map[string]string{"ns.za": "192.0.2.102"}),
		siblingZone("zb", []string{"ns.za"}, map[string]string{"ns.za": "192.0.2.102"}, map[string]string{"ns.zb": "192.0.2.101"}))
	roots, err := r.RootServers(ctx)
	if err != nil {
		t.Fatalf("root servers: %v", err)
	}
	tctest.Stub(t, &parentServers, func(*zone.Zone) []nameserver.Nameserver { return roots })
	z := tctest.Zone(t, "za", r)
	siblings := []dnsname.Name{dnsname.New("ns.zb")}

	if _, ok := cachedSiblingReferral(ctx, z, dnsname.New("."), siblings); ok {
		t.Fatalf("expected no referral before the walk")
	}
	if sent := queries.Load(); sent != 0 {
		t.Fatalf("the read of an empty cache sent %d queries, want 0", sent)
	}

	if _, err := r.GetAddressesFor(ctx, "ns.zb"); err != nil {
		t.Fatalf("address lookup: %v", err)
	}
	before := queries.Load()
	ref, ok := cachedSiblingReferral(ctx, z, dnsname.New("."), siblings)
	if !ok {
		t.Fatalf("expected the cached referral for zb")
	}
	if sent := queries.Load() - before; sent != 0 {
		t.Fatalf("the cached read sent %d queries, want 0", sent)
	}
	if ref.zone.String() != "zb" || !slices.Equal(slices.Sorted(maps.Keys(ref.names)), []string{"ns.za"}) ||
		!slices.Equal(slices.Sorted(maps.Keys(ref.glue)), []string{"ns.za./192.0.2.102"}) {
		t.Fatalf("expected zb with ns.za and its glue, got %s %v %v", ref.zone.String(), ref.names, ref.glue)
	}
}

// glueReferral is one parent response for child.parent.
type glueReferral struct {
	from   string
	glue   map[string][]string
	tc     bool
	answer bool
}

// omission is one expected glue omission entry.
type omission struct {
	address string
	servers []string
}

// glueQueries counts the queries of one Consistency05 run.
type glueQueries struct {
	parent  int
	recurse int
	child   int
}

// stubGlueOmission installs parent responses and a child.parent child that serves every in-domain glue address.
func stubGlueOmission(t *testing.T, ctx context.Context, refs []glueReferral, parentKnown bool) *glueQueries {
	t.Helper()
	queries := &glueQueries{}
	childAddrs := map[string]map[string]string{
		"ns1.child.parent": {"A": "192.0.2.1", "AAAA": "2001:db8::1"},
		"ns2.child.parent": {"A": "192.0.2.2", "AAAA": "2001:db8::2"},
	}
	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.child.parent"), dnsname.New("ns2.child.parent")}, nil
	})
	authNS := tctest.NS(t, ctx, "auth.child.parent", "192.0.2.53", func(q tctest.Query) packet.Packet {
		queries.child++
		return addrPacket(q.Name, q.Type, childAddrs[strings.ToLower(q.Name)][strings.ToUpper(q.Type)])
	})
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})
	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, _ string) ([]packet.Packet, error) {
		queries.parent++
		out := make([]packet.Packet, 0, len(refs))
		for _, ref := range refs {
			p := glueParentPacket(name, ref.glue, ref.from)
			p.Msg.Truncated = ref.tc
			if ref.answer {
				p.Msg.Answer, p.Msg.Ns = p.Msg.Ns, nil
				p.Msg.Authoritative = true
			}
			out = append(out, p)
		}
		return out, nil
	})
	tctest.Stub(t, &recurse, func(_ context.Context, _ *zone.Zone, _ string, _ string) (packet.Packet, error) {
		queries.recurse++
		return packet.Packet{}, nil
	})
	tctest.Stub(t, &parentZoneName, func(_ *zone.Zone) (dnsname.Name, bool) {
		return dnsname.New("parent"), parentKnown
	})
	return queries
}

// requireOmissions asserts the entries of tag in emission order.
func requireOmissions(t *testing.T, entries []*logger.Entry, tag string, want []omission) {
	t.Helper()
	got := tctest.All(entries, tag)
	if len(got) != len(want) {
		t.Fatalf("expected %d %s entries, got %d (%v)", len(want), tag, len(got), tctest.Tags(entries))
	}
	for i, entry := range got {
		tctest.RequireArgShape(t, entry, tctest.ArgShape{Address: want[i].address})
		if _, ok := entry.Args["ns"]; ok {
			t.Fatalf("expected no ns arg on %s, got %#v", tag, entry.Args["ns"])
		}
		if servers := tctest.EndpointsAt(entry.Args, "servers"); !slices.Equal(servers, want[i].servers) {
			t.Fatalf("%s %s: expected servers %v, got %v", tag, want[i].address, want[i].servers, servers)
		}
	}
}

func TestConsistency05GlueOmitted(t *testing.T) {
	full := map[string][]string{
		"ns1.child.parent": {"192.0.2.1", "2001:db8::1"},
		"ns2.child.parent": {"192.0.2.2", "2001:db8::2"},
	}
	ns2NoIPv6 := map[string][]string{
		"ns1.child.parent": {"192.0.2.1", "2001:db8::1"},
		"ns2.child.parent": {"192.0.2.2"},
	}
	withSibling := map[string][]string{
		"ns1.child.parent":   {"192.0.2.1", "2001:db8::1"},
		"ns2.child.parent":   {"192.0.2.2", "2001:db8::2"},
		"ns1.sibling.parent": {"192.0.2.3"},
	}
	noGlue := map[string][]string{
		"ns1.child.parent":   nil,
		"ns2.child.parent":   nil,
		"ns1.sibling.parent": nil,
	}
	allInDomain := []string{
		"ns1.child.parent/192.0.2.1", "ns1.child.parent/2001:db8::1",
		"ns2.child.parent/192.0.2.2", "ns2.child.parent/2001:db8::2",
	}

	cases := []struct {
		name          string
		referrals     []glueReferral
		parentUnknown bool
		undelegated   bool
		inDomain      []omission
		sibling       []omission
	}{
		{name: "in-domain address omitted",
			referrals: []glueReferral{{from: "192.0.2.101", glue: full}, {from: "192.0.2.102", glue: ns2NoIPv6}},
			inDomain:  []omission{{"192.0.2.102", []string{"ns2.child.parent/2001:db8::2"}}}},
		{name: "sibling glue omitted",
			referrals: []glueReferral{
				{from: "192.0.2.101", glue: map[string][]string{"ns1.child.parent": {"192.0.2.1"}, "ns1.sibling.parent": {"192.0.2.3"}}},
				{from: "192.0.2.102", glue: map[string][]string{"ns1.child.parent": {"192.0.2.1"}, "ns1.sibling.parent": nil}},
			},
			sibling: []omission{{"192.0.2.102", []string{"ns1.sibling.parent/192.0.2.3"}}}},
		{name: "unrelated glue omitted",
			referrals: []glueReferral{
				{from: "192.0.2.101", glue: map[string][]string{"ns1.child.parent": {"192.0.2.1"}, "ns1.unrelated": {"192.0.2.4"}}},
				{from: "192.0.2.102", glue: map[string][]string{"ns1.child.parent": {"192.0.2.1"}, "ns1.unrelated": nil}},
			}},
		{name: "name outside the response NS set",
			referrals: []glueReferral{
				{from: "192.0.2.101", glue: full},
				{from: "192.0.2.102", glue: map[string][]string{"ns1.child.parent": {"192.0.2.1", "2001:db8::1"}}},
			}},
		{name: "all glue omitted",
			referrals: []glueReferral{{from: "192.0.2.101", glue: withSibling}, {from: "192.0.2.102", glue: noGlue}},
			inDomain:  []omission{{"192.0.2.102", allInDomain}},
			sibling:   []omission{{"192.0.2.102", []string{"ns1.sibling.parent/192.0.2.3"}}}},
		{name: "different addresses for one name",
			referrals: []glueReferral{
				{from: "192.0.2.101", glue: full},
				{from: "192.0.2.102", glue: map[string][]string{
					"ns1.child.parent": {"192.0.2.9", "2001:db8::1"},
					"ns2.child.parent": {"192.0.2.2", "2001:db8::2"},
				}},
			},
			inDomain: []omission{
				{"192.0.2.101", []string{"ns1.child.parent/192.0.2.9"}},
				{"192.0.2.102", []string{"ns1.child.parent/192.0.2.1"}},
			}},
		{name: "one address reported once",
			referrals: []glueReferral{
				{from: "192.0.2.101", glue: full},
				{from: "192.0.2.102", glue: ns2NoIPv6},
				{from: "192.0.2.102", glue: ns2NoIPv6},
			},
			inDomain: []omission{{"192.0.2.102", []string{"ns2.child.parent/2001:db8::2"}}}},
		{name: "single referral",
			referrals: []glueReferral{{from: "192.0.2.102", glue: ns2NoIPv6}}},
		{name: "truncated referral",
			referrals: []glueReferral{{from: "192.0.2.101", glue: full}, {from: "192.0.2.102", glue: ns2NoIPv6, tc: true}}},
		{name: "authoritative answer",
			referrals: []glueReferral{{from: "192.0.2.101", glue: full}, {from: "192.0.2.102", glue: ns2NoIPv6, answer: true}}},
		{name: "parent zone unknown",
			referrals:     []glueReferral{{from: "192.0.2.101", glue: withSibling}, {from: "192.0.2.102", glue: noGlue}},
			parentUnknown: true,
			inDomain:      []omission{{"192.0.2.102", allInDomain}}},
		{name: "undelegated input",
			referrals:   []glueReferral{{from: "192.0.2.101", glue: withSibling}, {from: "192.0.2.102", glue: noGlue}},
			undelegated: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			stubGlueOmission(t, ctx, tc.referrals, !tc.parentUnknown)
			z := &zone.Zone{Name: dnsname.New("child.parent")}
			if tc.undelegated {
				z = tctest.ZoneWithAddrs(t, "child.parent", map[string][]string{"ns1.child.parent": {"192.0.2.1"}})
			}

			entries, err := Consistency05(ctx, z)
			if err != nil {
				t.Fatalf("consistency05: %v", err)
			}
			requireOmissions(t, entries, "IN_DOMAIN_GLUE_OMITTED", tc.inDomain)
			requireOmissions(t, entries, "SIBLING_GLUE_OMITTED", tc.sibling)
		})
	}
}

// size is the wire length of the referral; an unpacked fixture has none and gives the uncompressed length.
func TestConsistency05GlueOmittedReadsWireReferral(t *testing.T) {
	full := glueParentPacket("child.parent", map[string][]string{"ns1.child.parent": {"192.0.2.1", "2001:db8::1"}}, "192.0.2.101")
	trimmed := glueParentPacket("child.parent", map[string][]string{"ns1.child.parent": {"192.0.2.1"}}, "192.0.2.102")
	cases := []struct {
		name    string
		trimmed packet.Packet
		size    int
	}{
		{name: "unpacked fixture", trimmed: trimmed, size: 86},
		{name: "wire referral", trimmed: tctest.Wire(t, trimmed), size: 58},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			stubGlueOmission(t, ctx, nil, true)
			tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, _ string, _ string) ([]packet.Packet, error) {
				return []packet.Packet{full, tc.trimmed}, nil
			})

			entries := runConsistency05(t, ctx, "child.parent")
			requireOmissions(t, entries, "IN_DOMAIN_GLUE_OMITTED", []omission{{"192.0.2.102", []string{"ns1.child.parent/2001:db8::1"}}})
			size := tctest.First(entries, "IN_DOMAIN_GLUE_OMITTED").Args["size"]
			if size != tc.size {
				t.Fatalf("expected size %d, got %#v", tc.size, size)
			}
		})
	}
}

// Omitted glue is read from the parent referrals Consistency05 already queries.
func TestConsistency05GlueOmittedAddsNoQuery(t *testing.T) {
	withSibling := map[string][]string{
		"ns1.child.parent":   {"192.0.2.1", "2001:db8::1"},
		"ns2.child.parent":   {"192.0.2.2", "2001:db8::2"},
		"ns1.sibling.parent": {"192.0.2.3"},
	}
	cases := []struct {
		name    string
		second  map[string][]string
		entries int
	}{
		{name: "nothing omitted", second: withSibling, entries: 0},
		{name: "all glue omitted", second: map[string][]string{
			"ns1.child.parent":   nil,
			"ns2.child.parent":   nil,
			"ns1.sibling.parent": nil,
		}, entries: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			queries := stubGlueOmission(t, ctx, []glueReferral{
				{from: "192.0.2.101", glue: withSibling},
				{from: "192.0.2.102", glue: tc.second},
			}, true)

			entries := runConsistency05(t, ctx, "child.parent")
			if got := tctest.Count(entries, "IN_DOMAIN_GLUE_OMITTED") + tctest.Count(entries, "SIBLING_GLUE_OMITTED"); got != tc.entries {
				t.Fatalf("expected %d omission entries, got %d (%v)", tc.entries, got, tctest.Tags(entries))
			}
			if *queries != (glueQueries{parent: 1, recurse: 2, child: 4}) {
				t.Fatalf("expected 1 parent, 2 recursive and 4 child queries, got %+v", *queries)
			}
		})
	}
}

// A glueless out-of-bailiwick delegation yields ADDRESSES_MATCH; an empty parent side adds no glue.
func TestConsistency05GluelessOOBAddressesMatch(t *testing.T) {
	addrHandler := func(name, v4, v6 string) tctest.Handler {
		return func(q tctest.Query) packet.Packet {
			if !strings.EqualFold(q.Name, name) {
				return packet.Packet{}
			}
			switch strings.ToUpper(q.Type) {
			case "A":
				return addrPacket(q.Name, "A", v4)
			case "AAAA":
				return addrPacket(q.Name, "AAAA", v6)
			}
			return packet.Packet{}
		}
	}

	scenarios := []struct {
		name string
		zone string
		ns41 string
		ns42 string
	}{
		{"ADDRESSES-MATCH-8", "child.a.b.addresses-match-8.consistency05.xa", "ns41.child.a.b.addresses-match-8.consistency05.xb", "ns42.child.a.b.addresses-match-8.consistency05.xb"},
		{"ADDRESSES-MATCH-9", "child.addresses-match-9.consistency05.xa", "ns41.child.addresses-match-9.consistency05.xb", "ns42.child.addresses-match-9.consistency05.xb"},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			ctx := tctest.Context(t)

			// Child NS names are out-of-bailiwick under the xb tree.
			tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
				return []dnsname.Name{dnsname.New(sc.ns41), dnsname.New(sc.ns42)}, nil
			})

			ns41 := tctest.NS(t, ctx, sc.ns41, "127.14.5.41", addrHandler(sc.ns41, "127.14.5.41", "fda1:b2:c3:0:127:14:5:41"))
			ns42 := tctest.NS(t, ctx, sc.ns42, "127.14.5.42", addrHandler(sc.ns42, "127.14.5.42", "fda1:b2:c3:0:127:14:5:42"))
			tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns41, ns42}, nil
			})

			// Glueless delegation: the parent refers but carries no glue.
			tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
				if strings.EqualFold(qtype, "NS") {
					return []packet.Packet{referralPacket(name, []string{sc.ns41, sc.ns42})}, nil
				}
				return []packet.Packet{}, nil
			})

			tctest.Stub(t, &recurse, func(_ context.Context, _ *zone.Zone, _ string, _ string) (packet.Packet, error) {
				return packet.Packet{}, nil
			})

			entries := runConsistency05(t, ctx, sc.zone)
			tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
			tctest.RequireNoTag(t, entries, "NOT_IN_DOMAIN_ADDR_MISMATCH")
		})
	}
}

// A parent answering out-of-domain address queries with loopback does not poison the glue set.
func TestConsistency05OutOfDomainParentLoopbackNoMismatch(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{}, nil
	})
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{}, nil
	})

	// Glueless referral, but the parent answers direct out-of-domain address
	// queries with loopback. The referral additional section carries no glue.
	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		switch strings.ToUpper(qtype) {
		case "NS":
			return []packet.Packet{referralPacket(name, []string{"ns1.other"})}, nil
		case "A":
			if strings.EqualFold(name, "ns1.other") {
				return []packet.Packet{addrPacket(name, "A", "127.0.0.1")}, nil
			}
		case "AAAA":
			if strings.EqualFold(name, "ns1.other") {
				return []packet.Packet{addrPacket(name, "AAAA", "::1")}, nil
			}
		}
		return []packet.Packet{}, nil
	})

	// Public resolution returns the real addresses, not loopback.
	tctest.Stub(t, &recurse, func(_ context.Context, _ *zone.Zone, _ string, qtype string) (packet.Packet, error) {
		switch strings.ToUpper(qtype) {
		case "A":
			return addrPacket("ns1.other", "A", "192.0.2.9"), nil
		case "AAAA":
			return addrPacket("ns1.other", "AAAA", "2001:db8::9"), nil
		}
		return packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "NOT_IN_DOMAIN_ADDR_MISMATCH")
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

// stubConsistency05Child installs the child-side stubs shared by the
// delegation NS-set tests: the child zone knows ns1.example and ns2.example,
// and one authoritative child server answers their A/AAAA lookups with the
// standard test addresses. queryParentAll is restored on cleanup as well;
// each test installs its own parent responses.
func stubConsistency05Child(t *testing.T, ctx context.Context) {
	t.Helper()

	tctest.Stub(t, &queryParentAll, queryParentAll)
	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example"), dnsname.New("ns2.example")}, nil
	})

	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		switch strings.ToUpper(q.Type) {
		case "A":
			switch strings.ToLower(q.Name) {
			case "ns1.example":
				return addrPacket(q.Name, "A", "192.0.2.1")
			case "ns2.example":
				return addrPacket(q.Name, "A", "192.0.2.2")
			}
		case "AAAA":
			switch strings.ToLower(q.Name) {
			case "ns1.example":
				return addrPacket(q.Name, "AAAA", "2001:db8::1")
			case "ns2.example":
				return addrPacket(q.Name, "AAAA", "2001:db8::2")
			}
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})
}

// fullTestGlue is the glue set matching what stubConsistency05Child's
// authoritative child server answers.
func fullTestGlue() map[string][]string {
	return map[string][]string{
		"ns1.example": {"192.0.2.1", "2001:db8::1"},
		"ns2.example": {"192.0.2.2", "2001:db8::2"},
	}
}

// glueParentPacket builds one parent referral response with glue and a
// parent server identity.
func glueParentPacket(owner string, glue map[string][]string, answerFrom string) packet.Packet {
	p := nsPacketWithGlue(owner, glue)
	p.AnswerFrom = answerFrom
	return p
}

func TestConsistency05DelegationNSSetConsistentParents(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
				glueParentPacket(name, fullTestGlue(), "192.0.2.102"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	// Two parents serving the identical delegation must stay silent.
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET", "DELEGATION_NS_SET")
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

func TestConsistency05DelegationNSSetInconsistentParents(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	// Parent one serves the full delegation plus a glueless out-of-domain
	// name; parent two only knows ns1. Both respond, so both are part of
	// the comparison and two distinct sets must be reported.
	glueOne := fullTestGlue()
	glueOne["ns3.other.test"] = nil
	glueTwo := map[string][]string{
		"ns1.example": {"192.0.2.1", "2001:db8::1"},
	}
	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, glueOne, "192.0.2.101"),
				glueParentPacket(name, glueTwo, "192.0.2.102"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")

	multiple := tctest.RequireTag(t, entries, "MULTIPLE_DELEGATION_NS_SET")
	if count, ok := multiple.Args["count"].(int); !ok || count != 2 {
		t.Fatalf("expected count=2, got %#v", multiple.Args["count"])
	}
	// ns1 is served by both parents, so only the two names parent two
	// omits are named as the disagreement.
	names, ok := multiple.Args["ns_names"].([]string)
	if !ok {
		t.Fatalf("expected ns_names, got %#v", multiple.Args["ns_names"])
	}
	if len(names) != 2 || names[0] != "ns2.example" || names[1] != "ns3.other.test" {
		t.Fatalf("unexpected ns_names: %#v", names)
	}

	var sets []*logger.Entry
	for _, entry := range entries {
		if entry != nil && entry.Tag == "DELEGATION_NS_SET" {
			sets = append(sets, entry)
		}
	}
	if len(sets) != 2 {
		t.Fatalf("expected 2 DELEGATION_NS_SET entries, got %d", len(sets))
	}

	// First set (first-seen order): the three delegated names, served by
	// parent one. Elements are names only, so the glue-backed and the
	// glueless name are rendered alike.
	first, ok := sets[0].Args["ns_set_servers"].([]map[string]any)
	if !ok || len(first) != 3 {
		t.Fatalf("expected 3 typed ns_set_servers elements, got %#v", sets[0].Args["ns_set_servers"])
	}
	if first[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected first element: %#v", first[0])
	}
	if first[2]["ns"] != "ns3.other.test" {
		t.Fatalf("expected ns3.other.test last, got %#v", first[2])
	}
	for _, element := range first {
		if addr, ok := element["address"].(string); ok && addr != "" {
			t.Fatalf("delegation set element must carry no address, got %#v", element)
		}
	}
	servers := tctest.Servers(t, sets[0].Args["servers"])
	if len(servers) != 1 || servers[0]["address"] != "192.0.2.101" {
		t.Fatalf("expected first set served by 192.0.2.101, got %#v", sets[0].Args["servers"])
	}

	// Second set: only ns1, served by parent two.
	second, ok := sets[1].Args["ns_set_servers"].([]map[string]any)
	if !ok || len(second) != 1 {
		t.Fatalf("expected 1 typed ns_set_servers element, got %#v", sets[1].Args["ns_set_servers"])
	}
	servers = tctest.Servers(t, sets[1].Args["servers"])
	if len(servers) != 1 || servers[0]["address"] != "192.0.2.102" {
		t.Fatalf("expected second set served by 192.0.2.102, got %#v", sets[1].Args["servers"])
	}
}

func TestConsistency05DelegationNSSetGlueDifference(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	// Same NS names on both parents, one glue address differs. The
	// delegation is the NS name set, so this is one set and no warning.
	// Differing addresses for the same name are an address fault, reported
	// by the glue comparison, not a delegation disagreement.
	glueTwo := map[string][]string{
		"ns1.example": {"192.0.2.1", "2001:db8::1"},
		"ns2.example": {"192.0.2.99", "2001:db8::2"},
	}
	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
				glueParentPacket(name, glueTwo, "192.0.2.102"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET", "DELEGATION_NS_SET")
}

// The reported false positive: every root serves the same ten NS names for
// se, but each trims the additional section its own way at 512 bytes, so the
// four observed glue shapes used to read as four delegations. Group sizes are
// taken from the recorded run: 20, 16, 13 and 15 address records.
func TestConsistency05DelegationNSSetTrimmedGlueIsOneDelegation(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	full := fullTestGlue()
	ipv4Only := map[string][]string{
		"ns1.example": {"192.0.2.1"},
		"ns2.example": {"192.0.2.2"},
	}
	ipv6Only := map[string][]string{
		"ns1.example": {"2001:db8::1"},
		"ns2.example": {"2001:db8::2"},
	}
	// The harshest trim: one name loses every address, as seven root
	// addresses do for four of the thirteen gtld-servers.net names.
	partial := map[string][]string{
		"ns1.example": {"192.0.2.1", "2001:db8::1"},
		"ns2.example": nil,
	}

	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, full, "192.0.2.101"),
				glueParentPacket(name, ipv4Only, "192.0.2.102"),
				glueParentPacket(name, ipv6Only, "192.0.2.103"),
				glueParentPacket(name, partial, "192.0.2.104"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET")
	// Every parent carries both names, so the union of glue still matches
	// the child and the address comparison stays clean.
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

func TestConsistency05DelegationNSSetIgnoresNonRespondingParent(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	// The middle parent never responds (zero packet). A server that does
	// not respond is not part of any set, so the two agreeing parents make
	// the delegation consistent and nothing may be emitted.
	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
				{},
				glueParentPacket(name, fullTestGlue(), "192.0.2.103"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET", "DELEGATION_NS_SET")
}

func TestConsistency05DelegationNSSetIgnoresParentWithoutNSRecords(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	// One parent responds but without NS records for the child zone. Such
	// a response contributes no set either, so the comparison sees one
	// distinct set and stays silent.
	emptyResponse := func() packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		return packet.Packet{Msg: msg, AnswerFrom: "192.0.2.102"}
	}
	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
				emptyResponse(),
				glueParentPacket(name, fullTestGlue(), "192.0.2.103"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET", "DELEGATION_NS_SET")
}

// Without an advertised EDNS payload size the parent caps the referral at 512
// bytes and trims glue, which leaves the glue union dependent on each parent
// implementation trimming differently. RFC 9471 section 3.1 requires a
// compliant parent to either fit all in-domain glue or set TC, and at 1232
// the referral fits.
func TestParentReferralQueryAdvertisesFullPayload(t *testing.T) {
	opts := parentReferralQueryOptions()
	if opts == nil || opts.EDNSSize == nil {
		t.Fatalf("expected an advertised EDNS payload size, got %#v", opts)
	}
	if *opts.EDNSSize != constants.EDNSUDPPayloadDNSSECDefault {
		t.Fatalf("EDNSSize = %d, want %d", *opts.EDNSSize, constants.EDNSUDPPayloadDNSSECDefault)
	}
	if *opts.EDNSSize <= constants.EDNSUDPPayloadDefault {
		t.Fatalf("advertised size %d does not exceed the 512-byte default", *opts.EDNSSize)
	}
}

// Wrong glue is reported per name, so a zone with several faulty names gets
// one entry each, naming only that name's unconfirmed addresses. This is the
// change from a single aggregate entry that dumped every address at once.
func TestConsistency05InBailiwickMismatchIsPerName(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example"), dnsname.New("ns2.example")}, nil
	})

	// The child serves .11 and .12; the parent glues .1 and .2 instead, so
	// both names carry glue the child does not confirm.
	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		if !strings.EqualFold(q.Type, "A") {
			return packet.Packet{}
		}
		switch strings.ToLower(q.Name) {
		case "ns1.example":
			return addrPacket(q.Name, "A", "192.0.2.11")
		case "ns2.example":
			return addrPacket(q.Name, "A", "192.0.2.12")
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})

	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{glueParentPacket(name, map[string][]string{
				"ns1.example": {"192.0.2.1"},
				"ns2.example": {"192.0.2.2"},
			}, "192.0.2.101")}, nil
		}
		return []packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")

	var mismatches []*logger.Entry
	for _, entry := range entries {
		if entry != nil && entry.Tag == "IN_DOMAIN_ADDR_MISMATCH" {
			mismatches = append(mismatches, entry)
		}
	}
	if len(mismatches) != 2 {
		t.Fatalf("expected one entry per affected name, got %d", len(mismatches))
	}

	want := map[string]string{"ns1.example": "ns1.example/192.0.2.1", "ns2.example": "ns2.example/192.0.2.2"}
	for _, entry := range mismatches {
		nsName, _ := entry.Args["ns"].(string)
		wantEndpoint, ok := want[nsName]
		if !ok {
			t.Fatalf("unexpected ns %#v", entry.Args["ns"])
		}
		delete(want, nsName)
		parent := tctest.EndpointsAt(entry.Args, "parent_servers")
		if len(parent) != 1 || parent[0] != wantEndpoint {
			t.Fatalf("expected parent_servers [%s], got %v", wantEndpoint, parent)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing entries for %v", want)
	}
}

// A name whose glue every parent trimmed cannot be told from one that never
// had glue, so it stays out of the address comparison. Reporting it would
// turn lawful trimming into a finding, and Delegation01 already reports glue
// missing from the delegation.
func TestConsistency05NameWithoutGlueIsNotCompared(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &allNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example"), dnsname.New("ns2.example")}, nil
	})

	authNS := tctest.NS(t, ctx, "auth.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		if !strings.EqualFold(q.Type, "A") {
			return packet.Packet{}
		}
		switch strings.ToLower(q.Name) {
		case "ns1.example":
			return addrPacket(q.Name, "A", "192.0.2.1")
		case "ns2.example":
			return addrPacket(q.Name, "A", "192.0.2.2")
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{authNS}, nil
	})

	// The referral delegates both names but glues only ns1. The child
	// serves an address for ns2 that no glue mentions.
	tctest.Stub(t, &queryParentAll, func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{glueParentPacket(name, map[string][]string{
				"ns1.example": {"192.0.2.1"},
				"ns2.example": nil,
			}, "192.0.2.101")}, nil
		}
		return []packet.Packet{}, nil
	})

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "EXTRA_ADDRESS_CHILD", "IN_DOMAIN_ADDR_MISMATCH", "MISSING_ADDRESS_CHILD")
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

// Trimming removes records from the union but never adds any, so a glue
// subset spread across parents still reconstructs the full set and must not
// produce an address finding.
func TestConsistency05TrimmedGlueUnionMatchesChild(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	// No parent carries the whole delegation glue; together they do.
	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, map[string][]string{
					"ns1.example": {"192.0.2.1", "2001:db8::1"},
					"ns2.example": nil,
				}, "192.0.2.101"),
				glueParentPacket(name, map[string][]string{
					"ns1.example": nil,
					"ns2.example": {"192.0.2.2", "2001:db8::2"},
				}, "192.0.2.102"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	for _, tag := range []string{"IN_DOMAIN_ADDR_MISMATCH", "MISSING_ADDRESS_CHILD", "EXTRA_ADDRESS_CHILD", "MULTIPLE_DELEGATION_NS_SET"} {
		tctest.RequireNoTag(t, entries, tag)
	}
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

// ns_names names the disputed names only: the union of the observed sets
// minus their intersection. Names every parent serves are not the problem and
// would only pad the message.
func TestDisagreeingNSNames(t *testing.T) {
	cases := []struct {
		name    string
		setKeys []string
		want    []string
	}{
		{
			name:    "one parent omits a name",
			setKeys: []string{"ns1.example;ns2.example", "ns1.example"},
			want:    []string{"ns2.example"},
		},
		{
			name:    "disjoint sets put every name in dispute",
			setKeys: []string{"ns1.example", "ns2.example"},
			want:    []string{"ns1.example", "ns2.example"},
		},
		{
			name:    "shared names are excluded, result is sorted",
			setKeys: []string{"a.example;shared.example", "shared.example;b.example"},
			want:    []string{"a.example", "b.example"},
		},
		{
			name:    "three sets, a name missing from just one is in dispute",
			setKeys: []string{"ns1.example;ns2.example", "ns1.example;ns2.example;ns3.example", "ns1.example;ns2.example"},
			want:    []string{"ns3.example"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := disagreeingNSNames(tc.setKeys)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %#v, want %#v", got, tc.want)
			}
		})
	}
}

// The warning is emitted if and only if ns_names is non-empty: distinct sets
// must differ by at least one name, and identical sets collapse to one key.
func TestConsistency05MultipleDelegationNSSetImpliesNSNames(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	cases := []struct {
		name        string
		second      map[string][]string
		wantWarning bool
	}{
		{
			name:        "same names, trimmed glue",
			second:      map[string][]string{"ns1.example": {"192.0.2.1"}, "ns2.example": nil},
			wantWarning: false,
		},
		{
			name:        "a name is missing",
			second:      map[string][]string{"ns1.example": {"192.0.2.1", "2001:db8::1"}},
			wantWarning: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
				if strings.EqualFold(qtype, "NS") {
					return []packet.Packet{
						glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
						glueParentPacket(name, tc.second, "192.0.2.102"),
					}, nil
				}
				return []packet.Packet{}, nil
			}

			entries := runConsistency05(t, ctx, "example")

			multiple := tctest.First(entries, "MULTIPLE_DELEGATION_NS_SET")
			if got := multiple != nil; got != tc.wantWarning {
				t.Fatalf("warning emitted = %v, want %v", got, tc.wantWarning)
			}
			if multiple == nil {
				return
			}
			names, ok := multiple.Args["ns_names"].([]string)
			if !ok || len(names) == 0 {
				t.Fatalf("warning must carry a non-empty ns_names, got %#v", multiple.Args["ns_names"])
			}
		})
	}
}

// A parent that also serves the child zone answers authoritatively instead of
// referring. arpa is the live case: the root servers serve it directly, and
// each trims the additional section of that answer differently. Such a
// response is not a referral and must not take part in the comparison.
func TestConsistency05DelegationNSSetIgnoresAuthoritativeParent(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	// Two parents answer from the answer section with AA set, carrying
	// differently trimmed glue. Both are ignored, so nothing is compared.
	authoritative := func(owner string, glue map[string][]string, answerFrom string) packet.Packet {
		names := make([]string, 0, len(glue))
		for name := range glue {
			names = append(names, name)
		}
		sort.Strings(names)
		p := nsPacket(owner, names)
		for _, name := range names {
			for _, address := range glue[name] {
				ip, err := netip.ParseAddr(address)
				if err != nil {
					continue
				}
				hdr := dns.Header{Name: dnsutil.Fqdn(name), Class: dns.ClassINET, TTL: 60}
				if ip.Is4() {
					aRR := &dns.A{Hdr: hdr}
					aRR.Addr = ip.Unmap()
					p.Msg.Extra = append(p.Msg.Extra, aRR)
				} else {
					aaaaRR := &dns.AAAA{Hdr: hdr}
					aaaaRR.Addr = ip
					p.Msg.Extra = append(p.Msg.Extra, aaaaRR)
				}
			}
		}
		p.AnswerFrom = answerFrom
		return p
	}
	trimmed := map[string][]string{
		"ns1.example": {"192.0.2.1"},
		"ns2.example": {"192.0.2.2", "2001:db8::2"},
	}

	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				authoritative(name, fullTestGlue(), "192.0.2.101"),
				authoritative(name, trimmed, "192.0.2.102"),
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET", "DELEGATION_NS_SET")
}

// RFC 2181 section 9 lets a truncated response carry the partial RRset that
// did not fit. With resolver.defaults.fallback disabled the transport hands
// that response back as is, so the testcase must skip it rather than read a
// short NS RRset as a different delegation.
func TestConsistency05DelegationNSSetIgnoresTruncatedResponse(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	truncated := glueParentPacket("example", map[string][]string{
		"ns1.example": {"192.0.2.1"},
	}, "192.0.2.102")
	truncated.Msg.Truncated = true

	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
				truncated,
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET")
	// The truncated response contributes no glue either, so the remaining
	// parent's complete glue still matches the child.
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

// An upward referral answers with the root NS RRset instead of delegating the
// queried zone. The owner name does not match, so it is not a usable referral.
func TestConsistency05DelegationNSSetIgnoresUpwardReferral(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	upward := referralPacket(".", []string{"a.root-servers.net", "b.root-servers.net"})
	upward.AnswerFrom = "192.0.2.102"

	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
				upward,
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET")
}

// The delegation is the authority-section NS RRset. NS records that appear
// elsewhere in a referral are not part of it, so a parent that repeats or
// pads NS records in the additional section still serves one delegation.
func TestConsistency05DelegationNSSetReadsAuthoritySectionOnly(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	padded := glueParentPacket("example", fullTestGlue(), "192.0.2.102")
	extraNS := &dns.NS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	extraNS.Ns = dnsutil.Fqdn("ns3.example")
	padded.Msg.Extra = append(padded.Msg.Extra, extraNS)

	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			return []packet.Packet{
				glueParentPacket(name, fullTestGlue(), "192.0.2.101"),
				padded,
			}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "MULTIPLE_DELEGATION_NS_SET")
}

// Glue is only credible for names the same response delegates to. An address
// record for an unrelated owner in the additional section is not glue.
func TestConsistency05GlueIgnoresOwnerOutsideAuthoritySet(t *testing.T) {
	ctx := tctest.Context(t)

	stubConsistency05Child(t, ctx)

	// The referral delegates ns1 and ns2 but also carries an address record
	// for an undelegated name. Treating that as glue would report it as
	// unconfirmed by the child.
	queryParentAll = func(_ context.Context, _ *zone.Zone, name string, qtype string) ([]packet.Packet, error) {
		if strings.EqualFold(qtype, "NS") {
			p := glueParentPacket(name, fullTestGlue(), "192.0.2.101")
			strayRR := &dns.A{Hdr: dns.Header{Name: dnsutil.Fqdn("stray.example"), Class: dns.ClassINET, TTL: 60}}
			strayRR.Addr = netip.MustParseAddr("192.0.2.66")
			p.Msg.Extra = append(p.Msg.Extra, strayRR)
			return []packet.Packet{p}, nil
		}
		return []packet.Packet{}, nil
	}

	entries := runConsistency05(t, ctx, "example")
	tctest.RequireNoTag(t, entries, "IN_DOMAIN_ADDR_MISMATCH")
	tctest.RequireTags(t, entries, "ADDRESSES_MATCH")
}

func TestConsistency06MultipleMnames(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "mname1.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacket("example", 1, "mname2.example", "hostmaster.example", 3600, 600, 86400, 60)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Consistency06(ctx, &z)
	if err != nil {
		t.Fatalf("consistency06: %v", err)
	}
	tctest.RequireTags(t, entries, "MULTIPLE_SOA_MNAMES", "SOA_MNAME")
	entry := tctest.RequireTag(t, entries, "SOA_MNAME")
	if _, ok := entry.Args["servers"]; !ok {
		t.Fatalf("expected typed servers in SOA_MNAME args: %#v", entry.Args)
	}
	if _, ok := entry.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
	}
}

func soaPacket(owner string, serial uint32, mname string, rname string, refresh uint32, retry uint32, expire uint32, minimum uint32) packet.Packet {
	return tctest.Response(tctest.Answers(tctest.SOARR(owner,
		tctest.MName(mname), tctest.RName(rname), tctest.Serial(serial),
		tctest.SOATimers(refresh, retry, expire, minimum))))
}

func nsPacket(owner string, nsNames []string) packet.Packet {
	return tctest.Response(tctest.Answers(tctest.NSRRs(owner, nsNames...)...))
}

func nsPacketTTL(owner string, nsNames []string, ttl uint32) packet.Packet {
	return tctest.Response(tctest.Answers(tctest.TTL(ttl, tctest.NSRRs(owner, nsNames...)...)...))
}

// referralPacket builds a parent referral for owner: NS records in the
// authority section, an empty answer section and AA clear. This is what a
// delegating parent actually sends, as opposed to nsPacket, which models an
// authoritative answer from a server that holds the zone itself.
func referralPacket(owner string, nsNames []string) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Authority(tctest.NSRRs(owner, nsNames...)...))
}

// runConsistency05 runs Consistency05 over zoneName and fails on error.
func runConsistency05(t *testing.T, ctx context.Context, zoneName string) []*logger.Entry {
	t.Helper()

	z := zone.Zone{Name: dnsname.New(zoneName)}
	entries, err := Consistency05(ctx, &z)
	if err != nil {
		t.Fatalf("consistency05: %v", err)
	}
	return entries
}

// nsPacketWithGlue builds a referral carrying NS records plus glue (A/AAAA)
// in the additional section, keyed by owner name.
func nsPacketWithGlue(owner string, glue map[string][]string) packet.Packet {
	names := make([]string, 0, len(glue))
	for name := range glue {
		names = append(names, name)
	}
	sort.Strings(names)

	p := referralPacket(owner, names)
	for _, name := range names {
		for _, address := range glue[name] {
			if _, err := netip.ParseAddr(address); err != nil {
				continue
			}
			p.Msg.Extra = append(p.Msg.Extra, tctest.AddrRR(name, address))
		}
	}
	return p
}

func addrPacket(name string, qtype string, address string) packet.Packet {
	if _, err := netip.ParseAddr(address); err != nil {
		return packet.Packet{}
	}
	var rr dns.RR
	switch strings.ToUpper(qtype) {
	case "A":
		rr = tctest.ARR(name, address)
	case "AAAA":
		rr = tctest.AAAARR(name, address)
	default:
		return packet.Packet{}
	}
	return tctest.Response(tctest.Answers(rr))
}

// The NXDOMAIN SOA only marks the negative answer, so its timers stay zero.
func nxdomainPacket(name string) packet.Packet {
	return tctest.Response(tctest.NXDOMAIN(),
		tctest.Authority(tctest.SOARR(name, tctest.MName("ns1.example"),
			tctest.RName("hostmaster.example"), tctest.Serial(0), tctest.SOATimers(0, 0, 0, 0))))
}
