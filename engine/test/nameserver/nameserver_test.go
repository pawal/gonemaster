package nameserver

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/logger"
	ens "codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/recursor/recursortest"
	"codeberg.org/pawal/gonemaster/engine/test/internal/tctest"
	"codeberg.org/pawal/gonemaster/engine/transport"
	"codeberg.org/pawal/gonemaster/engine/util"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

func TestNameserver01RecursorAndNoRecursor(t *testing.T) {
	ctx := tctest.Context(t)

	// A genuine open recursor advertises recursion available (RA=1); when
	// asked for a name outside any zone it serves it recurses and returns a
	// non-authoritative NXDOMAIN. The RA bit is what separates it from an
	// authoritative-only server that also answers NXDOMAIN (see
	// TestNameserver01NxdomainWithoutRANotRecursor).
	nsRecursor := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeNameError
		msg.RecursionAvailable = true
		return packet.Packet{Msg: msg}
	})
	nsNoRecursor := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		return packet.Packet{Msg: msg}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{nsRecursor, nsNoRecursor}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver01(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver01: %v", err)
	}
	tctest.RequireTags(t, entries, "IS_A_RECURSOR", "NO_RECURSOR")
}

func TestNameserver01NxdomainWithAANotRecursor(t *testing.T) {
	ctx := tctest.Context(t)

	// Server returns NXDOMAIN with AA=1 on all probes (fake root authority).
	// This should NOT be classified as a recursor.
	nsFakeRoot := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeNameError
		msg.Authoritative = true
		return packet.Packet{Msg: msg}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{nsFakeRoot}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver01(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver01: %v", err)
	}
	tctest.RequireNoTag(t, entries, "IS_A_RECURSOR")
	tctest.RequireTags(t, entries, "NO_RECURSOR")
}

func TestNameserver01NxdomainWithoutRANotRecursor(t *testing.T) {
	ctx := tctest.Context(t)

	// Regression for the last.org false positive: a non-authoritative NXDOMAIN
	// with RA=0 proves the server is not recursing, so it must be NO_RECURSOR.
	nsCloudflare := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeNameError
		return packet.Packet{Msg: msg}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{nsCloudflare}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver01(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver01: %v", err)
	}
	tctest.RequireNoTag(t, entries, "IS_A_RECURSOR")
	tctest.RequireTags(t, entries, "NO_RECURSOR")
}

func TestNameserver01RAWithAnswerIsRecursor(t *testing.T) {
	ctx := tctest.Context(t)

	// Server returns NOERROR with RA=1 and a real ANSWER record for the
	// out-of-bailiwick probe. That is recursion: the server resolved a name
	// it has no authority over and returned data.
	nsRAAnswer := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		msg.RecursionAvailable = true
		a := &dns.A{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Type), Class: dns.ClassINET, TTL: 60}}
		a.Addr = netip.MustParseAddr("203.0.113.1")
		msg.Answer = []dns.RR{a}
		return packet.Packet{Msg: msg}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{nsRAAnswer}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver01(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver01: %v", err)
	}
	tctest.RequireTags(t, entries, "IS_A_RECURSOR")
}

func TestNameserver01RAReferralIsNotRecursor(t *testing.T) {
	ctx := tctest.Context(t)

	// Authoritative-only server that returns NOERROR + RA=1 + empty
	// ANSWER + non-empty AUTHORITY (a referral). This is the leaked-RA
	// pattern observed against ns1.kptc.kp in the cohort: a referral,
	// not recursion. The new rule must NOT flag this as a recursor.
	nsRAReferral := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		msg.RecursionAvailable = true
		_ = q.Type
		nsRR := &dns.NS{Hdr: dns.Header{Name: ".", Class: dns.ClassINET, TTL: 3600}}
		nsRR.Ns = "a.root-servers.net."
		msg.Ns = []dns.RR{nsRR}
		return packet.Packet{Msg: msg}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{nsRAReferral}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver01(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver01: %v", err)
	}
	tctest.RequireNoTag(t, entries, "IS_A_RECURSOR")
	tctest.RequireTags(t, entries, "NO_RECURSOR")
}

func TestNameserver01RAOnSomeAnswerIsRecursor(t *testing.T) {
	ctx := tctest.Context(t)

	// One probe gets a recursive answer (RA=1 + real ANSWER record); the
	// other two get authoritative-style NXDOMAIN responses. A single
	// recursive response is enough to classify the server as a recursor.
	queries := 0
	nsMixed := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		queries++
		msg := new(dns.Msg)
		if queries == 1 {
			msg.Rcode = dns.RcodeSuccess
			msg.RecursionAvailable = true
			a := &dns.A{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Type), Class: dns.ClassINET, TTL: 60}}
			a.Addr = netip.MustParseAddr("203.0.113.1")
			msg.Answer = []dns.RR{a}
			return packet.Packet{Msg: msg}
		}
		msg.Rcode = dns.RcodeNameError
		msg.Authoritative = true
		return packet.Packet{Msg: msg}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{nsMixed}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver01(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver01: %v", err)
	}
	tctest.RequireTags(t, entries, "IS_A_RECURSOR")
}

func TestNameserver01NxdomainMixedAAIsRecursor(t *testing.T) {
	ctx := tctest.Context(t)

	// A recursor (RA=1) returns NXDOMAIN on all probes, but only some have
	// AA=1. Since not ALL NXDOMAIN responses are authoritative and recursion
	// is available, classify as recursor.
	queryCount := 0
	nsMixed := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeNameError
		msg.RecursionAvailable = true
		queryCount++
		if queryCount <= 2 {
			msg.Authoritative = true
		}
		return packet.Packet{Msg: msg}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{nsMixed}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver01(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver01: %v", err)
	}
	tctest.RequireTags(t, entries, "IS_A_RECURSOR")
}

func TestNameserver01ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		gate := tctest.NewGate()
		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if strings.EqualFold(q.Type, "A") && strings.EqualFold(q.Name, nonExistentNames[0]) {
					gate.Arrive(id)
				}
				msg := new(dns.Msg)
				msg.Rcode = dns.RcodeNameError
				// RA=1 so both servers classify as recursors; this test
				// exercises parallel fan-out and the consolidated entry.
				msg.RecursionAvailable = true
				return packet.Packet{Msg: msg}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", hook("ns2"))

		tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
			return []ens.Nameserver{ns1, ns2}, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var nsErr error
		go func() {
			entries, nsErr = Nameserver01(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if nsErr != nil {
			t.Fatalf("nameserver01: %v", nsErr)
		}

		var found *logger.Entry
		for _, entry := range entries {
			if entry == nil || entry.Tag != "IS_A_RECURSOR" {
				continue
			}
			if found != nil {
				t.Fatalf("expected single consolidated IS_A_RECURSOR entry, got multiple")
			}
			found = entry
		}
		if found == nil {
			t.Fatalf("expected IS_A_RECURSOR entry, got none")
		}
		servers := tctest.Servers(t, found.Args["servers"])
		if len(servers) != 2 {
			t.Fatalf("expected 2 servers in consolidated entry, got %d", len(servers))
		}
		if servers[0]["ns"] != "ns1.example" || servers[1]["ns"] != "ns2.example" {
			t.Fatalf("expected sorted ns1/ns2, got %v", servers)
		}
		if servers[0]["address"] != "192.0.2.1" || servers[1]["address"] != "192.0.2.2" {
			t.Fatalf("expected addresses 192.0.2.1/192.0.2.2, got %v", servers)
		}
	})
}

func TestNameserver02EDNS0Support(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.3", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "SOA") {
			return soaPacketWithEdns("example", 0, 0, nil)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver02(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver02: %v", err)
	}
	tctest.RequireTags(t, entries, "EDNS0_SUPPORT")
}

func TestNameserver02EDNS0SupportSkipsSilentServer(t *testing.T) {
	answer := func(q tctest.Query) packet.Packet { return soaPacketWithEdns("example", 0, 0, nil) }
	silent := func(q tctest.Query) packet.Packet { return packet.Packet{} }

	tests := []struct {
		name  string
		first tctest.Handler
		want  []string
	}{
		{"one server silent", answer, []string{"ns1.example/192.0.2.3"}},
		{"every server silent", silent, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.3", tt.first)
			ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.4", silent)
			tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
				return []ens.Nameserver{ns1, ns2}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := Nameserver02(ctx, &z)
			if err != nil {
				t.Fatalf("nameserver02: %v", err)
			}
			tctest.RequireTags(t, entries, "NO_RESPONSE")
			if tt.want == nil {
				tctest.RequireNoTag(t, entries, "EDNS0_SUPPORT")
				return
			}
			entry := tctest.RequireTag(t, entries, "EDNS0_SUPPORT")
			if got := tctest.ServerEndpoints(t, entry.Args); !slices.Equal(got, tt.want) {
				t.Fatalf("EDNS0_SUPPORT servers = %v, want %v", got, tt.want)
			}
		})
	}
}

// ednsFailure answers a plain query with fallback, fails an EDNS query with err and counts both.
func ednsFailure(err error, fallback packet.Packet, probes, fallbacks *int) tctest.RawHandler {
	return func(_ context.Context, _, _, _ string, opts *ens.QueryOptions) (packet.Packet, error) {
		if opts != nil && opts.EDNSDetails != nil {
			*probes++
			return packet.Packet{}, err
		}
		*fallbacks++
		return fallback, nil
	}
}

func TestNameserver02FailedEDNSQuery(t *testing.T) {
	answer := packet.Packet{Msg: soaMsg("example")}
	malformed := func(reason string) error {
		return &transport.MalformedResponse{Reason: reason, Protocol: "udp"}
	}
	tests := []struct {
		name      string
		err       error
		fallback  packet.Packet
		want      string
		fallbacks int
	}{
		{"no reply, plain query answered", errors.New("i/o timeout"), answer, "BREAKS_ON_EDNS", 1},
		{"two OPT RRs", malformed("multiple_opt"), answer, "EDNS_MULTIPLE_OPT", 0},
		{"trailing octets, plain query answered", malformed("trailing_octets"), answer, "BREAKS_ON_EDNS", 1},
		{"trailing octets, plain query silent", malformed("trailing_octets"), packet.Packet{}, "NO_RESPONSE", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			var probes, fallbacks int
			broken := tctest.NSRaw(t, ctx, tctest.Recursor(t, nil), "ns1.example", "192.0.2.3",
				ednsFailure(tt.err, tt.fallback, &probes, &fallbacks))
			tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
				return []ens.Nameserver{broken}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			// The second run reads the cache.
			for range 2 {
				entries, err := Nameserver02(ctx, &z)
				if err != nil {
					t.Fatalf("nameserver02: %v", err)
				}
				entry := tctest.RequireTag(t, entries, tt.want)
				tctest.RequireArg(t, entry, "ns", "ns1.example")
				tctest.RequireArg(t, entry, "address", "192.0.2.3")
				tctest.RequireArg(t, entry, "domain", "example")
				for _, tag := range []string{"BREAKS_ON_EDNS", "EDNS_MULTIPLE_OPT", "NO_RESPONSE", "EDNS0_SUPPORT"} {
					if tag != tt.want {
						tctest.RequireNoTag(t, entries, tag)
					}
				}
			}
			if probes != 1 || fallbacks != tt.fallbacks {
				t.Fatalf("EDNS queries, plain queries = %d, %d, want 1, %d", probes, fallbacks, tt.fallbacks)
			}
		})
	}
}

func TestNameserver02EDNSMultipleOPTSuppressesSummary(t *testing.T) {
	ctx := tctest.Context(t)
	var probes, fallbacks int
	broken := tctest.NSRaw(t, ctx, tctest.Recursor(t, nil), "ns1.example", "192.0.2.3",
		ednsFailure(&transport.MalformedResponse{Reason: "multiple_opt", Protocol: "udp"}, packet.Packet{}, &probes, &fallbacks))
	healthy := tctest.NS(t, ctx, "ns2.example", "192.0.2.4", func(tctest.Query) packet.Packet {
		return soaPacketWithEdns("example", 0, 0, nil)
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{broken, healthy}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver02(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver02: %v", err)
	}
	tctest.RequireCount(t, entries, "EDNS_MULTIPLE_OPT", 1)
	tctest.RequireNoTag(t, entries, "EDNS0_SUPPORT")
}

func TestNameserver03AXFRAvailable(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.4", nil)
	soaRR := soaRecord("example")
	ns1.SetAXFRHook(func(_ context.Context, _ string, callback func(dns.RR) bool, _ string) error {
		if callback != nil {
			callback(soaRR)
		}
		return nil
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver03(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver03: %v", err)
	}
	tctest.RequireTags(t, entries, "AXFR_AVAILABLE")
}

func TestNameserver03EmptyTransferIsFailure(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.4", nil)
	ns1.SetAXFRHook(func(_ context.Context, _ string, _ func(dns.RR) bool, _ string) error {
		return nil
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver03(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver03: %v", err)
	}
	tctest.RequireTags(t, entries, "AXFR_FAILURE")
	tctest.RequireNoTag(t, entries, "AXFR_AVAILABLE")
}

func TestNameserver03BlockedAddressYieldsNoFinding(t *testing.T) {
	ctx := tctest.Context(t)
	ns1 := tctest.NS(t, ctx, "ns1.example", "127.0.0.1", nil) // no AXFR hook
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver03(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver03: %v", err)
	}
	tctest.RequireNoTag(t, entries, "AXFR_FAILURE")
	tctest.RequireNoTag(t, entries, "AXFR_AVAILABLE")
}

// axfrRestoreContext builds a context with a controllable AXFR cache and a
// no-network profile so a restored transfer must be replayed from cache.
func axfrRestoreContext(t *testing.T, store *ens.CacheStore) context.Context {
	t.Helper()
	tctest.Setup(t)
	prof := dnstest.DefaultProfile(t)
	prof.NoNetwork = true
	ctx := ens.WithCache(context.Background(), store)
	return profile.WithContext(ctx, prof)
}

func packSOAWire(t *testing.T, owner string) []byte {
	t.Helper()
	m := new(dns.Msg)
	m.Answer = []dns.RR{soaRecord(owner)}
	if err := m.Pack(); err != nil {
		t.Fatalf("pack soa: %v", err)
	}
	return append([]byte(nil), packet.Wire(m)...)
}

func TestNameserver03AXFRRestoredAvailable(t *testing.T) {
	store := ens.NewCacheStore()
	if err := store.ImportAXFREntries([]ens.AXFREntry{
		{Address: "192.0.2.4", Name: "example", QClass: "IN", RRs: [][]byte{packSOAWire(t, "example")}},
	}); err != nil {
		t.Fatalf("import axfr: %v", err)
	}
	ctx := axfrRestoreContext(t, store)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.4", nil) // no AXFR hook
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver03(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver03: %v", err)
	}
	tctest.RequireTags(t, entries, "AXFR_AVAILABLE")
	tctest.RequireNoTag(t, entries, "AXFR_FAILURE")
}

func TestNameserver03AXFRRestoredFailure(t *testing.T) {
	store := ens.NewCacheStore()
	if err := store.ImportAXFREntries([]ens.AXFREntry{
		{Address: "192.0.2.4", Name: "example", QClass: "IN", NoTransfer: true},
	}); err != nil {
		t.Fatalf("import axfr: %v", err)
	}
	ctx := axfrRestoreContext(t, store)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.4", nil)
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver03(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver03: %v", err)
	}
	tctest.RequireTags(t, entries, "AXFR_FAILURE")
	tctest.RequireNoTag(t, entries, "AXFR_AVAILABLE")
}

func TestNameserver04DifferentSourceIP(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.5", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		return packet.Packet{Msg: msg, AnswerFrom: "192.0.2.99:53"}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver04(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver04: %v", err)
	}
	tctest.RequireTags(t, entries, "DIFFERENT_SOURCE_IP")
}

func TestNameserver05AAAAWellProcessed(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.6", func(q tctest.Query) packet.Packet {
		switch strings.ToUpper(q.Type) {
		case "A":
			return aPacket(q.Name, "192.0.2.10")
		case "AAAA":
			return aaaaPacket(q.Name, "2001:db8::1")
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver05(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver05: %v", err)
	}
	tctest.RequireTags(t, entries, "AAAA_WELL_PROCESSED")
}

func TestNameserver05AAAAWellProcessedWithoutAAAA(t *testing.T) {
	tests := []struct {
		name string
		a    func(name string) packet.Packet
		want bool
	}{
		{"nodata", func(name string) packet.Packet { return aPacket(name, "192.0.2.10") }, true},
		{"a dropped", func(string) packet.Packet { return packet.Packet{} }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.6", func(q tctest.Query) packet.Packet {
				switch strings.ToUpper(q.Type) {
				case "A":
					return tt.a(q.Name)
				case "AAAA":
					return tctest.Response(tctest.Question(q.Name, dns.TypeAAAA))
				}
				return packet.Packet{}
			})
			tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
				return []ens.Nameserver{ns1}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := Nameserver05(ctx, &z)
			if err != nil {
				t.Fatalf("nameserver05: %v", err)
			}
			if got := tctest.Has(entries, "AAAA_WELL_PROCESSED"); got != tt.want {
				t.Fatalf("AAAA_WELL_PROCESSED emitted = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestNameserver05ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		gate := tctest.NewGate()
		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if strings.EqualFold(q.Type, "A") && strings.EqualFold(q.Name, "example") {
					gate.Arrive(id)
				}
				return packet.Packet{}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.2", hook("ns2"))

		tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
			return []ens.Nameserver{ns1, ns2}, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var nsErr error
		go func() {
			entries, nsErr = Nameserver05(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if nsErr != nil {
			t.Fatalf("nameserver05: %v", nsErr)
		}

		var order []string
		var addresses []string
		for _, entry := range tctest.All(entries, "NO_RESPONSE") {
			tctest.RequireArgShape(t, entry, tctest.ArgShape{})
			if ns, ok := entry.Args["ns"].(string); ok {
				order = append(order, ns)
			}
			if address, ok := entry.Args["address"].(string); ok {
				addresses = append(addresses, address)
			}
		}
		if len(order) != 2 {
			t.Fatalf("expected 2 no-response entries, got %v", order)
		}
		if order[0] != "ns1.example" || order[1] != "ns2.example" {
			t.Fatalf("expected deterministic log order, got %v", order)
		}
		if len(addresses) != 2 || addresses[0] != "192.0.2.1" || addresses[1] != "192.0.2.2" {
			t.Fatalf("expected deterministic address order, got %v", addresses)
		}
	})
}

func TestNameserver06NotResolved(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &glueNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example")}, nil
	})
	tctest.Stub(t, &apexNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns2.example")}, nil
	})
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.7", nil)
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver06(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver06: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "CAN_NOT_BE_RESOLVED")
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 1 || servers[0]["ns"] != "ns2.example" {
		t.Fatalf("expected typed unresolved nameserver list, got %#v", entry.Args["servers"])
	}
	if _, ok := entry.Args["nsname_list"]; ok {
		t.Fatalf("legacy key nsname_list should not be present: %#v", entry.Args)
	}
}

// ns06Zones adds example, delegated to nsNames, and ok, whose server ns.ok also serves example.
func ns06Zones(zones []recursortest.Zone, nsNames ...string) []recursortest.Zone {
	ok := recursortest.Zone{
		Name: "ok",
		NS:   []string{"ns.ok"},
		Glue: map[string]string{"ns.ok": "192.0.2.81"},
		Answer: func(qname string, qtype string) packet.Packet {
			switch {
			case qname == "ns.ok" && qtype == "A":
				return tctest.Response(tctest.Answers(tctest.ARR("ns.ok", "192.0.2.81")))
			case qname == "example" && qtype == "NS":
				return tctest.Response(tctest.Answers(tctest.NSRRs("example", nsNames...)...))
			case qname == "example" && qtype == "SOA":
				return tctest.Response(tctest.Answers(tctest.SOARR("example")))
			}
			return tctest.Response(tctest.Authority(tctest.SOARR("ok")))
		},
	}
	return append(slices.Clone(zones), ok, recursortest.Zone{Name: "example", NS: nsNames})
}

func ns06Shape(t *testing.T, name string) recursortest.Shape {
	t.Helper()
	for _, shape := range recursortest.Shapes() {
		if shape.Name == name {
			return shape
		}
	}
	t.Fatalf("no shape %q", name)
	return recursortest.Shape{}
}

func TestNameserver06AddressOutcomes(t *testing.T) {
	tests := []struct {
		shape string
		item  map[string]any
	}{
		{"mutual glueless delegation", map[string]any{"ns": "ns.mx", "reason": "loop", "loop_name": "ns.mx"}},
		{"delegation ring", map[string]any{"ns": "ns.ga", "reason": "loop", "loop_name": "ns.ga"}},
		{"fan-out", map[string]any{"ns": "ns1.fa", "reason": "loop", "loop_name": "ns1.fa"}},
		{"nxdomain", map[string]any{"ns": "ns.nx", "reason": "nxdomain"}},
		{"refused", map[string]any{"ns": "ns.rf", "reason": "rcode", "detail": "REFUSED"}},
		{"cname into a looping zone", map[string]any{"ns": "ns.cw", "reason": "loop", "loop_name": "ns.mx"}},
		{"nodata", map[string]any{"ns": "ns.nd", "reason": "nodata"}},
		{"no response", map[string]any{"ns": "ns.nr", "reason": "no-response"}},
		{"recovered loop on an infrastructure name", map[string]any{"ns": "ns.lame", "reason": "rcode", "detail": "SERVFAIL"}},
		{"revisit of a missing name", map[string]any{"ns": "ns.am", "reason": "no-response"}},
	}
	for _, tt := range tests {
		shape := ns06Shape(t, tt.shape)
		for _, delegation := range []struct {
			tag     string
			nsNames []string
		}{
			{"CAN_NOT_BE_RESOLVED", []string{shape.Outer, "ns.ok"}},
			{"NO_RESOLUTION", []string{shape.Outer}},
		} {
			t.Run(tt.shape+"/"+delegation.tag, func(t *testing.T) {
				ctx := tctest.Context(t)
				r, queries := recursortest.Recursor(t, ctx, ns06Zones(shape.Zones, delegation.nsNames...)...)
				z := tctest.Zone(t, "example", r)
				if _, err := glueNames(ctx, z); err != nil {
					t.Fatalf("glue names: %v", err)
				}
				if _, err := apexNSNames(ctx, z); err != nil {
					t.Fatalf("apex NS names: %v", err)
				}
				if _, err := allNameservers(ctx, z); err != nil {
					t.Fatalf("all nameservers: %v", err)
				}
				before := queries.Load()
				if before == 0 {
					t.Fatalf("discovery sent no query")
				}

				entries, err := Nameserver06(ctx, z)
				if err != nil {
					t.Fatalf("nameserver06: %v", err)
				}
				if sent := queries.Load() - before; sent != 0 {
					t.Fatalf("nameserver06 sent %d queries, want 0", sent)
				}
				entry := tctest.RequireTag(t, entries, delegation.tag)
				tctest.RequireArgShape(t, entry, tctest.ArgShape{})
				servers := tctest.Servers(t, entry.Args["servers"])
				if len(servers) != 1 || !maps.Equal(servers[0], tt.item) {
					t.Fatalf("servers = %#v, want [%#v]", servers, tt.item)
				}
			})
		}
	}
}

func TestNameserver06CNAMEOutcome(t *testing.T) {
	tests := []struct {
		name    string
		tested  recursortest.Zone
		tag     string
		queries int64
	}{
		{"one name is a cname", recursortest.Zone{
			Name: "tested", NS: []string{"ns.self", "ns1.tested"}, Glue: map[string]string{"ns1.tested": "192.0.2.50"},
			Answer: func(qname string, qtype string) packet.Packet {
				if qname == "ns1.tested" && qtype == "A" {
					return dnstest.Response(dnstest.Answers(dnstest.ARR(qname, "192.0.2.50")))
				}
				return dnstest.NoData(qname)
			},
		}, "CAN_NOT_BE_RESOLVED", 10},
		{"the only name is a cname", recursortest.Zone{Name: "tested", NS: []string{"ns.self"}}, "NO_RESOLUTION", 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			zones := append(ns06Shape(t, "cname self-loop").Zones, tt.tested)
			r, queries := recursortest.Recursor(t, ctx, zones...)
			z := tctest.Zone(t, "tested", r)

			entries, err := Nameserver06(ctx, z)
			if err != nil {
				t.Fatalf("nameserver06: %v", err)
			}
			entry := tctest.RequireTag(t, entries, tt.tag)
			tctest.RequireArgShape(t, entry, tctest.ArgShape{})
			servers := tctest.Servers(t, entry.Args["servers"])
			want := map[string]any{"ns": "ns.self", "reason": "cname", "detail": "loop"}
			if len(servers) != 1 || !maps.Equal(servers[0], want) {
				t.Fatalf("servers = %#v, want [%#v]", servers, want)
			}
			// Reruns read the cache, so the total stays within the distinct exchanges.
			for range 2 {
				if _, err := Nameserver06(ctx, z); err != nil {
					t.Fatalf("nameserver06 rerun: %v", err)
				}
			}
			if got := queries.Load(); got > tt.queries {
				t.Fatalf("queries = %d, want at most %d", got, tt.queries)
			}
		})
	}
}

func TestNameserver06NameWithoutOutcomeHasNoReason(t *testing.T) {
	ctx := tctest.Context(t)
	r, _ := recursortest.Recursor(t, ctx)
	z := tctest.Zone(t, "example", r)
	tctest.Stub(t, &glueNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return []dnsname.Name{dnsname.New("ns1.example"), dnsname.New("ns2.example")}, nil
	})
	tctest.Stub(t, &apexNSNames, func(_ context.Context, _ *zone.Zone) ([]dnsname.Name, error) {
		return nil, nil
	})
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.7", nil)
	tctest.Stub(t, &allNameservers, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	entries, err := Nameserver06(ctx, z)
	if err != nil {
		t.Fatalf("nameserver06: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "CAN_NOT_BE_RESOLVED")
	servers := tctest.Servers(t, entry.Args["servers"])
	want := map[string]any{"ns": "ns2.example"}
	if len(servers) != 1 || !maps.Equal(servers[0], want) {
		t.Fatalf("servers = %#v, want [%#v]", servers, want)
	}
}

func TestNameserver06ResolvedNamesHaveNoFinding(t *testing.T) {
	ctx := tctest.Context(t)
	r, _ := recursortest.Recursor(t, ctx, ns06Zones(nil, "ns.ok")...)
	z := tctest.Zone(t, "example", r)

	entries, err := Nameserver06(ctx, z)
	if err != nil {
		t.Fatalf("nameserver06: %v", err)
	}
	tctest.RequireTag(t, entries, "CAN_BE_RESOLVED")
	tctest.RequireNoTag(t, entries, "CAN_NOT_BE_RESOLVED", "NO_RESOLUTION")
}

func TestNameserver07NoUpwardReferral(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.8", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		return packet.Packet{Msg: msg}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver07(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver07: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "NO_UPWARD_REFERRAL")
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 1 || servers[0]["ns"] != "ns1.example" {
		t.Fatalf("expected typed nameserver list for NO_UPWARD_REFERRAL, got %#v", entry.Args["servers"])
	}
	if _, ok := entry.Args["nsname_list"]; ok {
		t.Fatalf("legacy key nsname_list should not be present: %#v", entry.Args)
	}
}

func TestNameserver08QNameCaseInsensitive(t *testing.T) {
	ctx := tctest.Context(t)

	fixedRand := rand.New(rand.NewSource(42))
	tctest.Stub(t, &scrambleCaseFunc, func(s string, _ *rand.Rand) string { return util.ScrambleCaseWith(s, fixedRand) })

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.9", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		dnsutil.SetQuestion(msg, dnsutil.Fqdn(strings.ToLower(q.Name)), dns.TypeSOA)
		return packet.Packet{Msg: msg}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver08(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver08: %v", err)
	}
	tctest.RequireTags(t, entries, "QNAME_CASE_INSENSITIVE")
}

func TestNameserver08DoesNotReuseDifferentCaseCachedPacket(t *testing.T) {
	ctx := tctest.Context(t)

	var calls int
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.98", func(q tctest.Query) packet.Packet {
		calls++
		msg := new(dns.Msg)
		dnsutil.SetQuestion(msg, dnsutil.Fqdn(q.Name), dns.StringToType[q.Type])
		msg.Authoritative = true
		msg.Rcode = dns.RcodeSuccess
		cname := &dns.CNAME{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 3600}}
		cname.Target = "alias.example."
		msg.Answer = []dns.RR{cname}
		return packet.Packet{Msg: msg}
	})

	if _, err := ns1.QueryWithOptions(ctx, "www.example", "SOA", nil); err != nil {
		t.Fatalf("prime lower-case cache entry: %v", err)
	}

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})
	tctest.Stub(t, &scrambleCaseFunc, func(string, *rand.Rand) string { return "wWw.eXaMpLe" })

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver08(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver08: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected mixed-case query to bypass differently cased cached packet, got %d network calls", calls)
	}
	tctest.RequireTags(t, entries, "QNAME_CASE_SENSITIVE")
	tctest.RequireNoTag(t, entries, "QNAME_CASE_INSENSITIVE")
}

// A run seed fixes the scrambled query names; a change here invalidates saved captures.
func TestNameserverCaseSeeded(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(context.Context, *zone.Zone) ([]*logger.Entry, error)
		want []string
	}{
		{"nameserver08", Nameserver08, []string{"wWW.ExamPle"}},
		{"nameserver09", Nameserver09, []string{"Www.exAmPLe", "wWW.eXamPle"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := util.WithSeed(tctest.Context(t), 7)
			var mu sync.Mutex
			var names []string
			ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.11", func(q tctest.Query) packet.Packet {
				mu.Lock()
				names = append(names, q.Name)
				mu.Unlock()
				return soaPacket("example")
			})
			tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
				return []ens.Nameserver{ns1}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			if _, err := tc.run(ctx, &z); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			slices.Sort(names)
			if !slices.Equal(names, tc.want) {
				t.Fatalf("query names = %q, want %q", names, tc.want)
			}
		})
	}
}

func TestNameserver09CaseQueriesSameAnswer(t *testing.T) {
	ctx := tctest.Context(t)

	fixedRand := rand.New(rand.NewSource(42))
	tctest.Stub(t, &scrambleCaseFunc, func(s string, _ *rand.Rand) string { return util.ScrambleCaseWith(s, fixedRand) })

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.10", func(q tctest.Query) packet.Packet {
		return soaPacket("example")
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver09(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver09: %v", err)
	}
	tctest.RequireTags(t, entries, "CASE_QUERY_SAME_ANSWER", "CASE_QUERIES_RESULTS_OK")
}

func TestNameserver10NoResponseEDNS1(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.11", func(q tctest.Query) packet.Packet {
		if q.Opts != nil && q.Opts.EDNSDetails != nil && q.Opts.EDNSDetails.Version != nil {
			if *q.Opts.EDNSDetails.Version == 0 {
				return soaPacket("example")
			}
			if *q.Opts.EDNSDetails.Version == 1 {
				return packet.Packet{}
			}
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver10(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver10: %v", err)
	}
	tctest.RequireTags(t, entries, "N10_NO_RESPONSE_EDNS1_QUERY")

	var entry *logger.Entry
	for _, item := range entries {
		if item != nil && item.Tag == "N10_NO_RESPONSE_EDNS1_QUERY" {
			entry = item
			break
		}
	}
	if entry == nil {
		t.Fatalf("expected N10_NO_RESPONSE_EDNS1_QUERY entry payload")
	}
	if _, ok := entry.Args["ns_ip_list"]; ok {
		t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
	}
	addresses, ok := entry.Args["addresses"].([]string)
	if !ok || len(addresses) != 1 {
		t.Fatalf("expected one typed address for N10_NO_RESPONSE_EDNS1_QUERY, got %#v", entry.Args["addresses"])
	}
	if strings.Join(addresses, ";") != "192.0.2.11" {
		t.Fatalf("expected deterministic addresses order, got %#v", addresses)
	}
}

func TestNameserver11ReturnsUnknownOption(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.12", func(q tctest.Query) packet.Packet {
		if q.Opts != nil && q.Opts.EDNSDetails != nil && len(q.Opts.EDNSDetails.Data) > 0 {
			return soaPacketWithEdns("example", 0, 0, []dns.EDNS0{&dns.ERFC3597{EDNS0Code: 137}})
		}
		return soaPacketWithEdns("example", 0, 0, nil)
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver11(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver11: %v", err)
	}
	tctest.RequireTags(t, entries, "N11_RETURNS_UNKNOWN_OPTION_CODE")

	var entry *logger.Entry
	for _, item := range entries {
		if item != nil && item.Tag == "N11_RETURNS_UNKNOWN_OPTION_CODE" {
			entry = item
			break
		}
	}
	if entry == nil {
		t.Fatalf("expected N11_RETURNS_UNKNOWN_OPTION_CODE entry payload")
	}
	if _, ok := entry.Args["ns_ip_list"]; ok {
		t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
	}
	addresses, ok := entry.Args["addresses"].([]string)
	if !ok || len(addresses) != 1 {
		t.Fatalf("expected one typed address for N11_RETURNS_UNKNOWN_OPTION_CODE, got %#v", entry.Args["addresses"])
	}
	if strings.Join(addresses, ";") != "192.0.2.12" {
		t.Fatalf("expected deterministic addresses order, got %#v", addresses)
	}
}

func TestNameserver12ZFlags(t *testing.T) {
	cases := []struct {
		name string
		z    uint16
		want bool
	}{
		{"echoed", 3, true},
		{"cleared", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			log := logger.New()
			log.SetProfile(profile.Effective())
			ctx = logger.WithContext(ctx, log)

			resp := tctest.Wire(t, soaPacketWithEdns("example", 0, tc.z, nil))
			ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.13", func(q tctest.Query) packet.Packet {
				return resp
			})
			tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
				return []ens.Nameserver{ns1}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := Nameserver12(ctx, &z)
			if err != nil {
				t.Fatalf("nameserver12: %v", err)
			}
			if !tc.want {
				tctest.RequireNoTag(t, entries, "Z_FLAGS_NOTCLEAR", "NS_ERROR")
				return
			}
			entry := tctest.RequireTag(t, entries, "Z_FLAGS_NOTCLEAR")
			if entry.Level() != "WARNING" {
				t.Fatalf("Z_FLAGS_NOTCLEAR level = %q, want WARNING", entry.Level())
			}
		})
	}
}

func TestNameserverEDNSPassTags(t *testing.T) {
	ednsSOA := func(t *testing.T) tctest.Handler {
		resp := tctest.Wire(t, soaPacketWithEdns("example", 0, 0, nil))
		return func(q tctest.Query) packet.Packet { return resp }
	}
	badvers := func(t *testing.T) tctest.Handler {
		ok := tctest.Wire(t, soaPacketWithEdns("example", 0, 0, nil))
		bad := tctest.Wire(t, tctest.Response(tctest.Secure(), tctest.Rcode(dns.RcodeBadVers)))
		return func(q tctest.Query) packet.Packet {
			if q.Opts != nil && q.Opts.EDNSDetails != nil && q.Opts.EDNSDetails.Version != nil && *q.Opts.EDNSDetails.Version == 1 {
				return bad
			}
			return ok
		}
	}
	dnskey := func(t *testing.T) tctest.Handler {
		resp := tctest.Wire(t, tctest.Response(tctest.Secure(), tctest.Question("example", dns.TypeDNSKEY)))
		return func(q tctest.Query) packet.Packet { return resp }
	}

	cases := []struct {
		name    string
		run     func(context.Context, *zone.Zone) ([]*logger.Entry, error)
		handler func(*testing.T) tctest.Handler
		tag     string
		servers bool
	}{
		{"nameserver10", Nameserver10, badvers, "N10_EDNS_VERSION_OK", false},
		{"nameserver11", Nameserver11, ednsSOA, "N11_UNKNOWN_OPTION_OK", false},
		{"nameserver12", Nameserver12, ednsSOA, "Z_FLAGS_CLEAR", true},
		{"nameserver13", Nameserver13, dnskey, "N13_EDNS_RESPONSE_OK", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			log := logger.New()
			log.SetProfile(profile.Effective())
			ctx = logger.WithContext(ctx, log)

			ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.20", tc.handler(t))
			tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
				return []ens.Nameserver{ns1}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := tc.run(ctx, &z)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			entry := tctest.RequireTag(t, entries, tc.tag)
			if entry.Level() != "INFO" {
				t.Fatalf("%s level = %q, want INFO", tc.tag, entry.Level())
			}
			if tc.servers {
				if got, want := tctest.ServerEndpoints(t, entry.Args), []string{"ns1.example/192.0.2.20"}; !slices.Equal(got, want) {
					t.Fatalf("%s servers = %v, want %v", tc.tag, got, want)
				}
				return
			}
			if got, want := tctest.Strings(t, entry.Args, "addresses"), []string{"192.0.2.20"}; !slices.Equal(got, want) {
				t.Fatalf("%s addresses = %v, want %v", tc.tag, got, want)
			}
		})
	}
}

func TestNameserver13MissingOptInTruncated(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.14", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		msg.Truncated = true
		return packet.Packet{Msg: msg}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver13(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver13: %v", err)
	}
	tctest.RequireTags(t, entries, "MISSING_OPT_IN_TRUNCATED")
}

func TestNameserver13NoEdnsSupport(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.14", func(q tctest.Query) packet.Packet {
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeFormatError
		// No EDNS OPT record in response
		return packet.Packet{Msg: msg}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver13(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver13: %v", err)
	}
	tctest.RequireTags(t, entries, "NO_EDNS_SUPPORT")
}

func TestNameserver15SoftwareVersionAndWrongClass(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.15", func(q tctest.Query) packet.Packet {
		switch strings.ToUpper(q.Type) {
		case "SOA":
			return soaPacket("example")
		case "TXT":
			if strings.EqualFold(q.Name, "version.bind") {
				return txtPacket("version.bind", "bind 9", dns.ClassINET)
			}
			msg := new(dns.Msg)
			msg.Rcode = dns.RcodeSuccess
			return packet.Packet{Msg: msg}
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver15(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver15: %v", err)
	}
	tctest.RequireTags(t, entries, "N15_SOFTWARE_VERSION", "N15_WRONG_CLASS")

	var software *logger.Entry
	for _, item := range entries {
		if item != nil && item.Tag == "N15_SOFTWARE_VERSION" {
			software = item
			break
		}
	}
	if software == nil {
		t.Fatalf("expected N15_SOFTWARE_VERSION entry payload")
	}
	if _, ok := software.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", software.Args)
	}
	servers := tctest.Servers(t, software.Args["servers"])
	if len(servers) != 1 {
		t.Fatalf("expected one typed server for N15_SOFTWARE_VERSION, got %#v", software.Args["servers"])
	}
	if servers[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected server payload for N15_SOFTWARE_VERSION: %#v", servers[0])
	}
	if servers[0]["address"] != "192.0.2.15" {
		t.Fatalf("expected server address in N15_SOFTWARE_VERSION payload, got %#v", servers[0])
	}
}

func soaRecord(owner string) dns.RR {
	return tctest.SOARR(owner, tctest.MName("ns1.example"), tctest.RName("hostmaster.example"))
}

func soaMsg(owner string) *dns.Msg {
	return tctest.Response(tctest.Answers(soaRecord(owner))).Msg
}

func soaPacket(owner string) packet.Packet {
	return packet.Packet{Msg: soaMsg(owner)}
}

func soaPacketWithEdns(owner string, version uint8, z uint16, options []dns.EDNS0) packet.Packet {
	msg := soaMsg(owner)
	msg.UDPSize = 1232
	msg.Version = version
	for _, opt := range options {
		msg.Pseudo = append(msg.Pseudo, opt)
	}
	msg.Flags = z
	return packet.Packet{Msg: msg}
}

// The address and TXT answers model recursor replies, so AA stays clear.
func aPacket(name string, address string) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(), tctest.Answers(tctest.ARR(name, address)))
}

func aaaaPacket(name string, address string) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(), tctest.Answers(tctest.AAAARR(name, address)))
}

func txtPacket(name string, value string, class uint16) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Answers(tctest.Class(class, tctest.TXTRR(name, value))...))
}

func TestNameserver16HasNSID(t *testing.T) {
	ctx := tctest.Context(t)

	nsidValue := "ns1.example"
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.16", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) == "SOA" {
			return soaPacketWithEdns("example", 0, 0, []dns.EDNS0{
				&dns.NSID{Nsid: fmt.Sprintf("%x", nsidValue)},
			})
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver16(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver16: %v", err)
	}
	tctest.RequireTags(t, entries, "N16_HAS_NSID")
	tctest.RequireNoTag(t, entries, "N16_NO_NSID_REVEALED")

	var hasNSID *logger.Entry
	for _, item := range entries {
		if item != nil && item.Tag == "N16_HAS_NSID" {
			hasNSID = item
			break
		}
	}
	if hasNSID == nil {
		t.Fatalf("expected N16_HAS_NSID entry payload")
	}
	if _, ok := hasNSID.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", hasNSID.Args)
	}
	servers := tctest.Servers(t, hasNSID.Args["servers"])
	if len(servers) != 1 {
		t.Fatalf("expected one typed server for N16_HAS_NSID, got %#v", hasNSID.Args["servers"])
	}
	if servers[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected server payload for N16_HAS_NSID: %#v", servers[0])
	}
}

func TestNameserver16NoNSID(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.16", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) == "SOA" {
			return soaPacket("example")
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver16(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver16: %v", err)
	}
	tctest.RequireNoTag(t, entries, "N16_HAS_NSID")
	tctest.RequireTags(t, entries, "N16_NO_NSID_REVEALED")

	var noNSID *logger.Entry
	for _, item := range entries {
		if item != nil && item.Tag == "N16_NO_NSID_REVEALED" {
			noNSID = item
			break
		}
	}
	if noNSID == nil {
		t.Fatalf("expected N16_NO_NSID_REVEALED entry payload")
	}
	if _, ok := noNSID.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", noNSID.Args)
	}
	servers := tctest.Servers(t, noNSID.Args["servers"])
	if len(servers) != 1 {
		t.Fatalf("expected one typed server for N16_NO_NSID_REVEALED, got %#v", noNSID.Args["servers"])
	}
	if servers[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected server payload for N16_NO_NSID_REVEALED: %#v", servers[0])
	}
}

// binaryNSID is the raw 16-byte NSID from a real dig capture of a server that
// returns opaque binary (e.g. Google Cloud DNS). Most bytes are not printable
// ASCII, so the old string(decoded) path lost them to U+FFFD on JSON marshal.
var binaryNSID = []byte{
	0xa7, 0x62, 0xa8, 0xce, 0x20, 0x22, 0xe8, 0xc1,
	0x01, 0xb7, 0xed, 0x73, 0xc2, 0x63, 0x0c, 0x51,
}

// binaryNSIDDigForm is dig's presentation of binaryNSID: space-separated hex
// bytes followed by the printable-ASCII rendering ('.' for non-printable).
const binaryNSIDDigForm = `a7 62 a8 ce 20 22 e8 c1 01 b7 ed 73 c2 63 0c 51 (".b.. ".....s.c.Q")`

func TestNSIDValue(t *testing.T) {
	cases := []struct {
		name   string
		raw    []byte
		want   string
		wantOK bool
	}{
		{"printable ascii label", []byte("gpdns-fra"), "gpdns-fra", true},
		{"printable utf8 label", []byte("café-1"), "café-1", true},
		{"trailing whitespace trimmed", []byte("ns1.example  \n"), "ns1.example", true},
		{"binary opaque", binaryNSID, binaryNSIDDigForm, true},
		{"single invalid utf8 byte", []byte{0xff}, `ff (".")`, true},
		{"embedded control char", []byte("ns1\x01"), `6e 73 31 01 ("ns1.")`, true},
		{"empty", []byte{}, "", false},
		{"whitespace only", []byte("   "), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := nsidValue(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if got != tc.want {
				t.Fatalf("value = %q, want %q", got, tc.want)
			}
			// The whole point of the fix: output is always valid UTF-8, so no
			// byte is silently replaced by U+FFFD when the run is marshaled.
			if !utf8.ValidString(got) {
				t.Fatalf("value %q is not valid UTF-8", got)
			}
		})
	}
}

// TestNameserver16BinaryNSID confirms an opaque binary NSID reaches the
// N16_HAS_NSID arg in dig's lossless hex+ASCII form rather than as mojibake.
func TestNameserver16BinaryNSID(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.16", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) == "SOA" {
			return soaPacketWithEdns("example", 0, 0, []dns.EDNS0{
				&dns.NSID{Nsid: hex.EncodeToString(binaryNSID)},
			})
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver16(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver16: %v", err)
	}

	var hasNSID *logger.Entry
	for _, item := range entries {
		if item != nil && item.Tag == "N16_HAS_NSID" {
			hasNSID = item
			break
		}
	}
	if hasNSID == nil {
		t.Fatalf("expected N16_HAS_NSID entry")
	}
	nsid, ok := hasNSID.Args["nsid"].(string)
	if !ok {
		t.Fatalf("nsid arg is not a string: %#v", hasNSID.Args["nsid"])
	}
	if nsid != binaryNSIDDigForm {
		t.Fatalf("nsid arg = %q, want %q", nsid, binaryNSIDDigForm)
	}
	if !utf8.ValidString(nsid) {
		t.Fatalf("nsid arg %q is not valid UTF-8 (would lose bytes on marshal)", nsid)
	}
}

// cookieServer16 is a 16-byte (32-hex) server cookie used to build 24-byte
// (RFC 9018 v1) well-formed full cookies in the nameserver17 tests.
const cookieServer16 = "aabbccddeeff00112233445566778899"

func cookieFromOpts(opts *ens.QueryOptions) string {
	if opts == nil || opts.EDNSDetails == nil {
		return ""
	}
	for _, o := range opts.EDNSDetails.Data {
		if c, ok := o.(*dns.COOKIE); ok {
			return c.Cookie
		}
	}
	return ""
}

func clientPortion(cookieHex string) string {
	if len(cookieHex) >= 16 {
		return cookieHex[:16]
	}
	return cookieHex
}

func soaPacketWithCookieRcode(owner string, rcode int, cookieHex string) packet.Packet {
	msg := soaMsg(owner)
	msg.UDPSize = 1232
	msg.Rcode = uint16(rcode)
	if cookieHex != "" {
		msg.Pseudo = append(msg.Pseudo, &dns.COOKIE{Cookie: cookieHex})
	}
	return packet.Packet{Msg: msg}
}

func TestNameserver17Supported(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		c := cookieFromOpts(q.Opts)
		if len(c) == 16 { // query 1: return a well-formed 24-byte full cookie
			return soaPacketWithCookieRcode("example", dns.RcodeSuccess, clientPortion(c)+cookieServer16)
		}
		return soaPacketWithCookieRcode("example", dns.RcodeSuccess, c) // query 2: accept it
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_COOKIE_SUPPORTED", "N17_COOKIE_ROUNDTRIP_OK")
	entry := tctest.RequireTag(t, entries, "N17_COOKIE_SUPPORTED")
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 1 || servers[0]["ns"] != "ns1.example" {
		t.Fatalf("expected typed server list for N17_COOKIE_SUPPORTED, got %#v", entry.Args["servers"])
	}
}

func TestNameserver17NoCookie(t *testing.T) {
	ctx := tctest.Context(t)

	calls := 0
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		calls++
		return soaPacket("example") // NOERROR, no COOKIE option
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_NO_COOKIE")
	tctest.RequireNoTag(t, entries, "N17_COOKIE_ROUNDTRIP_OK")
	if calls != 1 {
		t.Fatalf("expected exactly one query (no round-trip), got %d", calls)
	}
}

func TestNameserver17NonNoerrorQuery1(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeRefused
		return packet.Packet{Msg: msg}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	for _, tag := range []string{"N17_NO_COOKIE", "N17_COOKIE_SUPPORTED", "N17_COOKIE_MALFORMED", "N17_COOKIE_CLIENT_ONLY", "N17_NO_RESPONSE"} {
		tctest.RequireNoTag(t, entries, tag)
	}
}

func TestNameserver17ClientOnly(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		return soaPacketWithCookieRcode("example", dns.RcodeSuccess, clientPortion(cookieFromOpts(q.Opts)))
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_COOKIE_CLIENT_ONLY")
}

func TestNameserver17Malformed(t *testing.T) {
	t.Run("invalid length", func(t *testing.T) {
		ctx := tctest.Context(t)

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
			if strings.ToUpper(q.Type) != "SOA" {
				return packet.Packet{}
			}
			// 12-byte cookie: client (8) + 4-byte server tail = invalid length.
			return soaPacketWithCookieRcode("example", dns.RcodeSuccess, clientPortion(cookieFromOpts(q.Opts))+"aabbccdd")
		})
		tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
			return []ens.Nameserver{ns1}, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}
		entries, err := Nameserver17(ctx, &z)
		if err != nil {
			t.Fatalf("nameserver17: %v", err)
		}
		entry := tctest.RequireTag(t, entries, "N17_COOKIE_MALFORMED")
		if entry.Args["cookie_bytes"] != 12 {
			t.Fatalf("expected cookie_bytes=12, got %#v", entry.Args["cookie_bytes"])
		}
	})

	t.Run("wrong client echo", func(t *testing.T) {
		ctx := tctest.Context(t)

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
			if strings.ToUpper(q.Type) != "SOA" {
				return packet.Packet{}
			}
			// Valid length (24 B) but the client portion does not echo ours.
			return soaPacketWithCookieRcode("example", dns.RcodeSuccess, "ffffffffffffffff"+cookieServer16)
		})
		tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
			return []ens.Nameserver{ns1}, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}
		entries, err := Nameserver17(ctx, &z)
		if err != nil {
			t.Fatalf("nameserver17: %v", err)
		}
		tctest.RequireTags(t, entries, "N17_COOKIE_MALFORMED")
	})
}

func TestNameserver17SelfRejectAfterRetry(t *testing.T) {
	ctx := tctest.Context(t)

	calls := 0
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		c := cookieFromOpts(q.Opts)
		client := clientPortion(c)
		if len(c) == 16 { // query 1: well-formed cookie
			return soaPacketWithCookieRcode("example", dns.RcodeSuccess, client+cookieServer16)
		}
		// query 2 and the corroborating retry both reject, each time issuing a
		// fresh server cookie so the retry is a real exchange (distinct cache key).
		calls++
		fresh := fmt.Sprintf("%016x%016x", uint64(calls), uint64(calls))
		return soaPacketWithCookieRcode("example", dns.RcodeBadCookie, client+fresh)
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_COOKIE_SELF_REJECT")
	tctest.RequireNoTag(t, entries, "N17_COOKIE_ROUNDTRIP_OK")
	if calls != 2 {
		t.Fatalf("expected query 2 plus one corroborating retry, got %d round-trip queries", calls)
	}
}

func TestNameserver17RotationNotFlagged(t *testing.T) {
	ctx := tctest.Context(t)

	const freshA = "11111111111111112222222222222222"
	calls := 0
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		c := cookieFromOpts(q.Opts)
		client := clientPortion(c)
		if len(c) == 16 { // query 1
			return soaPacketWithCookieRcode("example", dns.RcodeSuccess, client+cookieServer16)
		}
		calls++
		if calls == 1 { // query 2: stale secret, BADCOOKIE with a fresh cookie
			return soaPacketWithCookieRcode("example", dns.RcodeBadCookie, client+freshA)
		}
		return soaPacketWithCookieRcode("example", dns.RcodeSuccess, client+freshA) // retry accepted
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_COOKIE_ROUNDTRIP_OK")
	tctest.RequireNoTag(t, entries, "N17_COOKIE_SELF_REJECT")
}

// TestNameserver17RequireServerCookie covers the strongest cookie posture: an
// enforcing server (e.g. BIND require-server-cookie) answers our client-only
// cookie with BADCOOKIE plus a fresh, well-formed Server Cookie, then accepts
// the full cookie on the round-trip. That must report N17_COOKIE_ENFORCED (not
// the plain N17_COOKIE_SUPPORTED) together with N17_COOKIE_ROUNDTRIP_OK.
func TestNameserver17RequireServerCookie(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		c := cookieFromOpts(q.Opts)
		if len(c) == 16 { // query 1: client-only cookie rejected with a fresh Server Cookie
			return soaPacketWithCookieRcode("example", dns.RcodeBadCookie, clientPortion(c)+cookieServer16)
		}
		return soaPacketWithCookieRcode("example", dns.RcodeSuccess, c) // query 2: accepts the full cookie
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_COOKIE_ENFORCED", "N17_COOKIE_ROUNDTRIP_OK")
	tctest.RequireNoTag(t, entries, "N17_COOKIE_SUPPORTED")
	entry := tctest.RequireTag(t, entries, "N17_COOKIE_ENFORCED")
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 1 || servers[0]["ns"] != "ns1.example" {
		t.Fatalf("expected typed server list for N17_COOKIE_ENFORCED, got %#v", entry.Args["servers"])
	}
}

// TestNameserver17BadCookieWithoutServerCookie pins the narrow carve-out: a
// BADCOOKIE reply that does NOT carry a well-formed Server Cookie (here only the
// Client Cookie is echoed) is not the enforcing signal and must stay a generic
// RCODE anomaly (graded by basic/N16) - no cookie verdict and no round-trip.
func TestNameserver17BadCookieWithoutServerCookie(t *testing.T) {
	ctx := tctest.Context(t)

	calls := 0
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		calls++
		return soaPacketWithCookieRcode("example", dns.RcodeBadCookie, clientPortion(cookieFromOpts(q.Opts)))
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	for _, tag := range []string{"N17_COOKIE_ENFORCED", "N17_COOKIE_SUPPORTED", "N17_COOKIE_CLIENT_ONLY", "N17_COOKIE_MALFORMED", "N17_NO_COOKIE", "N17_COOKIE_ROUNDTRIP_OK"} {
		tctest.RequireNoTag(t, entries, tag)
	}
	if calls != 1 {
		t.Fatalf("expected a single query 1 with no round-trip, got %d", calls)
	}
}

func TestNameserver17NoResponse(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		return packet.Packet{} // no response
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_NO_RESPONSE")
}

func TestNameserver17Truncated(t *testing.T) {
	ctx := tctest.Context(t)

	calls := 0
	sawTCP := false
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		calls++
		if q.Opts != nil && q.Opts.UseVC != nil && *q.Opts.UseVC {
			sawTCP = true
		}
		msg := new(dns.Msg)
		msg.Rcode = dns.RcodeSuccess
		msg.Truncated = true
		return packet.Packet{Msg: msg}
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	tctest.RequireTags(t, entries, "N17_NO_RESPONSE")
	if calls != 1 {
		t.Fatalf("expected a single probe with no follow-up, got %d", calls)
	}
	if sawTCP {
		t.Fatalf("truncated cookie probe must not fall back to TCP")
	}
}

func TestNameserver17OversizedCookieSafe(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		// 41-byte cookie (client + 33-byte server tail): exceeds the 40-byte max.
		return soaPacketWithCookieRcode("example", dns.RcodeSuccess, clientPortion(cookieFromOpts(q.Opts))+strings.Repeat("a", 66))
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "N17_COOKIE_MALFORMED")
	if entry.Args["cookie_bytes"] != 41 {
		t.Fatalf("expected cookie_bytes=41, got %#v", entry.Args["cookie_bytes"])
	}
}

func TestNameserver17UndersizedCookieSafe(t *testing.T) {
	ctx := tctest.Context(t)

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
		if strings.ToUpper(q.Type) != "SOA" {
			return packet.Packet{}
		}
		// 4-byte cookie (8 hex): shorter than a Client Cookie; must not panic.
		return soaPacketWithCookieRcode("example", dns.RcodeSuccess, "aabbccdd")
	})
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver17(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "N17_COOKIE_MALFORMED")
	if entry.Args["cookie_bytes"] != 4 {
		t.Fatalf("expected cookie_bytes=4, got %#v", entry.Args["cookie_bytes"])
	}
}

func TestNameserver17ClientCookiePerServer(t *testing.T) {
	ctx := tctest.Context(t)

	var mu sync.Mutex
	seen := map[string][]string{}
	handler := func(server string) tctest.Handler {
		return func(q tctest.Query) packet.Packet {
			if strings.ToUpper(q.Type) != "SOA" {
				return packet.Packet{}
			}
			c := cookieFromOpts(q.Opts)
			mu.Lock()
			seen[server] = append(seen[server], c)
			mu.Unlock()
			if len(c) == 16 { // query 1: issue a full cookie so query 2 runs
				return soaPacketWithCookieRcode("example", dns.RcodeSuccess, c+cookieServer16)
			}
			return soaPacketWithCookieRcode("example", dns.RcodeSuccess, c)
		}
	}
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", handler("ns1"))
	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.18", handler("ns2"))
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return []ens.Nameserver{ns1, ns2}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	if _, err := Nameserver17(ctx, &z); err != nil {
		t.Fatalf("nameserver17: %v", err)
	}
	clients := map[string]string{}
	for _, server := range []string{"ns1", "ns2"} {
		cookies := seen[server]
		if len(cookies) != 2 {
			t.Fatalf("%s: expected query 1 and query 2, got %q", server, cookies)
		}
		if len(cookies[0]) != 16 {
			t.Fatalf("%s: expected an 8-byte (16-hex) Client Cookie, got %q", server, cookies[0])
		}
		if cookies[1] != cookies[0]+cookieServer16 {
			t.Fatalf("%s: query 2 cookie = %q, want %q", server, cookies[1], cookies[0]+cookieServer16)
		}
		clients[server] = cookies[0]
	}
	if clients["ns1"] == clients["ns2"] {
		t.Fatalf("expected a different Client Cookie per server, both got %q", clients["ns1"])
	}
}

// A run seed fixes the Client Cookie per server; a change here invalidates saved captures.
func TestNewClientCookieSeeded(t *testing.T) {
	ctx := util.WithSeed(tctest.Context(t), 7)
	got := map[string]string{}
	for _, server := range []string{"ns1.example/192.0.2.17", "ns2.example/192.0.2.18"} {
		c, err := newClientCookie(ctx, server)
		if err != nil {
			t.Fatalf("%s: %v", server, err)
		}
		got[server] = c
	}
	want := map[string]string{"ns1.example/192.0.2.17": "f52a91d9ebc7afb4", "ns2.example/192.0.2.18": "eec5a276732d1699"}
	if !maps.Equal(got, want) {
		t.Fatalf("cookies = %v, want %v", got, want)
	}
}

func TestNameserver17BadCookieRoundTripWithoutFreshCookie(t *testing.T) {
	cases := []struct {
		name  string
		reply func(client string) string
	}{
		{"client echo only", func(client string) string { return client }},
		{"no cookie", func(string) string { return "" }},
		{"wrong echo", func(string) string { return "ffffffffffffffff" + cookieServer16 }},
		{"malformed 12B", func(client string) string { return client + "aabbccdd" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)

			var queries []string
			ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.17", func(q tctest.Query) packet.Packet {
				if strings.ToUpper(q.Type) != "SOA" {
					return packet.Packet{}
				}
				c := cookieFromOpts(q.Opts)
				queries = append(queries, c)
				if len(c) == 16 { // query 1: well-formed full cookie
					return soaPacketWithCookieRcode("example", dns.RcodeSuccess, c+cookieServer16)
				}
				return soaPacketWithCookieRcode("example", dns.RcodeBadCookie, tc.reply(clientPortion(c)))
			})
			tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
				return []ens.Nameserver{ns1}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := Nameserver17(ctx, &z)
			if err != nil {
				t.Fatalf("nameserver17: %v", err)
			}
			tctest.RequireTags(t, entries, "N17_COOKIE_SUPPORTED", "N17_COOKIE_SELF_REJECT")
			tctest.RequireNoTag(t, entries, "N17_COOKIE_ROUNDTRIP_OK")
			if len(queries) != 2 {
				t.Fatalf("expected query 1 and query 2 with no retry, got %q", queries)
			}
		})
	}
}

func TestValidCookieLen(t *testing.T) {
	cases := []struct {
		n    int
		want bool
	}{
		{4, false}, {8, true}, {12, false}, {15, false}, {16, true}, {24, true}, {40, true}, {41, false},
	}
	for _, tc := range cases {
		if got := validCookieLen(tc.n); got != tc.want {
			t.Errorf("validCookieLen(%d) = %v, want %v", tc.n, got, tc.want)
		}
	}
}

func TestClassifyCookie(t *testing.T) {
	const client = "0011223344556677" // 8-byte Client Cookie

	mk := func(cookieHex string) packet.Packet {
		msg := new(dns.Msg)
		if cookieHex != "" {
			msg.Pseudo = []dns.RR{&dns.COOKIE{Cookie: cookieHex}}
		}
		return packet.Packet{Msg: msg}
	}

	cases := []struct {
		name      string
		cookie    string
		wantTag   string
		wantBytes int
	}{
		{"no cookie", "", "N17_NO_COOKIE", 0},
		{"client only", client, "N17_COOKIE_CLIENT_ONLY", 8},
		{"undersized 4B", "aabbccdd", "N17_COOKIE_MALFORMED", 4},
		{"malformed 12B", client + "aabbccdd", "N17_COOKIE_MALFORMED", 12},
		{"supported 16B", client + "aabbccddeeff0011", "N17_COOKIE_SUPPORTED", 16},
		{"supported 24B", client + cookieServer16, "N17_COOKIE_SUPPORTED", 24},
		{"supported 40B", client + strings.Repeat("a", 64), "N17_COOKIE_SUPPORTED", 40},
		{"oversized 41B", client + strings.Repeat("a", 66), "N17_COOKIE_MALFORMED", 41},
		{"wrong echo", "ffffffffffffffff" + cookieServer16, "N17_COOKIE_MALFORMED", 24},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tag, full, n := classifyCookie(mk(tc.cookie), client)
			if tag != tc.wantTag {
				t.Fatalf("tag = %q, want %q", tag, tc.wantTag)
			}
			if n != tc.wantBytes {
				t.Fatalf("cookie bytes = %d, want %d", n, tc.wantBytes)
			}
			if tc.wantTag == "N17_COOKIE_SUPPORTED" && full != tc.cookie {
				t.Fatalf("full cookie = %q, want %q", full, tc.cookie)
			}
		})
	}
}

// ns18Server builds a fake nameserver whose SOA reply carries the given rcode and EDE options.
func ns18Server(t *testing.T, ctx context.Context, name, ip string, rcode uint16, edes ...*dns.EDE) ens.Nameserver {
	t.Helper()
	return tctest.NS(t, ctx, name, ip, func(q tctest.Query) packet.Packet {
		if !strings.EqualFold(q.Type, "SOA") {
			return packet.Packet{}
		}
		msg := new(dns.Msg)
		msg.Rcode = rcode
		if rcode == dns.RcodeSuccess {
			msg.Authoritative = true
			msg.Answer = []dns.RR{soaRecord(name)}
		}
		for _, ede := range edes {
			msg.Pseudo = append(msg.Pseudo, ede)
		}
		return packet.Packet{Msg: msg}
	})
}

// runNameserver18 stubs the authoritative set and runs the testcase against zone "example".
func runNameserver18(t *testing.T, ctx context.Context, servers ...ens.Nameserver) []*logger.Entry {
	t.Helper()
	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]ens.Nameserver, error) {
		return servers, nil
	})
	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Nameserver18(ctx, &z)
	if err != nil {
		t.Fatalf("nameserver18: %v", err)
	}
	return entries
}

func TestNameserver18NoEDE(t *testing.T) {
	ctx := tctest.Context(t)
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess))
	tctest.RequireTags(t, entries, "N18_NO_EXTENDED_ERROR")
}

func TestNameserver18ServerError(t *testing.T) {
	ctx := tctest.Context(t)
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess, &dns.EDE{InfoCode: 20, ExtraText: "lame"}))
	e := tctest.RequireTag(t, entries, "N18_SERVER_ERROR_REPORTED")
	if e.Args["info_code"] != 20 {
		t.Fatalf("info_code = %v, want 20", e.Args["info_code"])
	}
	if e.Args["info_name"] != "Not Authoritative" {
		t.Fatalf("info_name = %v, want \"Not Authoritative\"", e.Args["info_name"])
	}
	if e.Args["extra_text"] != "lame" {
		t.Fatalf("extra_text = %v, want \"lame\"", e.Args["extra_text"])
	}
	servers := tctest.Servers(t, e.Args["servers"])
	if len(servers) != 1 || servers[0]["ns"] != "ns1.example" || servers[0]["address"] != "192.0.2.1" {
		t.Fatalf("servers = %#v", e.Args["servers"])
	}
}

func TestNameserver18ResolverRoleConfusion(t *testing.T) {
	ctx := tctest.Context(t)
	// Stale Answer (3) is a resolver/cache code, observable at DO=0.
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess, &dns.EDE{InfoCode: 3}))
	tctest.RequireTags(t, entries, "N18_RESOLVER_BEHAVIOR_REPORTED")
}

func TestNameserver18Filtered(t *testing.T) {
	ctx := tctest.Context(t)
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess, &dns.EDE{InfoCode: 15}))
	tctest.RequireTags(t, entries, "N18_FILTERED_RESPONSE")
}

func TestNameserver18BenignAnnotation(t *testing.T) {
	ctx := tctest.Context(t)
	// Not Ready (14) is a named, benign/transient annotation.
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess, &dns.EDE{InfoCode: 14}))
	e := tctest.RequireTag(t, entries, "N18_EXTENDED_ERROR_REPORTED")
	if e.Args["info_name"] != "Not Ready" {
		t.Fatalf("info_name = %v, want \"Not Ready\"", e.Args["info_name"])
	}
}

func TestNameserver18UnnamedCode(t *testing.T) {
	ctx := tctest.Context(t)
	// 49152 is private-use: permanently unnamed in any IANA-tracking library, so this
	// proves the "code N" fallback regardless of the dns library version.
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess, &dns.EDE{InfoCode: 49152}))
	e := tctest.RequireTag(t, entries, "N18_EXTENDED_ERROR_REPORTED")
	if e.Args["info_name"] != "code 49152" {
		t.Fatalf("info_name = %v, want \"code 49152\"", e.Args["info_name"])
	}
}

func TestNameserver18MultipleEDE(t *testing.T) {
	ctx := tctest.Context(t)
	// One response carrying two EDE options of different classes -> two findings.
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess,
		&dns.EDE{InfoCode: 20}, &dns.EDE{InfoCode: 15}))
	if !tctest.Has(entries, "N18_SERVER_ERROR_REPORTED") || !tctest.Has(entries, "N18_FILTERED_RESPONSE") {
		t.Fatalf("expected both server-error and filtered tags, got %v", tctest.Tags(entries))
	}
}

func TestNameserver18MultipleServersSameCode(t *testing.T) {
	ctx := tctest.Context(t)
	s1 := ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess, &dns.EDE{InfoCode: 20, ExtraText: "x"})
	s2 := ns18Server(t, ctx, "ns2.example", "192.0.2.2", dns.RcodeSuccess, &dns.EDE{InfoCode: 20, ExtraText: "x"})
	entries := runNameserver18(t, ctx, s1, s2)
	tctest.RequireCount(t, entries, "N18_SERVER_ERROR_REPORTED", 1)
	e := tctest.RequireTag(t, entries, "N18_SERVER_ERROR_REPORTED")
	servers := tctest.Servers(t, e.Args["servers"])
	if len(servers) != 2 {
		t.Fatalf("expected both servers listed, got %#v", e.Args["servers"])
	}
}

func TestNameserver18NonNoerrorWithEDE(t *testing.T) {
	ctx := tctest.Context(t)
	// EDE rides on REFUSED; it is captured, and the clean tag must NOT appear.
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeRefused, &dns.EDE{InfoCode: 18}))
	tctest.RequireTags(t, entries, "N18_SERVER_ERROR_REPORTED")
	tctest.RequireNoTag(t, entries, "N18_NO_EXTENDED_ERROR")
}

func TestNameserver18NonNoerrorNoEDE(t *testing.T) {
	ctx := tctest.Context(t)
	// REFUSED without EDE is left to other testcases: no clean tag, no observed-EDE tag.
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeRefused))
	for _, tag := range []string{"N18_NO_EXTENDED_ERROR", "N18_SERVER_ERROR_REPORTED", "N18_EXTENDED_ERROR_REPORTED", "N18_FILTERED_RESPONSE", "N18_RESOLVER_BEHAVIOR_REPORTED"} {
		tctest.RequireNoTag(t, entries, tag)
	}
}

func TestNameserver18NoResponse(t *testing.T) {
	ctx := tctest.Context(t)
	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.1", func(q tctest.Query) packet.Packet {
		return packet.Packet{}
	})
	entries := runNameserver18(t, ctx, ns1)
	tctest.RequireTags(t, entries, "N18_NO_RESPONSE")
}

func TestNameserver18ExtraTextSanitized(t *testing.T) {
	ctx := tctest.Context(t)
	// Invalid UTF-8 bytes, an over-length payload, and a trailing NUL.
	raw := "start" + string([]byte{0xff, 0xfe}) + strings.Repeat("a", 300) + "\x00"
	entries := runNameserver18(t, ctx, ns18Server(t, ctx, "ns1.example", "192.0.2.1", dns.RcodeSuccess, &dns.EDE{InfoCode: 20, ExtraText: raw}))
	e := tctest.RequireTag(t, entries, "N18_SERVER_ERROR_REPORTED")
	text, ok := e.Args["extra_text"].(string)
	if !ok {
		t.Fatalf("extra_text not a string: %#v", e.Args["extra_text"])
	}
	if !utf8.ValidString(text) {
		t.Fatalf("extra_text is not valid UTF-8: %q", text)
	}
	if strings.ContainsRune(text, 0) {
		t.Fatalf("extra_text still contains NUL: %q", text)
	}
	if !strings.HasSuffix(text, "...") {
		t.Fatalf("over-length extra_text should be marked truncated, got %q", text)
	}
	if len(text) > 259 { // 256-byte cap + "..."
		t.Fatalf("extra_text not capped: len=%d", len(text))
	}
}

func TestEdeTagForCode(t *testing.T) {
	cases := []struct {
		code uint16
		want string
	}{
		{18, "N18_SERVER_ERROR_REPORTED"},
		{20, "N18_SERVER_ERROR_REPORTED"},
		{21, "N18_SERVER_ERROR_REPORTED"},
		{4, "N18_FILTERED_RESPONSE"},
		{15, "N18_FILTERED_RESPONSE"},
		{16, "N18_FILTERED_RESPONSE"},
		{17, "N18_FILTERED_RESPONSE"},
		{3, "N18_RESOLVER_BEHAVIOR_REPORTED"},
		{6, "N18_RESOLVER_BEHAVIOR_REPORTED"},
		{33, "N18_RESOLVER_BEHAVIOR_REPORTED"}, // Negative Trust Anchor (RFC 7646)
		{0, "N18_EXTENDED_ERROR_REPORTED"},
		{14, "N18_EXTENDED_ERROR_REPORTED"},
		{30, "N18_EXTENDED_ERROR_REPORTED"},
		{31, "N18_EXTENDED_ERROR_REPORTED"},    // Rate Limited (benign)
		{32, "N18_EXTENDED_ERROR_REPORTED"},    // Over Quota (benign)
		{34, "N18_EXTENDED_ERROR_REPORTED"},    // unassigned
		{49152, "N18_EXTENDED_ERROR_REPORTED"}, // private-use
	}
	for _, tc := range cases {
		if got := edeTagForCode(tc.code); got != tc.want {
			t.Errorf("edeTagForCode(%d) = %q, want %q", tc.code, got, tc.want)
		}
	}
}

func TestEscapeUnprintable(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"BIND 9.18.1", "BIND 9.18.1"}, // plain ASCII unchanged
		{"a b", "a b"},                 // space preserved
		{`a\b`, `a\\b`},                // backslash doubled
		{"a\tb", `a\009b`},             // TAB escaped
		{"a\nb", `a\010b`},             // LF escaped
		{"\x7f", `\127`},               // DEL escaped
		{"\xff", `\255`},               // high byte escaped
		{"\xc3\x28", `\195(`},          // invalid UTF-8 escaped per byte
	}
	for _, tc := range cases {
		if got := escapeUnprintable(tc.in); got != tc.want {
			t.Errorf("escapeUnprintable(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
