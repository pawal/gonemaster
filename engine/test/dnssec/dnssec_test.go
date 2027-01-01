package dnssec

import (
	"bytes"
	"context"
	"crypto"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/badkeys"
	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/dnssecchain"
	"codeberg.org/pawal/gonemaster/engine/dnssecutil"
	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/internal/ianatest"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/nsdiscovery"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/test/internal/tctest"
	"codeberg.org/pawal/gonemaster/engine/util"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

func TestDNSSEC01DigestMatrix(t *testing.T) {
	cases := []struct {
		name    string
		ip      string
		keytag  uint16
		algo    uint8
		digest  uint8
		wantTag string
	}{
		{name: "AlgoOK", ip: "192.0.2.1", keytag: 12345, algo: 8, digest: 2, wantTag: "DS01_DS_ALGO_OK"},
		// digest 5 = GOST R 34.11-2012 (RFC 9558)
		{name: "DigestGOST12", ip: "192.0.2.31", keytag: 12345, algo: 8, digest: 5, wantTag: "DS01_DS_ALGO_OK"},
		// digest 6 = SM3 (RFC 9563)
		{name: "DigestSM3", ip: "192.0.2.32", keytag: 12345, algo: 8, digest: 6, wantTag: "DS01_DS_ALGO_OK"},
		{name: "Algo2Missing", ip: "192.0.2.10", keytag: 54321, algo: 8, digest: 1, wantTag: "DS01_DS_ALGO_2_MISSING"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)

			tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
				return nil, nil
			})
			tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool {
				return false
			})

			ns := tctest.NS(t, ctx, "ns1.example", tc.ip, func(q tctest.Query) packet.Packet {
				if q.Type != "DS" {
					return packet.Packet{}
				}
				return dsPacket(q.Name, tc.keytag, tc.algo, tc.digest)
			})

			tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC01(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec01: %v", err)
			}
			tctest.RequireTags(t, entries, tc.wantTag)
		})
	}
}

func TestDNSSEC01UndelegatedDSOnlyUsesFakeDS(t *testing.T) {
	ctx := tctest.Context(t)

	r := tctest.Recursor(t, map[string]map[string][]string{
		".":       {"ns1.root": {"192.0.2.1"}},
		"example": {"ns-child.example": {"192.0.2.53"}},
	})

	parent, err := zone.NewWithRecursor(".", r)
	if err != nil {
		t.Fatalf("new parent zone: %v", err)
	}
	child, err := zone.NewWithRecursor("example", r)
	if err != nil {
		t.Fatalf("new child zone: %v", err)
	}

	parentNS, err := nameserver.NewWithContext(ctx, "ns1.root", "192.0.2.1", r.Client())
	if err != nil {
		t.Fatalf("new parent nameserver: %v", err)
	}
	if err := parentNS.AddFakeDS("example", []nameserver.DSData{
		{
			KeyTag:     12345,
			Algorithm:  13,
			DigestType: 2,
			Digest:     "ABCD",
		},
	}); err != nil {
		t.Fatalf("add fake DS: %v", err)
	}

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return &parent, nil
	})
	tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool {
		return true
	})

	entries, err := DNSSEC01(ctx, &child)
	if err != nil {
		t.Fatalf("dnssec01: %v", err)
	}
	tctest.RequireTags(t, entries, "DS01_DS_ALGO_OK")
	tctest.RequireNoTag(t, entries, "DS01_UNDEL_N_NO_UNDEL_DS")

	foundFakeSource := false
	for _, entry := range entries {
		if entry == nil || entry.Tag != "DS01_DS_ALGO_OK" {
			continue
		}
		servers := tctest.Servers(t, entry.Args["servers"])
		if len(servers) != 1 {
			continue
		}
		if _, ok := entry.Args["ns_list"]; ok {
			t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
		}
		if servers[0]["ns"] == "-" {
			foundFakeSource = true
			break
		}
	}
	if !foundFakeSource {
		t.Fatalf("expected DS01_DS_ALGO_OK to be sourced from undelegated fake DS (servers[0].ns='-')")
	}
}

func TestDNSSEC01TagForKeyAlgorithmTable(t *testing.T) {
	// Covers every range boundary of the classification. Agreement with
	// dnssec05TagForAlgorithm is a separate invariant, checked over the whole
	// algorithm domain by TestDNSSEC01TagMirrorsDNSSEC05.
	cases := []struct {
		algo uint8
		want string
	}{
		{0, "DS01_KEY_ALGO_NOT_ZONE_SIGN"},
		{1, "DS01_KEY_ALGO_DEPRECATED"},
		{2, "DS01_KEY_ALGO_NOT_ZONE_SIGN"},
		{3, "DS01_KEY_ALGO_DEPRECATED"},
		{4, "DS01_KEY_ALGO_RESERVED"},
		{5, "DS01_KEY_ALGO_DEPRECATED"},
		{6, "DS01_KEY_ALGO_DEPRECATED"},
		{7, "DS01_KEY_ALGO_DEPRECATED"},
		{8, "DS01_KEY_ALGO_OK"},
		{10, "DS01_KEY_ALGO_NOT_RECOMMENDED"},
		{12, "DS01_KEY_ALGO_DEPRECATED"},
		{13, "DS01_KEY_ALGO_OK"},
		{16, "DS01_KEY_ALGO_OK"},
		{17, "DS01_KEY_ALGO_OK"},
		{18, "DS01_KEY_ALGO_OK"},
		{19, "DS01_KEY_ALGO_OK"},
		{20, "DS01_KEY_ALGO_UNASSIGNED"},
		{22, "DS01_KEY_ALGO_UNASSIGNED"},
		{23, "DS01_KEY_ALGO_OK"},
		{24, "DS01_KEY_ALGO_UNASSIGNED"},
		{122, "DS01_KEY_ALGO_UNASSIGNED"},
		{123, "DS01_KEY_ALGO_RESERVED"},
		{251, "DS01_KEY_ALGO_RESERVED"},
		{252, "DS01_KEY_ALGO_NOT_ZONE_SIGN"},
		{253, "DS01_KEY_ALGO_PRIVATE"},
		{254, "DS01_KEY_ALGO_PRIVATE"},
		{255, "DS01_KEY_ALGO_RESERVED"},
	}
	for _, tc := range cases {
		if got := dnssec01TagForKeyAlgorithm(tc.algo); got != tc.want {
			t.Errorf("algo %d: got %s, want %s", tc.algo, got, tc.want)
		}
	}
}

func TestDNSSEC01TagMirrorsDNSSEC05(t *testing.T) {
	// DS01 and DS05 classify the same algorithm numbers, so their tags must
	// never disagree. Unlike the boundary table above this walks the whole
	// uint8 domain, so a fork that drifts on an untabulated number is caught.
	for i := range 256 {
		algo := uint8(i)
		ds05 := dnssec05TagForAlgorithm(algo)
		// TrimPrefix silently returns the string unchanged when the prefix is
		// absent, which would hand DS01 a malformed tag rather than fail.
		if !strings.HasPrefix(ds05, "DS05_ALGO_") {
			t.Errorf("algo %d: DS05 tag %s lacks the DS05_ALGO_ prefix", algo, ds05)
			continue
		}
		want := "DS01_KEY_ALGO_" + strings.TrimPrefix(ds05, "DS05_ALGO_")
		if got := dnssec01TagForKeyAlgorithm(algo); got != want {
			t.Errorf("algo %d: DS01 class %s diverges from DS05 class %s", algo, got, ds05)
		}
	}
}

// The registry signing column decides the deprecated and not-recommended classes.
func TestDNSSEC05TagFollowsSigningPolicy(t *testing.T) {
	for i := range 256 {
		algo := uint8(i)
		got := dnssec05TagForAlgorithm(algo)
		switch {
		case dnssecutil.AlgorithmSigningProhibited(algo):
			if got != "DS05_ALGO_DEPRECATED" {
				t.Errorf("algo %d: got %s, want DS05_ALGO_DEPRECATED", algo, got)
			}
		case dnssecutil.AlgorithmSigningNotRecommended(algo):
			if got != "DS05_ALGO_NOT_RECOMMENDED" {
				t.Errorf("algo %d: got %s, want DS05_ALGO_NOT_RECOMMENDED", algo, got)
			}
		default:
			if got == "DS05_ALGO_DEPRECATED" || got == "DS05_ALGO_NOT_RECOMMENDED" {
				t.Errorf("algo %d: got %s without a registry recommendation", algo, got)
			}
		}
	}
}

// Every algorithm number gets the class and mnemonic of its row in the registry snapshot.
func TestDNSSEC05TagFollowsRegistry(t *testing.T) {
	for _, row := range ianatest.Algorithms(t) {
		want, mnemonic := "DS05_ALGO_OK", row.Mnemonic
		switch {
		case row.Description == "Unassigned":
			want, mnemonic = "DS05_ALGO_UNASSIGNED", "UNASSIGNED"
		case row.Description == "Reserved":
			want, mnemonic = "DS05_ALGO_RESERVED", "RESERVED"
		case row.Signing == "MUST NOT":
			want = "DS05_ALGO_DEPRECATED"
		case row.Signing == "NOT RECOMMENDED":
			want = "DS05_ALGO_NOT_RECOMMENDED"
		case row.ZoneSigning == "N":
			want = "DS05_ALGO_NOT_ZONE_SIGN"
		case strings.HasPrefix(row.Description, "private algorithm"):
			want = "DS05_ALGO_PRIVATE"
		}
		for n := int(row.First); n <= int(row.Last); n++ {
			algo := uint8(n)
			if got := dnssec05TagForAlgorithm(algo); got != want {
				t.Errorf("algo %d (%s): got %s, want %s", algo, row.Description, got, want)
			}
			if got := algoPropertyFor(algo).mnemonic; got != mnemonic {
				t.Errorf("algo %d: mnemonic %s, want %s", algo, got, mnemonic)
			}
		}
	}
}

// Every digest type gets the class of its row in the registry snapshot.
func TestDNSSEC01TagForDigestFollowsRegistry(t *testing.T) {
	for _, row := range ianatest.Digests(t) {
		want := "DS01_DS_ALGO_OK"
		switch {
		case row.First == 0:
			want = "DS01_DS_ALGO_NOT_DS"
		case row.Description == "Unassigned":
			want = "DS01_DS_ALGO_UNASSIGNED"
		case row.Description == "Reserved":
			want = "DS01_DS_ALGO_RESERVED"
		case row.Description == "Reserved for Private Use":
			want = "DS01_DS_ALGO_PRIVATE"
		case row.Delegation == "MUST NOT":
			want = "DS01_DS_ALGO_DEPRECATED"
		}
		for n := int(row.First); n <= int(row.Last); n++ {
			if got := dnssec01TagForDigest(uint8(n)); got != want {
				t.Errorf("digest %d (%s): got %s, want %s", n, row.Description, got, want)
			}
		}
	}
}

func TestDNSSEC01TagForDigestTable(t *testing.T) {
	cases := []struct {
		digest uint8
		want   string
	}{
		{0, "DS01_DS_ALGO_NOT_DS"},
		{1, "DS01_DS_ALGO_DEPRECATED"},
		{2, "DS01_DS_ALGO_OK"},
		{3, "DS01_DS_ALGO_DEPRECATED"},
		{4, "DS01_DS_ALGO_OK"},
		{5, "DS01_DS_ALGO_OK"},
		{6, "DS01_DS_ALGO_OK"},
		{7, "DS01_DS_ALGO_UNASSIGNED"},
		{127, "DS01_DS_ALGO_UNASSIGNED"},
		{128, "DS01_DS_ALGO_RESERVED"},
		{252, "DS01_DS_ALGO_RESERVED"},
		{253, "DS01_DS_ALGO_PRIVATE"},
		{254, "DS01_DS_ALGO_PRIVATE"},
		{255, "DS01_DS_ALGO_UNASSIGNED"},
	}
	for _, tc := range cases {
		if got := dnssec01TagForDigest(tc.digest); got != tc.want {
			t.Errorf("digest %d: got %s, want %s", tc.digest, got, tc.want)
		}
	}
	// Digest 0 has its own tag, so the delegation column decides every other deprecated class.
	for i := 1; i < 256; i++ {
		digest := uint8(i)
		got := dnssec01TagForDigest(digest)
		if dnssecutil.DigestSigningProhibited(digest) != (got == "DS01_DS_ALGO_DEPRECATED") {
			t.Errorf("digest %d: got %s, disagrees with the delegation policy", digest, got)
		}
	}
}

func TestDNSSEC01KeyAlgoPrivate(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})
	tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool {
		return false
	})

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.33", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		// DS algorithm field 253 (private use), digest algorithm 2 (acceptable).
		return dsPacket(q.Name, 12345, 253, 2)
	})

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC01(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec01: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "DS01_KEY_ALGO_PRIVATE")
	if entry.Args["ds_key_algo_num"] != uint8(253) {
		t.Fatalf("expected ds_key_algo_num 253, got %#v", entry.Args["ds_key_algo_num"])
	}
	if entry.Args["keytag"] != uint16(12345) {
		t.Fatalf("expected keytag 12345, got %#v", entry.Args["keytag"])
	}
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) == 0 {
		t.Fatalf("expected emitting servers list, got %#v", entry.Args["servers"])
	}
}

func TestDNSSEC01KeyAlgoOK(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})
	tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool {
		return false
	})

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.34", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		return dsPacket(q.Name, 12345, 13, 2)
	})

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC01(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec01: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "DS01_KEY_ALGO_OK")
	if entry.Args["ds_key_algo_num"] != uint8(13) {
		t.Fatalf("expected ds_key_algo_num 13, got %#v", entry.Args["ds_key_algo_num"])
	}
	// The digest classification must be unaffected by the new tags.
	tctest.RequireTags(t, entries, "DS01_DS_ALGO_OK")
}

func TestDNSSEC01DSOwnerCase(t *testing.T) {
	for _, owner := range []string{"example", "EXAMPLE", "ExAmPlE"} {
		t.Run(owner, func(t *testing.T) {
			ctx := tctest.Context(t)

			tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
				return nil, nil
			})
			tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool {
				return false
			})

			ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.35", func(q tctest.Query) packet.Packet {
				if q.Type != "DS" {
					return packet.Packet{}
				}
				return dsPacketFromDS(q.Name, tctest.DSRR(owner, 12345, 13, 2, "DEADBEEF"))
			})

			tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC01(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec01: %v", err)
			}
			tctest.RequireTags(t, entries, "DS01_DS_ALGO_OK", "DS01_KEY_ALGO_OK")
			tctest.RequireNoTag(t, entries, "DS01_PARENT_ZONE_NO_DS", "DS01_PARENT_SERVER_NO_DS")
		})
	}
}

func TestDNSSEC01KeyAlgoUndelegated(t *testing.T) {
	ctx := tctest.Context(t)

	r := tctest.Recursor(t, map[string]map[string][]string{
		".":       {"ns1.root": {"192.0.2.1"}},
		"example": {"ns-child.example": {"192.0.2.53"}},
	})

	parent, err := zone.NewWithRecursor(".", r)
	if err != nil {
		t.Fatalf("new parent zone: %v", err)
	}
	child, err := zone.NewWithRecursor("example", r)
	if err != nil {
		t.Fatalf("new child zone: %v", err)
	}

	parentNS, err := nameserver.NewWithContext(ctx, "ns1.root", "192.0.2.1", r.Client())
	if err != nil {
		t.Fatalf("new parent nameserver: %v", err)
	}
	if err := parentNS.AddFakeDS("example", []nameserver.DSData{
		{
			KeyTag:     12345,
			Algorithm:  253,
			DigestType: 2,
			Digest:     "ABCD",
		},
	}); err != nil {
		t.Fatalf("add fake DS: %v", err)
	}

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return &parent, nil
	})
	tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool {
		return true
	})

	entries, err := DNSSEC01(ctx, &child)
	if err != nil {
		t.Fatalf("dnssec01: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "DS01_KEY_ALGO_PRIVATE")
	servers := tctest.Servers(t, entry.Args["servers"])
	if len(servers) != 1 {
		t.Fatalf("expected one server for undelegated fake DS, got %#v", entry.Args["servers"])
	}
	if servers[0]["ns"] != "-" {
		t.Fatalf("expected undelegated fake DS source (servers[0].ns='-'), got %#v", servers[0])
	}
}

// runDS01 runs DNSSEC01 for the zone against the parent servers, without undelegated DS records.
func runDS01(t *testing.T, zoneName string, undelegated bool, servers ...tagServer) []*logger.Entry {
	t.Helper()
	ctx := tctest.Context(t)
	var nss []nameserver.Nameserver
	for _, s := range servers {
		nss = append(nss, s.nameserver(t, ctx))
	}
	tctest.Stub(t, &parentNameservers, func(context.Context, *zone.Zone) ([]nameserver.Nameserver, error) { return nss, nil })
	tctest.Stub(t, &zoneParent, func(context.Context, *zone.Zone) (*zone.Zone, error) { return nil, nil })
	tctest.Stub(t, &hasFakeAddresses, func(*zone.Zone) bool { return undelegated })
	z := zone.Zone{Name: dnsname.New(zoneName)}
	entries, err := DNSSEC01(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec01: %v", err)
	}
	return entries
}

// ds01Server returns parent server n with the given response to the DS query.
func ds01Server(n int, ds packet.Packet) tagServer {
	return tagServer{fmt.Sprintf("ns%d", n), fmt.Sprintf("192.0.2.%d", n), map[string]packet.Packet{"DS": ds}}
}

func TestDNSSEC01Findings(t *testing.T) {
	respond := func(opts ...tctest.MsgOpt) packet.Packet { return secureResponse("example", dns.TypeDS, opts...) }
	ds := func(keytag uint16, algo uint8, digest uint8) dns.RR {
		return tctest.DSRR("example", keytag, algo, digest, "DEADBEEF")
	}
	good := respond(tctest.Answers(ds(1, 13, 2)))
	noDS := respond(tctest.Authority(soaRecord("test")))
	noDO := tctest.Response(tctest.Question("example", dns.TypeDS), tctest.Answers(ds(1, 13, 2)))
	digest := func(tag string, num int, descr string, keytag int, servers string) string {
		return fmt.Sprintf("DS01_DS_ALGO_%s ds_algo_descr=%s ds_algo_num=%d keytag=%d %s", tag, descr, num, keytag, servers)
	}
	key := func(tag string, num int, descr string, keytag int, servers string) string {
		return fmt.Sprintf("DS01_KEY_ALGO_%s ds_key_algo_descr=%s ds_key_algo_num=%d keytag=%d %s", tag, descr, num, keytag, servers)
	}
	const p256 = "ECDSA Curve P-256 with SHA-256"
	goodFrom := func(servers string) []string {
		return []string{digest("OK", 2, "SHA-256", 1, servers), key("OK", 13, p256, 1, servers)}
	}

	cases := []struct {
		name    string
		servers []tagServer
		want    []string
	}{
		{"recommended DS on two servers", []tagServer{ds01Server(1, good), ds01Server(2, good)}, goodFrom("[ns1 ns2]")},
		{"one digest type of each class", []tagServer{ds01Server(1, respond(tctest.Answers(
			ds(1, 13, 0), ds(2, 13, 1), ds(3, 13, 7), ds(4, 13, 128), ds(5, 13, 253))))}, []string{
			digest("NOT_DS", 0, "Reserved", 1, "[ns1]"), digest("DEPRECATED", 1, "SHA-1", 2, "[ns1]"),
			digest("UNASSIGNED", 7, "Unassigned", 3, "[ns1]"), digest("RESERVED", 128, "Reserved", 4, "[ns1]"),
			digest("PRIVATE", 253, "Reserved for Private Use", 5, "[ns1]"),
			key("OK", 13, p256, 1, "[ns1]"), key("OK", 13, p256, 2, "[ns1]"), key("OK", 13, p256, 3, "[ns1]"),
			key("OK", 13, p256, 4, "[ns1]"), key("OK", 13, p256, 5, "[ns1]"),
			"DS01_DS_ALGO_2_MISSING keytag=1 [ns1]", "DS01_DS_ALGO_2_MISSING keytag=2 [ns1]", "DS01_DS_ALGO_2_MISSING keytag=3 [ns1]",
			"DS01_DS_ALGO_2_MISSING keytag=4 [ns1]", "DS01_DS_ALGO_2_MISSING keytag=5 [ns1]"}},
		{"one algorithm of each class", []tagServer{ds01Server(1, respond(tctest.Answers(
			ds(1, 0, 2), ds(2, 5, 2), ds(3, 10, 2), ds(4, 20, 2), ds(5, 123, 2), ds(6, 254, 2))))}, []string{
			key("NOT_ZONE_SIGN", 0, "Delete DS", 1, "[ns1]"), key("DEPRECATED", 5, "RSA/SHA1", 2, "[ns1]"),
			key("NOT_RECOMMENDED", 10, "RSA/SHA-512", 3, "[ns1]"), key("UNASSIGNED", 20, "Unassigned", 4, "[ns1]"),
			key("RESERVED", 123, "Reserved", 5, "[ns1]"), key("PRIVATE", 254, "private algorithm OID", 6, "[ns1]"),
			digest("OK", 2, "SHA-256", 1, "[ns1]"), digest("OK", 2, "SHA-256", 2, "[ns1]"), digest("OK", 2, "SHA-256", 3, "[ns1]"),
			digest("OK", 2, "SHA-256", 4, "[ns1]"), digest("OK", 2, "SHA-256", 5, "[ns1]"), digest("OK", 2, "SHA-256", 6, "[ns1]")}},
		{"digest type 2 on one server only", []tagServer{ds01Server(1, respond(tctest.Answers(ds(1, 13, 2), ds(1, 13, 4)))), ds01Server(2, respond(tctest.Answers(ds(1, 13, 4))))}, []string{
			digest("OK", 2, "SHA-256", 1, "[ns1]"), digest("OK", 4, "SHA-384", 1, "[ns1 ns2]"), key("OK", 13, p256, 1, "[ns1 ns2]"),
			"DS01_DS_ALGO_2_MISSING keytag=1 [ns2]"}},
		{"DS of another name beside the DS of the zone", []tagServer{ds01Server(1, respond(tctest.Answers(ds(1, 13, 2), tctest.DSRR("other", 2, 5, 1, "DEADBEEF"))))},
			goodFrom("[ns1]")},
		{"no server with DS", []tagServer{ds01Server(1, noDS), ds01Server(2, respond(tctest.Answers(tctest.DSRR("other", 1, 13, 2, "DEADBEEF"))))}, []string{
			"DS01_PARENT_ZONE_NO_DS [ns1 ns2]"}},
		{"one server without DS", []tagServer{ds01Server(1, good), ds01Server(2, noDS)}, append(goodFrom("[ns1]"), "DS01_PARENT_SERVER_NO_DS [ns2]")},
		{"no usable response", []tagServer{
			{"ns1", "192.0.2.1", nil},
			ds01Server(2, respond(tctest.Rcode(dns.RcodeServerFailure))),
			ds01Server(3, respond(tctest.Answers(ds(1, 13, 2)), tctest.NotAuthoritative())),
			ds01Server(4, noDO)}, []string{
			"DS01_NO_RESPONSE [ns1 ns2 ns3 ns4]"}},
		{"one usable response with DS", []tagServer{{"ns1", "192.0.2.1", nil}, ds01Server(2, good)}, goodFrom("[ns2]")},
		{"one usable response without DS", []tagServer{{"ns1", "192.0.2.1", nil}, ds01Server(2, noDS)}, []string{"DS01_PARENT_ZONE_NO_DS [ns2]"}},
		{"two names on one address", []tagServer{ds01Server(1, noDS), {"ns2", "192.0.2.1", nil}}, []string{"DS01_PARENT_ZONE_NO_DS [ns1 ns2]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tctest.RequireFindings(t, runDS01(t, "example", false, tc.servers...), "DS01_", tc.want...)
		})
	}
}

func TestDNSSEC01MissingDigestOrder(t *testing.T) {
	var rrs []dns.RR
	var want []uint16
	for keytag := range uint16(10) {
		rrs = append(rrs, tctest.DSRR("example", keytag, 13, 4, "DEADBEEF"))
		want = append(want, keytag)
	}
	var got []uint16
	for _, entry := range tctest.All(runDS01(t, "example", false, ds01Server(1, secureResponse("example", dns.TypeDS, tctest.Answers(rrs...)))), "DS01_DS_ALGO_2_MISSING") {
		got = append(got, entry.Args["keytag"].(uint16))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("key tags in emission order: got %v, want %v", got, want)
	}
}

func TestDNSSEC01NoUndelegatedDS(t *testing.T) {
	cases := []struct {
		name        string
		zoneName    string
		undelegated bool
		want        []string
	}{
		{"root", ".", false, []string{"DS01_ROOT_N_NO_UNDEL_DS"}},
		{"undelegated root", ".", true, []string{"DS01_ROOT_N_NO_UNDEL_DS"}},
		{"undelegated zone", "example", true, []string{"DS01_UNDEL_N_NO_UNDEL_DS"}},
		{"delegated zone", "example", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tctest.RequireFindings(t, runDS01(t, tc.zoneName, tc.undelegated), "DS01_", tc.want...)
		})
	}
}

func TestDNSSEC01ParallelParentQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
			return nil, nil
		})
		tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool {
			return false
		})

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type != "DS" {
					return packet.Packet{}
				}
				gate.Arrive(id)
				return dsPacket(q.Name, 12345, 8, 2)
			}
		}

		parent1 := tctest.NS(t, ctx, "ns-parent1.example", "192.0.2.80", hook("parent1"))
		parent2 := tctest.NS(t, ctx, "ns-parent2.example", "192.0.2.81", hook("parent2"))

		tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{parent1, parent2}, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC01(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "parent1", "parent2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec01: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS01_DS_ALGO_OK")

		var gotServers []map[string]any
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS01_DS_ALGO_OK" {
				continue
			}
			gotServers = tctest.Servers(t, entry.Args["servers"])
			if _, ok := entry.Args["ns_list"]; ok {
				t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotServers) == 0 {
			t.Fatalf("expected typed servers for DS01_DS_ALGO_OK")
		}
		if len(gotServers) != 2 {
			t.Fatalf("expected two typed servers for DS01_DS_ALGO_OK, got %#v", gotServers)
		}
		if gotServers[0]["ns"] != "ns-parent1.example" || gotServers[1]["ns"] != "ns-parent2.example" {
			t.Fatalf("expected deterministic server order, got %#v", gotServers)
		}
	})
}

func TestDNSSEC02NoDNSKEYForDS(t *testing.T) {
	ctx := tctest.Context(t)

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		return dsPacket(q.Name, 9999, 8, 2)
	})

	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.3", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		key := tctest.DNSKEYRR(q.Name, 8, tctest.PublicKey("AwEAAc=="))
		return dnskeyPacket(q.Name, key)
	})

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}
	tctest.RequireTags(t, entries, "DS02_NO_DNSKEY_FOR_DS", "DS02_NO_VALID_DNSKEY_FOR_ANY_DS")
}

func TestDNSSEC02DNSKEYNotForZoneSigning(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.Flags(dns.FlagSEP), tctest.PublicKey("AwEAAc=="))
	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.11", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		return dsPacketFromDS(q.Name, ds)
	})

	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.12", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, key)
	})

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}
	tctest.RequireTags(t, entries, "DS02_DNSKEY_NOT_FOR_ZONE_SIGNING")
}

// signedDNSKEYPair generates a real ECDSAP256SHA256 zone key and a valid
// RRSIG over its single-record DNSKEY RRset, so DNSSEC02's signature
// verification genuinely succeeds unless the DS is rejected earlier.
func signedDNSKEYPair(t *testing.T, owner string) (*dns.DNSKEY, *dns.RRSIG) {
	t.Helper()

	key, signer := tctest.SignedKey(t, owner, dns.ECDSAP256SHA256, tctest.SEP(), tctest.KeyTTL(3600))
	return key, tctest.Sign(t, key, signer, dns.TypeDNSKEY, []dns.RR{key})
}

func dnssec02Wire(t *testing.T, parentNS nameserver.Nameserver, childNS nameserver.Nameserver) {
	t.Helper()

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
}

func TestDNSSEC02DSAlgorithmMismatch(t *testing.T) {
	ctx := tctest.Context(t)

	key, sig := signedDNSKEYPair(t, "example")

	// The published DS carries algorithm 253 although the DNSKEY uses 13;
	// keytag and digest still match (the dragangaming.com/alvinsong.top shape).
	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	mismatchDS := *ds
	mismatchDS.Algorithm = 253

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.40", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		dsCopy := mismatchDS
		return dsPacketFromDS(q.Name, &dsCopy)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.41", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		keyCopy := *key
		sigCopy := *sig
		return answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy, &sigCopy)
	})
	dnssec02Wire(t, parentNS, childNS)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}

	entry := tctest.RequireTag(t, entries, "DS02_DS_ALGO_DNSKEY_MISMATCH")
	if entry.Args["ds_key_algo_num"] != uint8(253) {
		t.Fatalf("expected ds_key_algo_num 253, got %#v", entry.Args["ds_key_algo_num"])
	}
	if entry.Args["ds_key_algo_mnemo"] != "PRIVATEDNS" {
		t.Fatalf("expected ds_key_algo_mnemo PRIVATEDNS, got %#v", entry.Args["ds_key_algo_mnemo"])
	}
	if entry.Args["algo_num"] != uint8(13) {
		t.Fatalf("expected algo_num 13, got %#v", entry.Args["algo_num"])
	}
	if entry.Args["algo_mnemo"] != "ECDSAP256SHA256" {
		t.Fatalf("expected algo_mnemo ECDSAP256SHA256, got %#v", entry.Args["algo_mnemo"])
	}
	if entry.Args["keytag"] != key.KeyTag() {
		t.Fatalf("expected keytag %d, got %#v", key.KeyTag(), entry.Args["keytag"])
	}

	// The mismatched DS must not count as a match even though keytag and
	// digest agree and the DNSKEY RRSIG is valid.
	tctest.RequireNoTag(t, entries, "DS02_MATCH_DS_DNSKEY")
	// The specific mismatch tag replaces the generic digest-mismatch tag.
	tctest.RequireNoTag(t, entries, "DS02_NO_MATCH_DS_DNSKEY")
	tctest.RequireTags(t, entries, "DS02_NO_VALID_DNSKEY_FOR_ANY_DS")
}

func TestDNSSEC02DSAlgorithmMismatchAlongsideValidDS(t *testing.T) {
	ctx := tctest.Context(t)

	key, sig := signedDNSKEYPair(t, "example")

	goodDS := key.ToDS(2)
	if goodDS == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	mismatchDS := *goodDS
	mismatchDS.Algorithm = 253

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.42", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		goodCopy := *goodDS
		badCopy := mismatchDS
		return answerPacket(q.Name, dns.TypeDS, &goodCopy, &badCopy)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.43", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		keyCopy := *key
		sigCopy := *sig
		return answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy, &sigCopy)
	})
	dnssec02Wire(t, parentNS, childNS)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}

	tctest.RequireTags(t, entries, "DS02_MATCH_DS_DNSKEY", "DS02_DS_ALGO_DNSKEY_MISMATCH")
	tctest.RequireNoTag(t, entries, "DS02_NO_VALID_DNSKEY_FOR_ANY_DS")
}

func TestDNSSEC02DSAlgorithmMismatchUnsupportedDigest(t *testing.T) {
	ctx := tctest.Context(t)

	key, sig := signedDNSKEYPair(t, "example")

	// Unsupported digest type: this branch used to accept any keytag
	// candidate without an algorithm check.
	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	mismatchDS := *ds
	mismatchDS.Algorithm = 253
	mismatchDS.DigestType = 6

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.44", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		dsCopy := mismatchDS
		return dsPacketFromDS(q.Name, &dsCopy)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.45", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		keyCopy := *key
		sigCopy := *sig
		return answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy, &sigCopy)
	})
	dnssec02Wire(t, parentNS, childNS)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}

	tctest.RequireTags(t, entries, "DS02_DS_ALGO_DNSKEY_MISMATCH")
	tctest.RequireNoTag(t, entries, "DS02_MATCH_DS_DNSKEY")
	tctest.RequireTags(t, entries, "DS02_NO_VALID_DNSKEY_FOR_ANY_DS")
}

func TestDNSSEC02MatchWithoutAlgorithmMismatch(t *testing.T) {
	ctx := tctest.Context(t)

	key, sig := signedDNSKEYPair(t, "example")

	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.46", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		dsCopy := *ds
		return dsPacketFromDS(q.Name, &dsCopy)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.47", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		keyCopy := *key
		sigCopy := *sig
		return answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy, &sigCopy)
	})
	dnssec02Wire(t, parentNS, childNS)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}

	// Happy path: a DS whose algorithm field equals the DNSKEY algorithm
	// still matches, and the mismatch tag never appears.
	tctest.RequireTags(t, entries, "DS02_MATCH_DS_DNSKEY")
	tctest.RequireNoTag(t, entries, "DS02_DS_ALGO_DNSKEY_MISMATCH", "DS02_NO_VALID_DNSKEY_FOR_ANY_DS")
}

func TestDNSSEC02MatchNamesTheValidatingKeytag(t *testing.T) {
	ctx := tctest.Context(t)

	signing, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP(), tctest.KeyTTL(3600))
	stripped, _ := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP(), tctest.KeyTTL(3600))
	for keyTag(stripped) == keyTag(signing) {
		stripped, _ = tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP(), tctest.KeyTTL(3600))
	}
	// The second DS names a key that signs nothing, as in an algorithm downgrade.
	sig := tctest.Sign(t, signing, signer, dns.TypeDNSKEY, []dns.RR{signing, stripped})

	signingDS := signing.ToDS(2)
	strippedDS := stripped.ToDS(2)
	if signingDS == nil || strippedDS == nil {
		t.Fatal("expected DS from DNSKEY")
	}

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.48", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		signingCopy := *signingDS
		strippedCopy := *strippedDS
		return answerPacket(q.Name, dns.TypeDS, &signingCopy, &strippedCopy)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.49", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		signingCopy := *signing
		strippedCopy := *stripped
		sigCopy := *sig
		return answerPacket(q.Name, dns.TypeDNSKEY, &signingCopy, &strippedCopy, &sigCopy)
	})
	dnssec02Wire(t, parentNS, childNS)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}

	match := tctest.RequireTag(t, entries, "DS02_MATCH_DS_DNSKEY")
	if match.Args["keytag"] != keyTag(signing) {
		t.Fatalf("expected keytag %d, got %#v", keyTag(signing), match.Args["keytag"])
	}
	missing := tctest.RequireTag(t, entries, "DS02_NO_MATCHING_DNSKEY_RRSIG")
	if missing.Args["keytag"] != keyTag(stripped) {
		t.Fatalf("expected keytag %d, got %#v", keyTag(stripped), missing.Args["keytag"])
	}
	// One DS-linked key validates, so the per-nameserver summaries stay silent.
	tctest.RequireNoTag(t, entries, "DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS", "DS02_NO_VALID_DNSKEY_FOR_ANY_DS")
}

func TestDNSSEC02SkipsRRSIGsOfAnotherAlgorithm(t *testing.T) {
	ctx := tctest.Context(t)

	signing, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP(), tctest.KeyTTL(3600))
	sig := tctest.Sign(t, signing, signer, dns.TypeDNSKEY, []dns.RR{signing})
	// An RRSIG with the key's tag under another algorithm was not made by the key.
	foreign, ok := sig.Clone().(*dns.RRSIG)
	if !ok {
		t.Fatal("clone changed type")
	}
	foreign.Algorithm = dns.ED25519
	ds := signing.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.50", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		dsCopy := *ds
		return dsPacketFromDS(q.Name, &dsCopy)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.51", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		keyCopy := *signing
		sigCopy := *sig
		foreignCopy := *foreign
		return answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy, &foreignCopy, &sigCopy)
	})
	dnssec02Wire(t, parentNS, childNS)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}
	tctest.RequireTags(t, entries, "DS02_MATCH_DS_DNSKEY")
	tctest.RequireNoTag(t, entries, "DS02_RRSIG_NOT_VALID_BY_DNSKEY")
}

// A truncated DNSKEY answer is a partial RRset, not a missing signature.
func TestDNSSEC02TruncatedDNSKEYAnswerIsInconclusive(t *testing.T) {
	ctx := tctest.Context(t)

	key, _ := signedDNSKEYPair(t, "example")
	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.48", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		dsCopy := *ds
		return answerPacket(q.Name, dns.TypeDS, &dsCopy)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.49", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		keyCopy := *key
		p := answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy)
		p.Msg.Truncated = true
		p.Protocol = "tcp"
		return p
	})
	dnssec02Wire(t, parentNS, childNS)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}

	if got := tctest.TagsWithPrefix(entries, "DS02_"); len(got) != 0 {
		t.Fatalf("expected no DS02_ tags from a truncated answer, got %v", got)
	}
}

func TestDNSSEC02ParallelChildDNSKEYQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8, tctest.SEP(), tctest.PublicKey("AwEAAc=="))
		ds := key.ToDS(2)
		if ds == nil {
			t.Fatal("expected DS from DNSKEY")
		}

		parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.100", func(q tctest.Query) packet.Packet {
			if q.Type != "DS" {
				return packet.Packet{}
			}
			return dsPacketFromDS(q.Name, ds)
		})

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				gate.Arrive(id)
				return dnskeyPacket(q.Name, key)
			}
		}

		child1 := tctest.NS(t, ctx, "ns-child1.example", "192.0.2.101", hook("child1"))
		child2 := tctest.NS(t, ctx, "ns-child2.example", "192.0.2.102", hook("child2"))

		tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{parentNS}, nil
		})
		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{child1, child2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC02(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "child1", "child2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec02: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.101;192.0.2.102" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

func TestDNSSEC03NoNSEC3(t *testing.T) {
	ctx := tctest.Context(t)

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.4", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			key := tctest.DNSKEYRR(q.Name, 8, tctest.PublicKey("AwEAAc=="))
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return nsecPacket(q.Name)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC03(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec03: %v", err)
	}
	noNSEC3 := tctest.RequireTag(t, entries, "DS03_NO_NSEC3")
	noNSEC3Servers := tctest.Servers(t, noNSEC3.Args["servers"])
	if len(noNSEC3Servers) != 1 {
		t.Fatalf("expected one typed server for DS03_NO_NSEC3, got %#v", noNSEC3.Args["servers"])
	}
	if noNSEC3Servers[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected typed server payload for DS03_NO_NSEC3: %#v", noNSEC3Servers[0])
	}
	if _, ok := noNSEC3.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", noNSEC3.Args)
	}
}

func TestDNSSEC03IllegalHashAlgo(t *testing.T) {
	ctx := tctest.Context(t)

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.13", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			key := tctest.DNSKEYRR(q.Name, 8, tctest.PublicKey("AwEAAc=="))
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			nsec3 := &dns.NSEC3{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			nsec3.Hash = 2
			nsec3.Flags = 0
			nsec3.Iterations = 0
			nsec3.SaltLength = 0
			nsec3.Salt = ""
			nsec3.HashLength = 0
			nsec3.NextDomain = ""
			return nsec3Packet(q.Name, nsec3)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC03(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec03: %v", err)
	}
	illegal := tctest.RequireTag(t, entries, "DS03_ILLEGAL_HASH_ALGO")
	illegalServers := tctest.Servers(t, illegal.Args["servers"])
	if len(illegalServers) != 1 {
		t.Fatalf("expected one typed server for DS03_ILLEGAL_HASH_ALGO, got %#v", illegal.Args["servers"])
	}
	if illegalServers[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected typed server payload for DS03_ILLEGAL_HASH_ALGO: %#v", illegalServers[0])
	}
	if _, ok := illegal.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", illegal.Args)
	}
	if algo, _ := illegal.Args["algo_num"].(uint8); algo != 2 {
		t.Fatalf("expected algo_num=2 for DS03_ILLEGAL_HASH_ALGO, got %#v", illegal.Args["algo_num"])
	}
}

// The NSEC3 Salt field carries hex text, but RFC 5155 section 3.1.5 counts the salt
// in octets, which is what the message promises the reader ("{int} octets").
func TestDNSSEC03SaltLengthCountsOctets(t *testing.T) {
	// 8 hex characters, so 4 octets on the wire.
	const saltHex = "aabbccdd"
	const saltOctets = 4

	ctx := tctest.Context(t)

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.13", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			key := tctest.DNSKEYRR(q.Name, 8, tctest.PublicKey("AwEAAc=="))
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			nsec3 := &dns.NSEC3{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			nsec3.Hash = 1
			nsec3.Flags = 0
			nsec3.Iterations = 0
			nsec3.SaltLength = saltOctets
			nsec3.Salt = saltHex
			nsec3.HashLength = 0
			nsec3.NextDomain = ""
			return nsec3Packet(q.Name, nsec3)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC03(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec03: %v", err)
	}

	illegal := tctest.RequireTag(t, entries, "DS03_ILLEGAL_SALT_LENGTH")
	got, ok := illegal.Args["int"].(int)
	if !ok {
		t.Fatalf("expected an int salt length for DS03_ILLEGAL_SALT_LENGTH, got %#v", illegal.Args["int"])
	}
	if got != saltOctets {
		t.Fatalf("expected salt length %d octets, got %d (hex-string length would be %d)", saltOctets, got, len(saltHex))
	}

	servers := tctest.Servers(t, illegal.Args["servers"])
	if len(servers) != 1 || servers[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected typed server payload for DS03_ILLEGAL_SALT_LENGTH: %#v", illegal.Args["servers"])
	}
}

// Two NSEC3 chains in one response must both be reported, whatever the wire order.
func TestDNSSEC03SamplesEveryNSEC3Chain(t *testing.T) {
	ctx := tctest.Context(t)

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.13", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			key := tctest.DNSKEYRR(q.Name, 8, tctest.PublicKey("AwEAAc=="))
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return tctest.Response(
				tctest.Question(q.Name, dns.TypeNSEC),
				tctest.Secure(),
				tctest.Authority(nsec3At(q.Name, "", 0), nsec3At(q.Name, "aabbccdd", 10)),
			)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC03(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec03: %v", err)
	}

	tctest.RequireTags(t, entries, "DS03_ERR_MULT_NSEC3", "DS03_INCONSISTENT_ITERATION", "DS03_INCONSISTENT_SALT_LENGTH",
		"DS03_LEGAL_ITERATION_VALUE", "DS03_LEGAL_EMPTY_SALT")

	illegal := tctest.RequireTag(t, entries, "DS03_ILLEGAL_ITERATION_VALUE")
	if got, ok := illegal.Args["int"].(uint16); !ok || got != 10 {
		t.Fatalf("expected iteration 10 from the second chain, got %#v", illegal.Args["int"])
	}
	salt := tctest.RequireTag(t, entries, "DS03_ILLEGAL_SALT_LENGTH")
	if got, ok := salt.Args["int"].(int); !ok || got != 4 {
		t.Fatalf("expected salt length 4 octets from the second chain, got %#v", salt.Args["int"])
	}
}

// An absent salt is the recommended practice and stays legal at length 0.
func TestDNSSEC03EmptySaltIsLegal(t *testing.T) {
	ctx := tctest.Context(t)

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.13", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			key := tctest.DNSKEYRR(q.Name, 8, tctest.PublicKey("AwEAAc=="))
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			nsec3 := &dns.NSEC3{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			nsec3.Hash = 1
			nsec3.Flags = 0
			nsec3.Iterations = 0
			nsec3.SaltLength = 0
			nsec3.Salt = ""
			nsec3.HashLength = 0
			nsec3.NextDomain = ""
			return nsec3Packet(q.Name, nsec3)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC03(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec03: %v", err)
	}

	tctest.RequireTag(t, entries, "DS03_LEGAL_EMPTY_SALT")
	for _, entry := range entries {
		if entry != nil && entry.Tag == "DS03_ILLEGAL_SALT_LENGTH" {
			t.Fatalf("an absent salt must not be reported as illegal: %#v", entry.Args)
		}
	}
}

// tagServer is a nameserver with one fixed response per query type; a type without one gets no response.
type tagServer struct {
	name      string
	ip        string
	responses map[string]packet.Packet
}

// nameserver returns the server, with its responses as unpacked from the wire.
func (s tagServer) nameserver(t *testing.T, ctx context.Context) nameserver.Nameserver {
	t.Helper()
	wired := map[string]packet.Packet{}
	for qtype, resp := range s.responses {
		wired[qtype] = tctest.Wire(t, resp)
	}
	return tctest.NS(t, ctx, s.name, s.ip, func(q tctest.Query) packet.Packet { return wired[q.Type] })
}

// secureResponse builds a response with the DNSSEC bits to a query for apex.
func secureResponse(apex string, qtype uint16, opts ...tctest.MsgOpt) packet.Packet {
	return tctest.Response(append([]tctest.MsgOpt{tctest.Question(apex, qtype), tctest.Secure()}, opts...)...)
}

func ds03Key(apex string) *dns.DNSKEY {
	return tctest.DNSKEYRR(apex, 8, tctest.PublicKey("AwEAAc=="))
}

// ds03NSEC3 builds a NODATA response to the NSEC query with one unsalted NSEC3 at the hash of apex.
func ds03NSEC3(apex string, hash uint8, flags uint8) packet.Packet {
	rr := nsec3Record(apex, strings.TrimSuffix(apex, "."), dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeDNSKEY, dns.TypeNSEC3PARAM)
	rr.Hash, rr.Flags = hash, flags
	return secureResponse(apex, dns.TypeNSEC, tctest.Authority(soaRecord(apex), rr))
}

// runDS03 runs DNSSEC03 for the zone against the servers.
func runDS03(t *testing.T, zoneName string, servers ...tagServer) []*logger.Entry {
	t.Helper()
	ctx := tctest.Context(t)
	var nss []nameserver.Nameserver
	for _, s := range servers {
		nss = append(nss, s.nameserver(t, ctx))
	}
	tctest.Stub(t, &authoritativeNS, func(context.Context, *zone.Zone) ([]nameserver.Nameserver, error) { return nss, nil })
	z := zone.Zone{Name: dnsname.New(zoneName)}
	entries, err := DNSSEC03(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec03: %v", err)
	}
	return entries
}

func TestDNSSEC03Tags(t *testing.T) {
	respond := func(qtype uint16, opts ...tctest.MsgOpt) packet.Packet {
		return secureResponse("example", qtype, opts...)
	}
	nsec3 := func(hash uint8, flags uint8) packet.Packet { return ds03NSEC3("example", hash, flags) }
	server := func(n int, dnskey packet.Packet, nsec packet.Packet) tagServer {
		return tagServer{fmt.Sprintf("ns%d", n), fmt.Sprintf("192.0.2.%d", n), map[string]packet.Packet{"DNSKEY": dnskey, "NSEC": nsec}}
	}
	signed := dnskeyPacket("example", ds03Key("example"))
	unsigned := respond(dns.TypeDNSKEY, tctest.Authority(soaRecord("example")))
	noNSEC3 := respond(dns.TypeNSEC, tctest.Authority(soaRecord("example")))

	cases := []struct {
		name    string
		servers []tagServer
		want    []string
	}{
		{"recommended parameters", []tagServer{server(1, signed, nsec3(1, 0x00))}, []string{
			"DS03_LEGAL_HASH_ALGO [ns1]", "DS03_NSEC3_OPT_OUT_DISABLED [ns1]", "DS03_LEGAL_ITERATION_VALUE [ns1]", "DS03_LEGAL_EMPTY_SALT [ns1]"}},
		{"lowest unassigned flag", []tagServer{server(1, signed, nsec3(1, 0x02))}, []string{
			"DS03_UNASSIGNED_FLAG_USED int=6 [ns1]", "DS03_NSEC3_OPT_OUT_DISABLED [ns1]",
			"DS03_LEGAL_HASH_ALGO [ns1]", "DS03_LEGAL_ITERATION_VALUE [ns1]", "DS03_LEGAL_EMPTY_SALT [ns1]"}},
		{"highest unassigned flag and opt-out", []tagServer{server(1, signed, nsec3(1, 0x81))}, []string{
			"DS03_UNASSIGNED_FLAG_USED int=0 [ns1]", "DS03_NSEC3_OPT_OUT_ENABLED_TLD [ns1]",
			"DS03_LEGAL_HASH_ALGO [ns1]", "DS03_LEGAL_ITERATION_VALUE [ns1]", "DS03_LEGAL_EMPTY_SALT [ns1]"}},
		{"different flags", []tagServer{server(1, signed, nsec3(1, 0x00)), server(2, signed, nsec3(1, 0x01))}, []string{
			"DS03_INCONSISTENT_NSEC3_FLAGS", "DS03_NSEC3_OPT_OUT_DISABLED [ns1]", "DS03_NSEC3_OPT_OUT_ENABLED_TLD [ns2]",
			"DS03_LEGAL_HASH_ALGO [ns1 ns2]", "DS03_LEGAL_ITERATION_VALUE [ns1 ns2]", "DS03_LEGAL_EMPTY_SALT [ns1 ns2]"}},
		{"different hash algorithms", []tagServer{server(1, signed, nsec3(1, 0x00)), server(2, signed, nsec3(2, 0x00))}, []string{
			"DS03_INCONSISTENT_HASH_ALGO", "DS03_LEGAL_HASH_ALGO [ns1]", "DS03_ILLEGAL_HASH_ALGO algo_num=2 [ns2]",
			"DS03_NSEC3_OPT_OUT_DISABLED [ns1 ns2]", "DS03_LEGAL_ITERATION_VALUE [ns1 ns2]", "DS03_LEGAL_EMPTY_SALT [ns1 ns2]"}},
		{"unsigned zone", []tagServer{server(1, unsigned, noNSEC3), server(2, unsigned, noNSEC3)}, []string{
			"DS03_NO_DNSSEC_SUPPORT [ns1 ns2]"}},
		{"one server without DNSKEY, one with SERVFAIL", []tagServer{
			server(1, signed, noNSEC3), server(2, unsigned, noNSEC3), server(3, respond(dns.TypeDNSKEY, tctest.Rcode(dns.RcodeServerFailure)), noNSEC3)}, []string{
			"DS03_SERVER_NO_DNSSEC_SUPPORT [ns2]", "DS03_NO_NSEC3 [ns1]"}},
		{"one server without NSEC3", []tagServer{server(1, signed, nsec3(1, 0x00)), server(2, signed, noNSEC3)}, []string{
			"DS03_SERVER_NO_NSEC3 [ns2]", "DS03_LEGAL_HASH_ALGO [ns1]", "DS03_NSEC3_OPT_OUT_DISABLED [ns1]",
			"DS03_LEGAL_ITERATION_VALUE [ns1]", "DS03_LEGAL_EMPTY_SALT [ns1]"}},
		{"no response to NSEC", []tagServer{{"ns1", "192.0.2.1", map[string]packet.Packet{"DNSKEY": signed}}}, []string{
			"DS03_NO_RESPONSE_NSEC_QUERY [ns1]"}},
		{"error responses to NSEC", []tagServer{
			server(1, signed, respond(dns.TypeNSEC, tctest.Rcode(dns.RcodeServerFailure))),
			server(2, signed, respond(dns.TypeNSEC, tctest.NotAuthoritative()))}, []string{
			"DS03_ERROR_RESPONSE_NSEC_QUERY [ns1 ns2]"}},
		{"two names on one address", []tagServer{
			{"ns1", "192.0.2.1", map[string]packet.Packet{"DNSKEY": unsigned}}, {"ns2", "192.0.2.1", map[string]packet.Packet{"DNSKEY": unsigned}}}, []string{
			"DS03_NO_DNSSEC_SUPPORT [ns1]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tctest.RequireFindings(t, runDS03(t, "example", tc.servers...), "DS03_", tc.want...)
		})
	}
}

func TestDNSSEC03OptOutByZone(t *testing.T) {
	for zoneName, tag := range map[string]string{
		".":           "DS03_NSEC3_OPT_OUT_ENABLED_TLD",
		"example":     "DS03_NSEC3_OPT_OUT_ENABLED_TLD",
		"sub.example": "DS03_NSEC3_OPT_OUT_ENABLED_NON_TLD",
	} {
		t.Run(zoneName, func(t *testing.T) {
			entries := runDS03(t, zoneName, tagServer{"ns1", "192.0.2.1", map[string]packet.Packet{
				"DNSKEY": dnskeyPacket(zoneName, ds03Key(zoneName)), "NSEC": ds03NSEC3(zoneName, 1, 0x01)}})
			tctest.RequireFindings(t, entries, "DS03_NSEC3_OPT_OUT_", tag+" [ns1]")
		})
	}
}

func TestDNSSEC03ParallelDNSKEYQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "DNSKEY":
					gate.Arrive(id)
					return dnskeyPacket(q.Name, key)
				case "NSEC":
					return nsecPacket(q.Name)
				default:
					return packet.Packet{}
				}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.201", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.202", hook("ns2"))

		tctest.Stub(t, &authoritativeNS, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns1, ns2}, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC03(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec03: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS03_NO_NSEC3")

		var gotServers []map[string]any
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS03_NO_NSEC3" {
				continue
			}
			gotServers = tctest.Servers(t, entry.Args["servers"])
			if _, ok := entry.Args["ns_list"]; ok {
				t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotServers) == 0 {
			t.Fatalf("expected typed servers for DS03_NO_NSEC3")
		}
		if len(gotServers) != 2 {
			t.Fatalf("expected two typed servers for DS03_NO_NSEC3, got %#v", gotServers)
		}
		if gotServers[0]["ns"] != "ns1.example" || gotServers[1]["ns"] != "ns2.example" {
			t.Fatalf("expected deterministic server order, got %#v", gotServers)
		}
	})
}

func TestDNSSEC04ExpiredRRSIG(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	soa := &dns.SOA{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	soa.Ns = "ns1.example."
	soa.Mbox = "hostmaster.example."
	soa.Serial = 1
	soa.Refresh = 60
	soa.Retry = 60
	soa.Expire = 60
	soa.Minttl = 60
	expiredSig := rrsigRecord("example", dns.TypeDNSKEY, 12345, now.Unix()-600, now.Unix()-1)

	dnskeyResp := answerPacket("example", dns.TypeDNSKEY, key, expiredSig)
	dnskeyResp.Timestamp = now
	soaResp := answerPacket("example", dns.TypeSOA, soa)
	soaResp.Timestamp = now

	tctest.Stub(t, &zoneQueryOne, func(_ context.Context, _ *zone.Zone, _ string, rrtype string, _ *nameserver.QueryOptions) (packet.Packet, error) {
		switch rrtype {
		case "DNSKEY":
			return dnskeyResp, nil
		case "SOA":
			return soaResp, nil
		default:
			return packet.Packet{}, nil
		}
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC04(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec04: %v", err)
	}
	expirationEntry := tctest.RequireTag(t, entries, "RRSIG_EXPIRATION")
	dateRaw, ok := expirationEntry.Args["date"].(string)
	if !ok || dateRaw == "" {
		t.Fatalf("expected non-empty RFC3339 date string, got %#v", expirationEntry.Args["date"])
	}
	parsed, err := time.Parse(time.RFC3339, dateRaw)
	if err != nil {
		t.Fatalf("expected RFC3339 date, got %q (%v)", dateRaw, err)
	}
	wantExpiration := time.Unix(now.Unix()-1, 0).UTC()
	if !parsed.Equal(wantExpiration) {
		t.Fatalf("expected expiration %s, got %s", wantExpiration.Format(time.RFC3339), parsed.Format(time.RFC3339))
	}
	tctest.RequireTags(t, entries, "RRSIG_EXPIRED")
}

// A pinned run time overrides the receive time and covers a restored response, which has none.
func TestDNSSEC04PinnedClock(t *testing.T) {
	received := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		received time.Time
		pinned   time.Time
		expired  bool
	}{
		{"received, not pinned", received, time.Time{}, false},
		{"received, pinned past expiration", received, received.Add(time.Hour), true},
		{"restored, pinned past expiration", time.Time{}, received.Add(time.Hour), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := util.WithNow(tctest.Context(t), tc.pinned)
			key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
			sig := rrsigRecord("example", dns.TypeDNSKEY, 12345, received.Unix()-600, received.Unix()+600)
			dnskeyResp := answerPacket("example", dns.TypeDNSKEY, key, sig)
			dnskeyResp.Timestamp = tc.received
			soaResp := answerPacket("example", dns.TypeSOA, tctest.SOARR("example"))
			soaResp.Timestamp = tc.received
			tctest.Stub(t, &zoneQueryOne, func(_ context.Context, _ *zone.Zone, _ string, rrtype string, _ *nameserver.QueryOptions) (packet.Packet, error) {
				switch rrtype {
				case "DNSKEY":
					return dnskeyResp, nil
				case "SOA":
					return soaResp, nil
				default:
					return packet.Packet{}, nil
				}
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC04(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec04: %v", err)
			}
			if tc.expired {
				tctest.RequireTags(t, entries, "RRSIG_EXPIRED")
			} else {
				tctest.RequireNoTag(t, entries, "RRSIG_EXPIRED")
			}
		})
	}
}

func TestDNSSEC04DurationOK(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	soa := &dns.SOA{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	soa.Ns = "ns1.example."
	soa.Mbox = "hostmaster.example."
	soa.Serial = 1
	soa.Refresh = 60
	soa.Retry = 60
	soa.Expire = 60
	soa.Minttl = 60
	okSig := rrsigRecord("example", dns.TypeDNSKEY, 54321, now.Unix()-86400, now.Unix()+172800)

	dnskeyResp := answerPacket("example", dns.TypeDNSKEY, key, okSig)
	dnskeyResp.Timestamp = now
	soaResp := answerPacket("example", dns.TypeSOA, soa)
	soaResp.Timestamp = now

	tctest.Stub(t, &zoneQueryOne, func(_ context.Context, _ *zone.Zone, _ string, rrtype string, _ *nameserver.QueryOptions) (packet.Packet, error) {
		switch rrtype {
		case "DNSKEY":
			return dnskeyResp, nil
		case "SOA":
			return soaResp, nil
		default:
			return packet.Packet{}, nil
		}
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC04(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec04: %v", err)
	}
	tctest.RequireTags(t, entries, "DURATION_OK")
}

func TestDNSSEC04ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		now := time.Unix(1700000000, 0).UTC()
		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
		soa := &dns.SOA{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		soa.Ns = "ns1.example."
		soa.Mbox = "hostmaster.example."
		soa.Serial = 1
		soa.Refresh = 60
		soa.Retry = 60
		soa.Expire = 60
		soa.Minttl = 60
		okSig := rrsigRecord("example", dns.TypeDNSKEY, 54321, now.Unix()-86400, now.Unix()+172800)

		dnskeyResp := answerPacket("example", dns.TypeDNSKEY, key, okSig)
		dnskeyResp.Timestamp = now
		soaResp := answerPacket("example", dns.TypeSOA, soa)
		soaResp.Timestamp = now

		gate := tctest.NewGate()

		tctest.Stub(t, &zoneQueryOne, func(_ context.Context, _ *zone.Zone, _ string, rrtype string, _ *nameserver.QueryOptions) (packet.Packet, error) {
			switch rrtype {
			case "DNSKEY":
				gate.Arrive(rrtype)
				return dnskeyResp, nil
			case "SOA":
				gate.Arrive(rrtype)
				return soaResp, nil
			default:
				return packet.Packet{}, nil
			}
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC04(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "DNSKEY", "SOA")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec04: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DURATION_OK")
	})
}

func TestDNSSEC04LameFirstServer(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	sig := rrsigRecord(".", dns.TypeDNSKEY, 54321, now.Unix()-86400, now.Unix()+172800)
	dnskeyResp := answerPacket(".", dns.TypeDNSKEY, tctest.DNSKEYRR(".", 8, tctest.PublicKey("AwEAAc==")), sig)
	dnskeyResp.Timestamp = now

	r := tctest.Recursor(t, map[string]map[string][]string{
		".": {"a.root": {"192.0.2.1"}, "b.root": {"192.0.2.2"}},
	})
	tctest.NSOn(t, ctx, r, "a.root", "192.0.2.1", func(tctest.Query) packet.Packet {
		return tctest.Response(tctest.NotAuthoritative(), tctest.Authority(tctest.NSRR(".", "a.root.")))
	})
	tctest.NSOn(t, ctx, r, "b.root", "192.0.2.2", func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Type, "DNSKEY") {
			return dnskeyResp
		}
		return answerPacket(".", dns.TypeSOA, soaRecord("."))
	})

	entries, err := DNSSEC04(ctx, tctest.Zone(t, ".", r))
	if err != nil {
		t.Fatalf("dnssec04: %v", err)
	}
	if got := tctest.RequireTag(t, entries, "RRSIG_EXPIRATION").Args["keytag"]; got != uint16(54321) {
		t.Fatalf("keytag %#v, want 54321", got)
	}
}

func TestDNSSEC05AlgorithmMatrix(t *testing.T) {
	cases := []struct {
		name     string
		ip       string
		algo     uint8
		wantArgs map[string]any
	}{
		{name: "AlgoOK", ip: "192.0.2.20", algo: 8},
		// 17 = SM2SM3 (RFC 9563)
		{name: "AlgoSM2SM3", ip: "192.0.2.33", algo: 17},
		// 18 = ML-DSA-44, IANA-assigned post-quantum signing algorithm. The tag
		// alone would still pass with a stale algorithm table, so the rendered
		// name is asserted too: before algorithm 18 was assigned it fell in the
		// unassigned range and reported the mnemonic UNASSIGNED.
		{name: "AlgoMLDSA44", ip: "192.0.2.33", algo: 18, wantArgs: map[string]any{
			"algo_num":   uint8(18),
			"algo_descr": "ML-DSA-44",
			"algo_mnemo": "MLDSA44",
		}},
		{name: "AlgoMTLMLDSA44", ip: "192.0.2.33", algo: 19, wantArgs: map[string]any{
			"algo_num":   uint8(19),
			"algo_descr": "MTL-ML-DSA-44",
			"algo_mnemo": "MTLMLDSA44",
		}},
		// 23 = ECC-GOST12 (RFC 9558)
		{name: "AlgoECCGOST12", ip: "192.0.2.34", algo: 23},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)

			tctest.NS(t, ctx, "ns1.example", tc.ip, func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				key := tctest.DNSKEYRR(q.Name, tc.algo, tctest.PublicKey("AwEAAc=="))
				return dnskeyPacket(q.Name, key)
			})

			tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
				return tctest.NSItems("ns1.example/" + tc.ip), nil
			})
			tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
				return []nsdiscovery.NSItem{}, nil
			})

			z, err := zone.New("example")
			if err != nil {
				t.Fatalf("zone new: %v", err)
			}
			entries, err := DNSSEC05(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec05: %v", err)
			}
			entry := tctest.RequireTag(t, entries, "DS05_ALGO_OK")
			for arg, want := range tc.wantArgs {
				if entry.Args[arg] != want {
					t.Fatalf("expected %s %v, got %#v", arg, want, entry.Args[arg])
				}
			}
		})
	}
}

// One algorithm of each class except DS05_ALGO_OK.
func TestDNSSEC05AlgorithmClasses(t *testing.T) {
	cases := []struct {
		algo uint8
		want string
	}{
		{5, "DS05_ALGO_DEPRECATED algo_descr=RSA/SHA1 algo_mnemo=RSASHA1 algo_num=5 keytag=1799 [ns1.example]"},
		{10, "DS05_ALGO_NOT_RECOMMENDED algo_descr=RSA/SHA-512 algo_mnemo=RSASHA512 algo_num=10 keytag=1804 [ns1.example]"},
		{2, "DS05_ALGO_NOT_ZONE_SIGN algo_descr=Diffie-Hellman algo_mnemo=DH algo_num=2 keytag=1796 [ns1.example]"},
		{253, "DS05_ALGO_PRIVATE algo_descr=private algorithm algo_mnemo=PRIVATEDNS algo_num=253 keytag=2047 [ns1.example]"},
		{4, "DS05_ALGO_RESERVED algo_descr=Reserved algo_mnemo=RESERVED algo_num=4 keytag=1798 [ns1.example]"},
		{20, "DS05_ALGO_UNASSIGNED algo_descr=Unassigned algo_mnemo=UNASSIGNED algo_num=20 keytag=1814 [ns1.example]"},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("algorithm %d", tc.algo), func(t *testing.T) {
			ctx := tctest.Context(t)
			key := tctest.DNSKEYRR("example", tc.algo, tctest.PublicKey("AwEAAc=="))
			tctest.NS(t, ctx, "ns1.example", "192.0.2.35", func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				return dnskeyPacket(q.Name, key)
			})
			tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
				return tctest.NSItems("ns1.example/192.0.2.35"), nil
			})
			tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
				return nil, nil
			})

			z, err := zone.New("example")
			if err != nil {
				t.Fatalf("zone new: %v", err)
			}
			entries, err := DNSSEC05(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec05: %v", err)
			}
			tctest.RequireFindings(t, entries, "DS05_", tc.want)
		})
	}
}

func TestDNSSEC05ParallelDNSKEYQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

		gate := tctest.NewGate()

		handler := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				gate.Arrive(id)
				return dnskeyPacket(q.Name, key)
			}
		}

		tctest.NS(t, ctx, "ns1.example", "192.0.2.220", handler("ns1"))
		tctest.NS(t, ctx, "ns2.example", "192.0.2.221", handler("ns2"))

		tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return tctest.NSItems("ns1.example/192.0.2.220", "ns2.example/192.0.2.221"), nil
		})
		tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return []nsdiscovery.NSItem{}, nil
		})

		z, err := zone.New("example")
		if err != nil {
			t.Fatalf("zone new: %v", err)
		}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC05(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec05: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS05_ALGO_OK")

		var gotServers []map[string]any
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS05_ALGO_OK" {
				continue
			}
			gotServers = tctest.Servers(t, entry.Args["servers"])
			if _, ok := entry.Args["ns_list"]; ok {
				t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotServers) == 0 {
			t.Fatalf("expected typed servers for DS05_ALGO_OK")
		}
		if len(gotServers) != 2 {
			t.Fatalf("expected two typed servers for DS05_ALGO_OK, got %#v", gotServers)
		}
		if gotServers[0]["ns"] != "ns1.example" || gotServers[1]["ns"] != "ns2.example" {
			t.Fatalf("expected deterministic server order, got %#v", gotServers)
		}
	})
}

func TestDNSSEC05ZoneNoDNSSEC(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.NS(t, ctx, "ns2.example", "192.0.2.21", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, nil)
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns2.example/192.0.2.21"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC05(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec05: %v", err)
	}
	tctest.RequireTags(t, entries, "DS05_ZONE_NO_DNSSEC")
}

func TestDNSSEC05NoResponse(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.NS(t, ctx, "ns3.example", "192.0.2.22", func(q tctest.Query) packet.Packet {
		if q.Type == "DNSKEY" {
			return packet.Packet{}
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns3.example/192.0.2.22"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC05(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec05: %v", err)
	}
	tctest.RequireTags(t, entries, "DS05_NO_RESPONSE")
}

func TestDNSSEC06ExtraProcessingOK(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	sig := rrsigRecord("example", dns.TypeDNSKEY, 12345, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())
	resp := answerPacket("example", dns.TypeDNSKEY, key, sig)
	resp.AnswerFrom = "192.0.2.30"

	tctest.Stub(t, &zoneQueryAll, func(_ context.Context, _ *zone.Zone, _ string, _ string, _ *nameserver.QueryOptions) ([]packet.Packet, error) {
		return []packet.Packet{resp}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC06(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec06: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "EXTRA_PROCESSING_OK")
	if address, ok := entry.Args["address"].(string); !ok || address != "192.0.2.30" {
		t.Fatalf("expected address=192.0.2.30, got %#v", entry.Args["address"])
	}
	if _, ok := entry.Args["server"]; ok {
		t.Fatalf("legacy key server should not be present: %#v", entry.Args)
	}
}

func TestDNSSEC06ExtraProcessingBroken(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	resp := answerPacket("example", dns.TypeDNSKEY, key)
	resp.AnswerFrom = "192.0.2.31"

	tctest.Stub(t, &zoneQueryAll, func(_ context.Context, _ *zone.Zone, _ string, _ string, _ *nameserver.QueryOptions) ([]packet.Packet, error) {
		return []packet.Packet{resp}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC06(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec06: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "EXTRA_PROCESSING_BROKEN")
	if address, ok := entry.Args["address"].(string); !ok || address != "192.0.2.31" {
		t.Fatalf("expected address=192.0.2.31, got %#v", entry.Args["address"])
	}
	if _, ok := entry.Args["server"]; ok {
		t.Fatalf("legacy key server should not be present: %#v", entry.Args)
	}
}

// underRoot returns a copy of key owned by the root.
func underRoot(key *dns.DNSKEY) *dns.DNSKEY {
	planted := *key
	planted.Hdr.Name = "."
	return &planted
}

// A DNSKEY under another owner is not a key of the zone.
func TestDNSSEC06IgnoresForeignOwnerKey(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR(".", 8, tctest.PublicKey("AwEAAc=="))
	sig := rrsigRecord("example", dns.TypeDNSKEY, 12345, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())
	resp := answerPacket("example", dns.TypeDNSKEY, key, sig)

	tctest.Stub(t, &zoneQueryAll, func(_ context.Context, _ *zone.Zone, _ string, _ string, _ *nameserver.QueryOptions) ([]packet.Packet, error) {
		return []packet.Packet{resp}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC06(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec06: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "EXTRA_PROCESSING_BROKEN")
	if entry.Args["keys"] != 0 {
		t.Fatalf("keys = %#v, want 0", entry.Args["keys"])
	}
	tctest.RequireNoTag(t, entries, "EXTRA_PROCESSING_OK")
}

func TestDNSSEC07SignedZone(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	sig := rrsigRecord("example", dns.TypeDNSKEY, 11111, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

	tctest.NS(t, ctx, "ns1.example", "192.0.2.40", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		default:
			return packet.Packet{}
		}
	})

	ds := tctest.DSRR("example", 11111, 8, 2, "DEADBEEF")
	dsSig := rrsigRecord("example", dns.TypeDS, 11111, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

	tctest.NS(t, ctx, "ns-parent.example", "192.0.2.41", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return answerPacket(q.Name, dns.TypeDS, ds, dsSig)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.40"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		ns, _ := nameserver.NewWithContext(ctx, "ns-parent.example", "192.0.2.41", nil)
		return []nameserver.Nameserver{ns}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC07(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec07: %v", err)
	}
	signedOnServer := tctest.RequireTag(t, entries, "DS07_SIGNED_ON_SERVER")
	signedServers := tctest.Servers(t, signedOnServer.Args["servers"])
	if len(signedServers) != 1 {
		t.Fatalf("expected typed servers for DS07_SIGNED_ON_SERVER, got %#v", signedOnServer.Args["servers"])
	}
	if signedServers[0]["ns"] != "ns1.example" {
		t.Fatalf("unexpected typed server payload for DS07_SIGNED_ON_SERVER: %#v", signedServers[0])
	}
	if _, ok := signedOnServer.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", signedOnServer.Args)
	}
	tctest.RequireTags(t, entries, "DS07_SIGNED", "DS07_DS_ON_PARENT_SERVER")
	dsOnParent := tctest.RequireTag(t, entries, "DS07_DS_ON_PARENT_SERVER")
	parentServers := tctest.Servers(t, dsOnParent.Args["servers"])
	if len(parentServers) != 1 {
		t.Fatalf("expected typed servers for DS07_DS_ON_PARENT_SERVER, got %#v", dsOnParent.Args["servers"])
	}
	if parentServers[0]["ns"] != "ns-parent.example" {
		t.Fatalf("unexpected typed server payload for DS07_DS_ON_PARENT_SERVER: %#v", parentServers[0])
	}
	if _, ok := dsOnParent.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", dsOnParent.Args)
	}
	tctest.RequireTags(t, entries, "DS07_DS_FOR_SIGNED_ZONE")
}

func TestDNSSEC07ParallelChildQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
			return nil, nil
		})
		tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "SOA":
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
				case "DNSKEY":
					return dnskeyPacket(q.Name, key)
				default:
					return packet.Packet{}
				}
			}
		}

		tctest.NS(t, ctx, "ns1.example", "192.0.2.60", hook("ns1"))
		tctest.NS(t, ctx, "ns2.example", "192.0.2.61", hook("ns2"))

		tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return tctest.NSItems("ns1.example/192.0.2.60", "ns2.example/192.0.2.61"), nil
		})
		tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return []nsdiscovery.NSItem{}, nil
		})

		z, err := zone.New("example")
		if err != nil {
			t.Fatalf("zone new: %v", err)
		}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC07(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec07: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS07_NOT_SIGNED_ON_SERVER", "DS07_NOT_SIGNED")

		var gotServers []map[string]any
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS07_NOT_SIGNED_ON_SERVER" {
				continue
			}
			gotServers = tctest.Servers(t, entry.Args["servers"])
			if _, ok := entry.Args["ns_list"]; ok {
				t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotServers) == 0 {
			t.Fatalf("expected typed servers for DS07_NOT_SIGNED_ON_SERVER")
		}
		if len(gotServers) != 2 {
			t.Fatalf("expected two typed servers for DS07_NOT_SIGNED_ON_SERVER, got %#v", gotServers)
		}
		if gotServers[0]["ns"] != "ns1.example" || gotServers[1]["ns"] != "ns2.example" {
			t.Fatalf("expected deterministic server order, got %#v", gotServers)
		}
	})
}

func TestDNSSEC07ParallelParentQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
			return nil, nil
		})

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
		sig := rrsigRecord("example", dns.TypeDNSKEY, 11111, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

		tctest.NS(t, ctx, "ns-child.example", "192.0.2.62", func(q tctest.Query) packet.Packet {
			switch q.Type {
			case "SOA":
				return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
			case "DNSKEY":
				return answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
			default:
				return packet.Packet{}
			}
		})

		tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return tctest.NSItems("ns-child.example/192.0.2.62"), nil
		})
		tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return []nsdiscovery.NSItem{}, nil
		})

		ds := tctest.DSRR("example", 11111, 8, 2, "DEADBEEF")
		dsSig := rrsigRecord("example", dns.TypeDS, 11111, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type == "DS" {
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeDS, ds, dsSig)
				}
				return packet.Packet{}
			}
		}

		parent1 := tctest.NS(t, ctx, "ns-parent1.example", "192.0.2.70", hook("parent1"))
		parent2 := tctest.NS(t, ctx, "ns-parent2.example", "192.0.2.71", hook("parent2"))

		tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{parent1, parent2}, nil
		})

		z, err := zone.New("example")
		if err != nil {
			t.Fatalf("zone new: %v", err)
		}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC07(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "parent1", "parent2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec07: %v", dsErr)
		}

		var gotServers []map[string]any
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS07_DS_ON_PARENT_SERVER" {
				continue
			}
			gotServers = tctest.Servers(t, entry.Args["servers"])
			if _, ok := entry.Args["ns_list"]; ok {
				t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotServers) == 0 {
			t.Fatalf("expected typed servers for DS07_DS_ON_PARENT_SERVER")
		}
		if len(gotServers) != 2 {
			t.Fatalf("expected two typed servers for DS07_DS_ON_PARENT_SERVER, got %#v", gotServers)
		}
		if gotServers[0]["ns"] != "ns-parent1.example" || gotServers[1]["ns"] != "ns-parent2.example" {
			t.Fatalf("expected deterministic server order, got %#v", gotServers)
		}
	})
}

func TestDNSSEC07NotSigned(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	tctest.NS(t, ctx, "ns2.example", "192.0.2.42", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns2.example/192.0.2.42"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC07(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec07: %v", err)
	}
	notSignedOnServer := tctest.RequireTag(t, entries, "DS07_NOT_SIGNED_ON_SERVER")
	notSignedServers := tctest.Servers(t, notSignedOnServer.Args["servers"])
	if len(notSignedServers) != 1 {
		t.Fatalf("expected typed servers for DS07_NOT_SIGNED_ON_SERVER, got %#v", notSignedOnServer.Args["servers"])
	}
	if notSignedServers[0]["ns"] != "ns2.example" {
		t.Fatalf("unexpected typed server payload for DS07_NOT_SIGNED_ON_SERVER: %#v", notSignedServers[0])
	}
	if _, ok := notSignedOnServer.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", notSignedOnServer.Args)
	}
	tctest.RequireTags(t, entries, "DS07_NOT_SIGNED")
}

// The helper mirrors DNSSEC07's classification, so TypeCovered decides.
func TestDNSKEYRRSIGPresent(t *testing.T) {
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	inception := time.Now().Add(-time.Hour).Unix()
	expiration := time.Now().Add(time.Hour).Unix()

	tests := []struct {
		name string
		resp packet.Packet
		want bool
	}{
		{
			name: "DNSKEY without any RRSIG",
			resp: dnskeyPacket("example", key),
			want: false,
		},
		{
			name: "RRSIG covering another type",
			resp: answerPacket("example", dns.TypeDNSKEY, key,
				rrsigRecord("example", dns.TypeSOA, 12345, inception, expiration)),
			want: false,
		},
		{
			name: "RRSIG covering DNSKEY",
			resp: answerPacket("example", dns.TypeDNSKEY, key,
				rrsigRecord("example", dns.TypeDNSKEY, 12345, inception, expiration)),
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := dnskeyRRSIGPresent(tc.resp); got != tc.want {
				t.Fatalf("dnskeyRRSIGPresent = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDNSSEC07ChildOutcomeTagsTypedServers(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	tctest.NS(t, ctx, "ns-noresp.example", "192.0.2.170", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return packet.Packet{}
		default:
			return packet.Packet{}
		}
	})

	tctest.NS(t, ctx, "ns-noauth.example", "192.0.2.171", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			p := dnskeyPacket(q.Name, key)
			p.Msg.Authoritative = false
			return p
		default:
			return packet.Packet{}
		}
	})

	tctest.NS(t, ctx, "ns-rcode.example", "192.0.2.172", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return tctest.Response(tctest.Question(q.Name, dns.TypeDNSKEY),
				tctest.Rcode(dns.RcodeServerFailure), tctest.Secure())
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns-noresp.example/192.0.2.170", "ns-noauth.example/192.0.2.171", "ns-rcode.example/192.0.2.172"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC07(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec07: %v", err)
	}
	tctest.RequireTags(t, entries, "DS07_NO_RESPONSE_DNSKEY", "DS07_NON_AUTH_RESPONSE_DNSKEY", "DS07_UNEXP_RCODE_RESP_DNSKEY")

	noResp := tctest.First(entries, "DS07_NO_RESPONSE_DNSKEY")
	noAuth := tctest.First(entries, "DS07_NON_AUTH_RESPONSE_DNSKEY")
	unexp := tctest.First(entries, "DS07_UNEXP_RCODE_RESP_DNSKEY")
	if noResp == nil || noAuth == nil || unexp == nil {
		t.Fatalf("expected child outcome entries to be present")
	}
	for _, entry := range []*logger.Entry{noResp, noAuth, unexp} {
		if _, ok := entry.Args["ns_list"]; ok {
			t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
		}
	}
	if rcode, _ := unexp.Args["rcode"].(string); rcode != "SERVFAIL" {
		t.Fatalf("expected rcode SERVFAIL, got %#v", unexp.Args["rcode"])
	}
	expectOneServer := func(entry *logger.Entry, ns string) {
		t.Helper()
		servers := tctest.Servers(t, entry.Args["servers"])
		if len(servers) != 1 {
			t.Fatalf("expected one typed server for %s, got %#v", entry.Tag, entry.Args["servers"])
		}
		if servers[0]["ns"] != ns {
			t.Fatalf("unexpected typed server payload for %s: %#v", entry.Tag, servers[0])
		}
	}
	expectOneServer(noResp, "ns-noresp.example")
	expectOneServer(noAuth, "ns-noauth.example")
	expectOneServer(unexp, "ns-rcode.example")
}

func TestDNSSEC07NoDSOnParentServerTypedServers(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	sig := rrsigRecord("example", dns.TypeDNSKEY, 11111, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

	tctest.NS(t, ctx, "ns1.example", "192.0.2.180", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		default:
			return packet.Packet{}
		}
	})

	ds := tctest.DSRR("example", 11111, 8, 2, "DEADBEEF")

	dsSig := rrsigRecord("example", dns.TypeDS, 11111, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

	tctest.NS(t, ctx, "ns-parent-no-ds.example", "192.0.2.181", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return answerPacket(q.Name, dns.TypeDS, ds)
		}
		return packet.Packet{}
	})

	tctest.NS(t, ctx, "ns-parent-with-ds.example", "192.0.2.182", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return answerPacket(q.Name, dns.TypeDS, ds, dsSig)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.180"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		nsNoDS, _ := nameserver.NewWithContext(ctx, "ns-parent-no-ds.example", "192.0.2.181", nil)
		nsWithDS, _ := nameserver.NewWithContext(ctx, "ns-parent-with-ds.example", "192.0.2.182", nil)
		return []nameserver.Nameserver{nsNoDS, nsWithDS}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC07(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec07: %v", err)
	}
	noDS := tctest.RequireTag(t, entries, "DS07_NO_DS_ON_PARENT_SERVER")
	servers := tctest.Servers(t, noDS.Args["servers"])
	if len(servers) != 1 {
		t.Fatalf("expected typed servers for DS07_NO_DS_ON_PARENT_SERVER, got %#v", noDS.Args["servers"])
	}
	if servers[0]["ns"] != "ns-parent-no-ds.example" {
		t.Fatalf("unexpected typed server payload for DS07_NO_DS_ON_PARENT_SERVER: %#v", servers[0])
	}
	if _, ok := noDS.Args["ns_list"]; ok {
		t.Fatalf("legacy key ns_list should not be present: %#v", noDS.Args)
	}
	tctest.RequireNoTag(t, entries, "DS07_NO_DS_FOR_SIGNED_ZONE")
}

func TestDNSSEC07NoDSOnAllParentServersSuppressesPerServerTag(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	sig := rrsigRecord("example", dns.TypeDNSKEY, 11111, time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

	tctest.NS(t, ctx, "ns1.example", "192.0.2.180", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		default:
			return packet.Packet{}
		}
	})

	ds := tctest.DSRR("example", 11111, 8, 2, "DEADBEEF")

	tctest.NS(t, ctx, "ns-parent-a.example", "192.0.2.181", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return answerPacket(q.Name, dns.TypeDS, ds)
		}
		return packet.Packet{}
	})
	tctest.NS(t, ctx, "ns-parent-b.example", "192.0.2.182", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return answerPacket(q.Name, dns.TypeDS, ds)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.180"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		nsA, _ := nameserver.NewWithContext(ctx, "ns-parent-a.example", "192.0.2.181", nil)
		nsB, _ := nameserver.NewWithContext(ctx, "ns-parent-b.example", "192.0.2.182", nil)
		return []nameserver.Nameserver{nsA, nsB}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC07(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec07: %v", err)
	}
	tctest.RequireTags(t, entries, "DS07_NO_DS_FOR_SIGNED_ZONE")
	tctest.RequireNoTag(t, entries, "DS07_NO_DS_ON_PARENT_SERVER")
}

func TestDNSSECAllParallelOutputStable(t *testing.T) {

	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.160", "ns2.example/192.0.2.161"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	runAll := func(parallel int) []*logger.Entry {
		profile.ResetEffective()
		if err := profile.Effective().Set("resolver.defaults.parallel", parallel); err != nil {
			t.Fatalf("set parallel: %v", err)
		}
		if err := profile.Effective().Set("test_cases", []any{"dnssec07"}); err != nil {
			t.Fatalf("set test_cases: %v", err)
		}

		ctx := tctest.Context(t)
		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
		handler := func(q tctest.Query) packet.Packet {
			switch q.Type {
			case "SOA":
				return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
			case "DNSKEY":
				return dnskeyPacket(q.Name, key)
			default:
				return packet.Packet{}
			}
		}
		tctest.NS(t, ctx, "ns1.example", "192.0.2.160", handler)
		tctest.NS(t, ctx, "ns2.example", "192.0.2.161", handler)

		z, err := zone.New("example")
		if err != nil {
			t.Fatalf("zone new: %v", err)
		}
		entries, err := All(ctx, &z)
		if err != nil {
			t.Fatalf("dnssec all: %v", err)
		}
		return entries
	}

	sequentialEntries := runAll(1)
	parallelEntries := runAll(2)

	if !tctest.Has(sequentialEntries, "DS07_NOT_SIGNED_ON_SERVER") || !tctest.Has(sequentialEntries, "DS07_NOT_SIGNED") {
		t.Fatalf("expected unsigned DNSSEC07 tags in sequential run")
	}
	if !tctest.Has(parallelEntries, "DS07_NOT_SIGNED_ON_SERVER") || !tctest.Has(parallelEntries, "DS07_NOT_SIGNED") {
		t.Fatalf("expected unsigned DNSSEC07 tags in parallel run")
	}

	sequentialNormalized := tctest.NormalizeStable(sequentialEntries)
	parallelNormalized := tctest.NormalizeStable(parallelEntries)
	if len(sequentialNormalized) != len(parallelNormalized) {
		t.Fatalf("entry count changed with parallelism: sequential=%v parallel=%v", sequentialNormalized, parallelNormalized)
	}
	for i := range sequentialNormalized {
		if sequentialNormalized[i] != parallelNormalized[i] {
			t.Fatalf("entry[%d] changed with parallelism: %q != %q", i, sequentialNormalized[i], parallelNormalized[i])
		}
	}
}

// stubAllDNSSECDiscovery points DNSSEC07's and DNSSEC11's discovery at a fixed
// parent/child topology. parentNameservers and zoneParent are stubbed to
// no-ops because DNSSEC07 calls them before deciding the zone is unsigned.
func stubAllDNSSECDiscovery(t *testing.T, parentNS, childNS nameserver.Nameserver) {
	t.Helper()

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.160"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	})
	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
}

// unsignedChildNameserver serves an authoritative SOA and an authoritative but
// empty DNSKEY response, i.e. a zone that is not signed.
func unsignedChildNameserver(t *testing.T, ctx context.Context) nameserver.Nameserver {
	t.Helper()
	return tctest.NS(t, ctx, "ns1.example", "192.0.2.160", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return dnskeyPacket(q.Name, nil)
		default:
			return packet.Packet{}
		}
	})
}

// TestDNSSECAllUnsignedStaleParentDS covers the case this whole change is
// about: an unsigned child whose parent still publishes a DS. Before the
// DNSSEC11-before-short-circuit ordering, All() emitted DS07_NOT_SIGNED and
// returned, so the stale DS was never reported. Now DNSSEC11 runs first and
// emits DS11_DS_BUT_UNSIGNED_ZONE, while the short-circuit must still block
// every later testcase (dnssec01 is enabled here but must not run).
func TestDNSSECAllUnsignedStaleParentDS(t *testing.T) {

	ctx := tctest.Context(t)

	staleDS := tctest.DSRR("example", 54321, 8, 2, "DEADBEEF")

	parentNS := tctest.NS(t, ctx, "ns.parent", "192.0.2.200", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, staleDS)
		}
		return packet.Packet{}
	})
	childNS := unsignedChildNameserver(t, ctx)
	stubAllDNSSECDiscovery(t, parentNS, childNS)

	profile.ResetEffective()
	if err := profile.Effective().Set("test_cases", []any{"dnssec07", "dnssec11", "dnssec01"}); err != nil {
		t.Fatalf("set test_cases: %v", err)
	}

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := All(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec all: %v", err)
	}

	tctest.RequireTags(t, entries, "DS07_NOT_SIGNED", "DS11_DS_BUT_UNSIGNED_ZONE")
	// The short-circuit must still fire after DNSSEC11: only dnssec07 and
	// dnssec11 may run, so exactly two TEST_CASE_START entries, and no dnssec01
	// output despite it being enabled.
	if got := tctest.Count(entries, "TEST_CASE_START"); got != 2 {
		t.Fatalf("expected exactly 2 testcases to run (dnssec07, dnssec11), got %d TEST_CASE_START", got)
	}
	if tctest.Has(entries, "DS01_DS_ALGO_OK") || tctest.Has(entries, "DS01_PARENT_ZONE_NO_DS") {
		t.Fatalf("dnssec01 ran despite the DS07_NOT_SIGNED short-circuit")
	}
}

// TestDNSSECAllUnsignedNoParentDS is the ordinary unsigned zone: no DS at the
// parent. DNSSEC11 now runs and emits DS11_NO_PARENT_DS (INFO, no score
// penalty), the short-circuit still blocks the rest, and no DS-but-unsigned
// error is raised.
func TestDNSSECAllUnsignedNoParentDS(t *testing.T) {

	ctx := tctest.Context(t)

	parentNS := tctest.NS(t, ctx, "ns.parent", "192.0.2.200", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, nil)
		}
		return packet.Packet{}
	})
	childNS := unsignedChildNameserver(t, ctx)
	stubAllDNSSECDiscovery(t, parentNS, childNS)

	profile.ResetEffective()
	if err := profile.Effective().Set("test_cases", []any{"dnssec07", "dnssec11", "dnssec01"}); err != nil {
		t.Fatalf("set test_cases: %v", err)
	}

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := All(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec all: %v", err)
	}

	tctest.RequireTags(t, entries, "DS07_NOT_SIGNED", "DS11_NO_PARENT_DS")
	tctest.RequireNoTag(t, entries, "DS11_DS_BUT_UNSIGNED_ZONE")
	if got := tctest.Count(entries, "TEST_CASE_START"); got != 2 {
		t.Fatalf("expected exactly 2 testcases to run (dnssec07, dnssec11), got %d TEST_CASE_START", got)
	}
}

// keysOnlyChildNameserver serves an authoritative SOA and a DNSKEY RRset with
// no covering RRSIG. The returned func reports how many DNSKEY queries reached
// the wire, i.e. missed the cache.
func keysOnlyChildNameserver(t *testing.T, ctx context.Context) (nameserver.Nameserver, func() int) {
	t.Helper()

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	var mu sync.Mutex
	dnskeyQueries := 0

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.160", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			mu.Lock()
			dnskeyQueries++
			mu.Unlock()
			return dnskeyPacket(q.Name, key)
		default:
			return packet.Packet{}
		}
	})

	return ns, func() int {
		mu.Lock()
		defer mu.Unlock()
		return dnskeyQueries
	}
}

// TestDNSSECAllDNSKEYWithoutRRSIGStaleParentDS is the live case: two DNSKEYs, a
// DS at the parent, and no signature anywhere, which every validating resolver
// rejects. DNSSEC11 must call that unsigned and report the DS, and it must do so
// from DNSSEC07's cached DO response rather than a second query.
func TestDNSSECAllDNSKEYWithoutRRSIGStaleParentDS(t *testing.T) {

	ctx := tctest.Context(t)

	staleDS := tctest.DSRR("example", 54321, 8, 2, "DEADBEEF")

	parentNS := tctest.NS(t, ctx, "ns.parent", "192.0.2.200", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, staleDS)
		}
		return packet.Packet{}
	})
	childNS, dnskeyQueries := keysOnlyChildNameserver(t, ctx)
	stubAllDNSSECDiscovery(t, parentNS, childNS)

	profile.ResetEffective()
	if err := profile.Effective().Set("test_cases", []any{"dnssec07", "dnssec11", "dnssec01"}); err != nil {
		t.Fatalf("set test_cases: %v", err)
	}

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := All(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec all: %v", err)
	}

	tctest.RequireTags(t, entries, "DS07_NOT_SIGNED", "DS07_NOT_SIGNED_ON_SERVER", "DS11_DS_BUT_UNSIGNED_ZONE")
	tctest.RequireNoTag(t, entries, "DS11_CONSISTENT_SIGNED")
	if got := tctest.Count(entries, "TEST_CASE_START"); got != 2 {
		t.Fatalf("expected exactly 2 testcases to run (dnssec07, dnssec11), got %d TEST_CASE_START", got)
	}
	if got := dnskeyQueries(); got != 1 {
		t.Fatalf("expected 1 child DNSKEY query shared by dnssec07 and dnssec11, got %d", got)
	}
}

// Without a DS the delegation is insecure, so unsigned keys break nothing and
// the DS-but-unsigned error must stay away.
func TestDNSSECAllDNSKEYWithoutRRSIGNoParentDS(t *testing.T) {

	ctx := tctest.Context(t)

	parentNS := tctest.NS(t, ctx, "ns.parent", "192.0.2.200", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, nil)
		}
		return packet.Packet{}
	})
	childNS, _ := keysOnlyChildNameserver(t, ctx)
	stubAllDNSSECDiscovery(t, parentNS, childNS)

	profile.ResetEffective()
	if err := profile.Effective().Set("test_cases", []any{"dnssec07", "dnssec11", "dnssec01"}); err != nil {
		t.Fatalf("set test_cases: %v", err)
	}

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := All(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec all: %v", err)
	}

	tctest.RequireTags(t, entries, "DS07_NOT_SIGNED", "DS11_NO_PARENT_DS")
	tctest.RequireNoTag(t, entries, "DS11_DS_BUT_UNSIGNED_ZONE")
	if got := tctest.Count(entries, "TEST_CASE_START"); got != 2 {
		t.Fatalf("expected exactly 2 testcases to run (dnssec07, dnssec11), got %d TEST_CASE_START", got)
	}
}

func TestDNSSEC08MissingRRSIG(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.50", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, key)
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC08(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec08: %v", err)
	}
	tctest.RequireTags(t, entries, "DS08_MISSING_RRSIG_IN_RESPONSE")
}

func TestDNSSEC08RRSIGNotYetValid(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	sig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(time.Hour).Unix(), now.Add(2*time.Hour).Unix())

	ns := tctest.NS(t, ctx, "ns2.example", "192.0.2.51", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		pkt := answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		pkt.Timestamp = now
		return pkt
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC08(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec08: %v", err)
	}
	tctest.RequireTags(t, entries, "DS08_DNSKEY_RRSIG_NOT_YET_VALID")
}

func TestDNSSEC08RRSIGNotValidByDNSKEY(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	sig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	ns := tctest.NS(t, ctx, "ns3.example", "192.0.2.52", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		pkt := answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		pkt.Timestamp = now
		return pkt
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC08(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec08: %v", err)
	}
	tctest.RequireTags(t, entries, "DS08_RRSIG_NOT_VALID_BY_DNSKEY")
}

// The apex DNSKEY RRset is verified without a key under another owner in the answer.
func TestDNSSEC08IgnoresForeignOwnerKey(t *testing.T) {
	ctx := tctest.Context(t)

	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	other, _ := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	sig := tctest.Sign(t, key, signer, dns.TypeDNSKEY, []dns.RR{key})

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.53", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return answerPacket(q.Name, dns.TypeDNSKEY, key, underRoot(other), sig)
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	entries, err := DNSSEC08(ctx, &zone.Zone{Name: dnsname.New("example")})
	if err != nil {
		t.Fatalf("dnssec08: %v", err)
	}
	tctest.RequireTags(t, entries, "DS08_DNSKEY_RRSIG_VALID")
	tctest.RequireNoTag(t, entries, "DS08_RRSIG_NOT_VALID_BY_DNSKEY")
}

func TestDNSSEC08ParallelDNSKEYQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				gate.Arrive(id)
				return dnskeyPacket(q.Name, key)
			}
		}

		child1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.101", hook("child1"))
		child2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.102", hook("child2"))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{child1, child2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC08(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "child1", "child2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec08: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS08_MISSING_RRSIG_IN_RESPONSE")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS08_MISSING_RRSIG_IN_RESPONSE" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS08_MISSING_RRSIG_IN_RESPONSE")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.101;192.0.2.102" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

func TestDNSSEC09MissingRRSIG(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.60", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC09(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec09: %v", err)
	}
	tctest.RequireTags(t, entries, "DS09_MISSING_RRSIG_IN_RESPONSE")
}

// The .lv KSK: DS-linkable, exponent 2^32+1; nobody holds its private key.
func lvLargeExponentKSK(owner string) *dns.DNSKEY {
	return tctest.DNSKEYRR(owner, 8, tctest.SEP(), tctest.PublicKey(dnstest.LVKSK42018)) // RSASHA256
}

// The same key with a 65-bit exponent, which the local path declines too.
func lvUnverifiableExponentKSK(owner string) *dns.DNSKEY {
	return tctest.DNSKEYRR(owner, 8, tctest.SEP(), tctest.PublicKey(dnstest.LVKSK42018E65))
}

// largeExponentKeypair can sign: 2^32+1 like .lv, verified by the local path.
func largeExponentKeypair(t *testing.T) dnstest.Keypair {
	return dnstest.GenRSAKeyWithExponent(t, "example", dnstest.LVExponent, 1024, true)
}

// An exponent past even the local path gives the NOTICE, not the ERROR, and stays indeterminate.
func TestDNSSEC02RSAExponentUnsupported(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := lvUnverifiableExponentKSK("example")
	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	sig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.90", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		return dsPacketFromDS(q.Name, ds)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.91", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		pkt := answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		pkt.Timestamp = now
		return pkt
	})

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}
	tctest.RequireTags(t, entries, "DS02_RSA_EXPONENT_UNSUPPORTED")
	// None of the false-failure tags may fire for the indeterminate key.
	for _, tag := range []string{
		"DS02_RRSIG_NOT_VALID_BY_DNSKEY",
		"DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS",
		"DS02_NO_MATCHING_DNSKEY_RRSIG",
		"DS02_NO_VALID_DNSKEY_FOR_ANY_DS",
	} {
		if tctest.Has(entries, tag) {
			t.Errorf("did not expect %s for a large-exponent DS-linked key", tag)
		}
	}
}

// A DS-matching DNSKEY whose exponent is normal (65537) must still fail as
// before: the RSA-exponent reclassification must not swallow a genuine bad
// signature. This is the negative control for DNSSEC02.
func TestDNSSEC02RRSIGNotValidByDNSKEYNormalExponent(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := tctest.DNSKEYRR("example", 8, tctest.SEP())
	if _, err := key.Generate(1024); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	// A fabricated RRSIG that will not verify against the generated key.
	sig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.92", func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		return dsPacketFromDS(q.Name, ds)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", "192.0.2.93", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		pkt := answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		pkt.Timestamp = now
		return pkt
	})

	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}
	tctest.RequireNoTag(t, entries, "DS02_RSA_EXPONENT_UNSUPPORTED")
	tctest.RequireTags(t, entries, "DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS")
}

// DNSSEC08 must reclassify the same way: a DNSKEY RRSIG that cannot be checked
// only because of a large RSA exponent becomes the NOTICE, not the ERROR, and
// the nameserver is not counted as a DS08_DNSKEY_RRSIG_VALID pass.
func TestDNSSEC08RSAExponentUnsupported(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := lvUnverifiableExponentKSK("example")
	sig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.94", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		pkt := answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		pkt.Timestamp = now
		return pkt
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC08(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec08: %v", err)
	}
	tctest.RequireTags(t, entries, "DS08_RSA_EXPONENT_UNSUPPORTED")
	for _, tag := range []string{"DS08_RRSIG_NOT_VALID_BY_DNSKEY", "DS08_DNSKEY_RRSIG_VALID"} {
		if tctest.Has(entries, tag) {
			t.Errorf("did not expect %s for a large-exponent key", tag)
		}
	}
}

// DNSSEC09 covers the SOA RRSIG path with the same reclassification.
func TestDNSSEC09RSAExponentUnsupported(t *testing.T) {
	ctx := tctest.Context(t)

	now := time.Unix(1700000000, 0).UTC()
	key := lvUnverifiableExponentKSK("example")
	sig := rrsigRecord("example", dns.TypeSOA, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.95", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			pkt := dnskeyPacket(q.Name, key)
			pkt.Timestamp = now
			return pkt
		case "SOA":
			pkt := answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name), sig)
			pkt.Timestamp = now
			return pkt
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC09(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec09: %v", err)
	}
	tctest.RequireTags(t, entries, "DS09_RSA_EXPONENT_UNSUPPORTED")
	for _, tag := range []string{"DS09_RRSIG_NOT_VALID_BY_DNSKEY", "DS09_SOA_RRSIG_VALID"} {
		if tctest.Has(entries, tag) {
			t.Errorf("did not expect %s for a large-exponent key", tag)
		}
	}
}

// dnssec02Entries runs DNSSEC02 with ds at the parent and key plus sig at the child.
func dnssec02Entries(t *testing.T, now time.Time, key *dns.DNSKEY, ds *dns.DS, sig *dns.RRSIG, parentIP, childIP string) []*logger.Entry {
	t.Helper()
	ctx := tctest.Context(t)
	parentNS := tctest.NS(t, ctx, "ns-parent.example", parentIP, func(q tctest.Query) packet.Packet {
		if q.Type != "DS" {
			return packet.Packet{}
		}
		return dsPacketFromDS(q.Name, ds)
	})
	childNS := tctest.NS(t, ctx, "ns-child.example", childIP, func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		pkt := answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		pkt.Timestamp = now
		return pkt
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC02(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec02: %v", err)
	}
	return entries
}

// A DS-linked .lv-exponent key with a valid signature passes like any other key.
func TestDNSSEC02LargeExponentSignatureVerifies(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	kp := largeExponentKeypair(t)
	ds := kp.Key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	sig := dnstest.SignRRset(t, kp, []dns.RR{kp.Key}, "example", "example", now.Add(-time.Hour), now.Add(time.Hour))

	entries := dnssec02Entries(t, now, kp.Key, ds, sig, "198.51.100.1", "198.51.100.2")
	tctest.RequireTags(t, entries, "DS02_MATCH_DS_DNSKEY")
	tctest.RequireNoTag(t, entries,
		"DS02_RSA_EXPONENT_UNSUPPORTED",
		"DS02_RRSIG_NOT_VALID_BY_DNSKEY",
		"DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS",
		"DS02_NO_MATCHING_DNSKEY_RRSIG")
}

// A .lv-exponent key with a bad signature is a genuine failure, not the NOTICE.
func TestDNSSEC02LargeExponentBadSignature(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key := lvLargeExponentKSK("example")
	ds := key.ToDS(2)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	sig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	entries := dnssec02Entries(t, now, key, ds, sig, "198.51.100.3", "198.51.100.4")
	tctest.RequireTags(t, entries, "DS02_RRSIG_NOT_VALID_BY_DNSKEY", "DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS")
	tctest.RequireNoTag(t, entries, "DS02_RSA_EXPONENT_UNSUPPORTED")
}

// A signature of an algorithm the engine cannot verify is indeterminate; an expired one still fails.
func TestDNSSEC02AlgorithmUnsupported(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	failures := []string{"DS02_NO_MATCHING_DNSKEY_RRSIG", "DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS"}
	for _, algo := range []uint8{dns.RSAMD5, dns.DSA, dns.ECCGOST} {
		key := tctest.DNSKEYRR("example", algo, tctest.SEP(), tctest.PublicKey(dnstest.LVKSK42018))
		tag := dnssecutil.KeyTag(key)
		ds := dnssecutil.ToDS(key, dns.SHA256)
		if ds == nil {
			t.Fatal("expected DS from DNSKEY")
		}
		sig := func(expiration time.Time) *dns.RRSIG {
			return tctest.RRSIGRR("example", dns.TypeDNSKEY, tctest.SigAlgo(algo), tctest.KeyTag(tag), tctest.Signer("example"),
				tctest.Inception(now.Add(-2*time.Hour)), tctest.Expiration(expiration))
		}
		t.Run(dns.AlgorithmToString[algo], func(t *testing.T) {
			entries := dnssec02Entries(t, now, key, ds, sig(now.Add(time.Hour)), "198.51.100.13", "198.51.100.14")
			tctest.RequireTags(t, entries, "DS02_ALGO_NOT_SUPPORTED_BY_ZM")
			tctest.RequireNoTag(t, entries, append(failures, "DS02_NO_DNSKEY_FOR_DS", "DS02_RRSIG_NOT_VALID_BY_DNSKEY", "DS02_MATCH_DS_DNSKEY")...)
		})
		t.Run(dns.AlgorithmToString[algo]+" expired", func(t *testing.T) {
			entries := dnssec02Entries(t, now, key, ds, sig(now.Add(-time.Hour)), "198.51.100.13", "198.51.100.14")
			tctest.RequireTags(t, entries, append(failures, "DS02_RRSIG_NOT_VALID_BY_DNSKEY")...)
		})
	}
}

func TestCDNSKEYContentMatchesDSRSAMD5(t *testing.T) {
	key := tctest.DNSKEYRR("example", dns.RSAMD5, tctest.SEP(), tctest.PublicKey(dnstest.LVKSK42018))
	ds := dnssecutil.ToDS(key, dns.SHA256)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	if !cdnskeyContentMatchesDS([]*dns.CDNSKEY{{DNSKEY: *key}}, []*dns.DS{ds}) {
		t.Error("the CDNSKEY does not match its own DS")
	}
}

func TestDNSSEC02NotValidReason(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	ds := key.ToDS(dns.SHA256)
	if ds == nil {
		t.Fatal("expected DS from DNSKEY")
	}
	for _, tc := range reasonCases(t, key, signer, dns.TypeDNSKEY, []dns.RR{key}, tctest.Inception(now.Add(-time.Hour)), tctest.Expiration(now.Add(time.Hour))) {
		t.Run(tc.reason, func(t *testing.T) {
			entries := dnssec02Entries(t, now, key, ds, tc.sig, "198.51.100.11", "198.51.100.12")
			requireReason(t, entries, "DS02_RRSIG_NOT_VALID_BY_DNSKEY", tc)
		})
	}
}

// dnssec08Entries runs DNSSEC08 against one child serving key and sig.
func dnssec08Entries(t *testing.T, now time.Time, key *dns.DNSKEY, sig *dns.RRSIG, ip string) []*logger.Entry {
	t.Helper()
	ctx := tctest.Context(t)
	ns := tctest.NS(t, ctx, "ns1.example", ip, func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		pkt := answerPacket(q.Name, dns.TypeDNSKEY, key, sig)
		pkt.Timestamp = now
		return pkt
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC08(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec08: %v", err)
	}
	return entries
}

func TestDNSSEC08LargeExponentSignatureVerifies(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	kp := largeExponentKeypair(t)
	sig := dnstest.SignRRset(t, kp, []dns.RR{kp.Key}, "example", "example", now.Add(-time.Hour), now.Add(time.Hour))

	entries := dnssec08Entries(t, now, kp.Key, sig, "198.51.100.5")
	tctest.RequireTags(t, entries, "DS08_DNSKEY_RRSIG_VALID")
	tctest.RequireNoTag(t, entries, "DS08_RSA_EXPONENT_UNSUPPORTED", "DS08_RRSIG_NOT_VALID_BY_DNSKEY")
}

func TestDNSSEC08LargeExponentBadSignature(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key := lvLargeExponentKSK("example")
	sig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	entries := dnssec08Entries(t, now, key, sig, "198.51.100.6")
	tctest.RequireTags(t, entries, "DS08_RRSIG_NOT_VALID_BY_DNSKEY")
	tctest.RequireNoTag(t, entries, "DS08_RSA_EXPONENT_UNSUPPORTED", "DS08_DNSKEY_RRSIG_VALID")
}

func TestDNSSEC08NotValidReason(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	for _, tc := range reasonCases(t, key, signer, dns.TypeDNSKEY, []dns.RR{key}, tctest.Inception(now.Add(-time.Hour)), tctest.Expiration(now.Add(time.Hour))) {
		t.Run(tc.reason, func(t *testing.T) {
			entries := dnssec08Entries(t, now, key, tc.sig, "198.51.100.13")
			requireReason(t, entries, "DS08_RRSIG_NOT_VALID_BY_DNSKEY", tc)
			tctest.RequireNoTag(t, entries, "DS08_DNSKEY_RRSIG_VALID")
		})
	}
}

// dnssec09Entries runs DNSSEC09 against one child serving key, soa and sig.
func dnssec09Entries(t *testing.T, now time.Time, key *dns.DNSKEY, soa *dns.SOA, ip string, sigs ...dns.RR) []*logger.Entry {
	t.Helper()
	ctx := tctest.Context(t)
	ns := tctest.NS(t, ctx, "ns1.example", ip, func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			pkt := dnskeyPacket(q.Name, key)
			pkt.Timestamp = now
			return pkt
		case "SOA":
			pkt := answerPacket(q.Name, dns.TypeSOA, append([]dns.RR{soa}, sigs...)...)
			pkt.Timestamp = now
			return pkt
		default:
			return packet.Packet{}
		}
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC09(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec09: %v", err)
	}
	return entries
}

func TestDNSSEC09LargeExponentSignatureVerifies(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	kp := largeExponentKeypair(t)
	soa := soaRecord("example")
	sig := dnstest.SignRRset(t, kp, []dns.RR{soa}, "example", "example", now.Add(-time.Hour), now.Add(time.Hour))

	entries := dnssec09Entries(t, now, kp.Key, soa, "198.51.100.7", sig)
	tctest.RequireTags(t, entries, "DS09_SOA_RRSIG_VALID")
	tctest.RequireNoTag(t, entries, "DS09_RSA_EXPONENT_UNSUPPORTED", "DS09_RRSIG_NOT_VALID_BY_DNSKEY")
}

func TestDNSSEC09LargeExponentBadSignature(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key := lvLargeExponentKSK("example")
	soa := soaRecord("example")
	sig := rrsigRecord("example", dns.TypeSOA, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

	entries := dnssec09Entries(t, now, key, soa, "198.51.100.8", sig)
	tctest.RequireTags(t, entries, "DS09_RRSIG_NOT_VALID_BY_DNSKEY")
	tctest.RequireNoTag(t, entries, "DS09_RSA_EXPONENT_UNSUPPORTED", "DS09_SOA_RRSIG_VALID")
}

func TestDNSSEC09NotValidReason(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	soa := soaRecord("example")
	for _, tc := range reasonCases(t, key, signer, dns.TypeSOA, []dns.RR{soa}, tctest.Inception(now.Add(-time.Hour)), tctest.Expiration(now.Add(time.Hour))) {
		t.Run(tc.reason, func(t *testing.T) {
			entries := dnssec09Entries(t, now, key, soa, "198.51.100.14", tc.sig)
			requireReason(t, entries, "DS09_RRSIG_NOT_VALID_BY_DNSKEY", tc)
			tctest.RequireNoTag(t, entries, "DS09_SOA_RRSIG_VALID")
		})
	}
}

// The SOA RRSIG has a key tag that no DNSKEY has, or an algorithm the engine cannot verify.
func TestDNSSEC09UnusableRRSIG(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key := tctest.DNSKEYRR("example", dns.ECDSAP256SHA256, tctest.PublicKey("AwEAAc=="))
	tests := []struct {
		name   string
		algo   uint8
		keytag uint16
		want   string
	}{
		{"no DNSKEY with the key tag", dns.ECDSAP256SHA256, 1, "DS09_NO_MATCHING_DNSKEY addresses=[198.51.100.16] keytag=1"},
		{"unsupported algorithm", dnssecutil.MTLMLDSA44, 2, "DS09_ALGO_NOT_SUPPORTED_BY_ZM addresses=[198.51.100.16] algo_mnemo=MTLMLDSA44 algo_num=19 keytag=2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sig := tctest.RRSIGRR("example", dns.TypeSOA, tctest.SigAlgo(tt.algo), tctest.KeyTag(tt.keytag),
				tctest.Inception(now.Add(-time.Hour)), tctest.Expiration(now.Add(time.Hour)))
			entries := dnssec09Entries(t, now, key, soaRecord("example"), "198.51.100.16", sig)
			tctest.RequireFindings(t, entries, "DS09_", tt.want)
		})
	}
}

// A valid SOA RRSIG beside one whose Labels field leaves the signer, both under one keytag.
func TestDNSSEC09ValidAndLabelsUnderOneKeytag(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	soa := soaRecord("example")
	window := []tctest.SigOpt{tctest.Inception(now.Add(-time.Hour)), tctest.Expiration(now.Add(time.Hour))}
	valid := tctest.Sign(t, key, signer, dns.TypeSOA, []dns.RR{soa}, window...)
	labels := tctest.SignWildcard(t, key, signer, dns.TypeSOA, []dns.RR{soa}, 0, window...)

	entries := dnssec09Entries(t, now, key, soa, "198.51.100.15", valid, labels)
	requireReason(t, entries, "DS09_RRSIG_NOT_VALID_BY_DNSKEY", reasonCase{"labels", labels})
	tctest.RequireNoTag(t, entries, "DS09_SOA_RRSIG_VALID")
}

func TestDNSSEC09ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "DNSKEY":
					gate.Arrive(id)
					return dnskeyPacket(q.Name, key)
				case "SOA":
					return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
				default:
					return packet.Packet{}
				}
			}
		}

		child1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.111", hook("child1"))
		child2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.112", hook("child2"))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{child1, child2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC09(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "child1", "child2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec09: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS09_MISSING_RRSIG_IN_RESPONSE")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS09_MISSING_RRSIG_IN_RESPONSE" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS09_MISSING_RRSIG_IN_RESPONSE")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.111;192.0.2.112" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

func TestDNSSEC10MissingSignature(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	nsec := &dns.NSEC{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	nsec.NextDomain = dnsutil.Fqdn("next.example")
	nsec.TypeBitMap = []uint16{dns.TypeSOA, dns.TypeNS, dns.TypeDNSKEY, dns.TypeNSEC, dns.TypeRRSIG}

	tctest.NS(t, ctx, "ns1.example", "192.0.2.70", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC), tctest.Secure())
		case "NSEC3PARAM":
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC3PARAM), tctest.Secure(), tctest.Authority(nsec, soaRecord(q.Name)))
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.70"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}
	tctest.RequireTags(t, entries, "DS10_NSEC_MISSING_SIGNATURE")
}

func TestDNSSEC10VerifyErrorReason(t *testing.T) {
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	kinds := []struct {
		tag   string
		qtype uint16
		rr    dns.RR
	}{
		{"DS10_NSEC_RRSIG_VERIFY_ERROR", dns.TypeNSEC3PARAM, nsecRecord("example", dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeNSEC, dns.TypeDNSKEY)},
		{"DS10_NSEC3_RRSIG_VERIFY_ERROR", dns.TypeNSEC, nsec3Record("example", "example", dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeDNSKEY, dns.TypeNSEC3PARAM)},
	}
	for _, kind := range kinds {
		for _, tc := range reasonCases(t, key, signer, dns.RRToType(kind.rr), []dns.RR{kind.rr}) {
			t.Run(kind.tag+" "+tc.reason, func(t *testing.T) {
				ctx := tctest.Context(t)
				tctest.NS(t, ctx, "ns1.example", "192.0.2.71", func(q tctest.Query) packet.Packet {
					switch q.Type {
					case "DNSKEY":
						return dnskeyPacket(q.Name, key)
					case dns.TypeToString[kind.qtype]:
						return tctest.Response(tctest.Question(q.Name, kind.qtype), tctest.Secure(), tctest.Authority(kind.rr, tc.sig, soaRecord(q.Name)))
					default:
						return packet.Packet{}
					}
				})
				tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
					return tctest.NSItems("ns1.example/192.0.2.71"), nil
				})
				tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
					return []nsdiscovery.NSItem{}, nil
				})

				z, err := zone.New("example")
				if err != nil {
					t.Fatalf("zone new: %v", err)
				}
				entries, err := DNSSEC10(ctx, &z)
				if err != nil {
					t.Fatalf("dnssec10: %v", err)
				}
				requireReason(t, entries, kind.tag, tc)
			})
		}
	}
}

func TestDNSSEC10ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				gate.Arrive(id)
				return dnskeyPacket(q.Name, key)
			}
		}

		tctest.NS(t, ctx, "ns1.example", "192.0.2.201", hook("ns1"))
		tctest.NS(t, ctx, "ns2.example", "192.0.2.202", hook("ns2"))

		tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return tctest.NSItems("ns1.example/192.0.2.201", "ns2.example/192.0.2.202"), nil
		})
		tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
			return []nsdiscovery.NSItem{}, nil
		})

		z, err := zone.New("example")
		if err != nil {
			t.Fatalf("zone new: %v", err)
		}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC10(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec10: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS10_NSEC_QUERY_RESPONSE_ERR")

		var gotServers []map[string]any
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS10_NSEC_QUERY_RESPONSE_ERR" {
				continue
			}
			gotServers = tctest.Servers(t, entry.Args["servers"])
			if _, ok := entry.Args["ns_list"]; ok {
				t.Fatalf("legacy key ns_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotServers) == 0 {
			t.Fatalf("expected typed servers for DS10_NSEC_QUERY_RESPONSE_ERR")
		}
		if len(gotServers) != 2 {
			t.Fatalf("expected two typed servers for DS10_NSEC_QUERY_RESPONSE_ERR, got %#v", gotServers)
		}
		if gotServers[0]["ns"] != "ns1.example" || gotServers[1]["ns"] != "ns2.example" {
			t.Fatalf("expected deterministic server order, got %#v", gotServers)
		}
	})
}

// Two NSEC3PARAM RRs at the apex (a legitimate parameter-rollover shape per
// RFC 5155, which imposes no cardinality on the apex NSEC3PARAM RRset) must
// not produce DS10_NSEC3PARAM_MISMATCHES_APEX, and the retired
// DS10_ERR_MULT_NSEC3PARAM tag must never appear.
func TestDNSSEC10MultipleNSEC3PARAMAllApex(t *testing.T) {
	ctx := tctest.Context(t)

	apex := dnsutil.Fqdn("example")

	key := tctest.DNSKEYRR(apex, 8, tctest.PublicKey("AwEAAc=="))

	param1 := &dns.NSEC3PARAM{Hdr: dns.Header{Name: apex, Class: dns.ClassINET, TTL: 60}}
	param1.Hash = 1
	param1.Iterations = 0
	param1.SaltLength = 0
	param1.Salt = ""

	param2 := &dns.NSEC3PARAM{Hdr: dns.Header{Name: apex, Class: dns.ClassINET, TTL: 60}}
	param2.Hash = 1
	param2.Iterations = 5
	param2.SaltLength = 2
	param2.Salt = "abcd"

	tctest.NS(t, ctx, "ns1.example", "192.0.2.80", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC), tctest.Secure())
		case "NSEC3PARAM":
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC3PARAM), tctest.Secure(), tctest.Answers(param1, param2))
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.80"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}
	tctest.RequireNoTag(t, entries, "DS10_NSEC3PARAM_MISMATCHES_APEX", "DS10_ERR_MULT_NSEC3PARAM")
}

// Two NSEC3PARAM RRs where one has the wrong owner must trigger
// DS10_NSEC3PARAM_MISMATCHES_APEX (proving the apex-owner check loops over
// every RR in the RRset, not just the first one).
func TestDNSSEC10MultipleNSEC3PARAMOneOffApex(t *testing.T) {
	ctx := tctest.Context(t)

	apex := dnsutil.Fqdn("example")
	offApex := dnsutil.Fqdn("sub.example")

	key := tctest.DNSKEYRR(apex, 8, tctest.PublicKey("AwEAAc=="))

	apexParam := &dns.NSEC3PARAM{Hdr: dns.Header{Name: apex, Class: dns.ClassINET, TTL: 60}}
	apexParam.Hash = 1

	offApexParam := &dns.NSEC3PARAM{Hdr: dns.Header{Name: offApex, Class: dns.ClassINET, TTL: 60}}
	offApexParam.Hash = 1

	tctest.NS(t, ctx, "ns1.example", "192.0.2.81", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC), tctest.Secure())
		case "NSEC3PARAM":
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC3PARAM), tctest.Secure(), tctest.Answers(apexParam, offApexParam))
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.81"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}
	tctest.RequireTags(t, entries, "DS10_NSEC3PARAM_MISMATCHES_APEX")
	tctest.RequireNoTag(t, entries, "DS10_ERR_MULT_NSEC3PARAM")
}

// nsecAuthorityNSECResponse builds a NODATA response to an NSEC query that
// carries the NSEC RR in the authority section (RFC 4470 white-lies / RFC 9824
// compact denial of existence). The SOA RR is included so that NODATA-shape
// checks pass; no RRSIG is included (the test deliberately ignores signature
// coverage).
func nsecAuthorityNSECResponse(qname string, apex string) packet.Packet {
	nsec := &dns.NSEC{Hdr: dns.Header{Name: dnsutil.Fqdn(apex), Class: dns.ClassINET, TTL: 60}}
	nsec.NextDomain = dnsutil.Fqdn("next." + apex)
	nsec.TypeBitMap = []uint16{dns.TypeSOA, dns.TypeNS, dns.TypeDNSKEY, dns.TypeRRSIG}
	return tctest.Response(tctest.Question(qname, dns.TypeNSEC), tctest.Secure(),
		tctest.Authority(soaRecord(apex), nsec))
}

// nsecInAnswerResponse builds a standard NSEC query response with the NSEC RR
// in the answer section (the conventional, non-RFC-4470 shape).
func nsecInAnswerResponse(qname string, apex string) packet.Packet {
	nsec := &dns.NSEC{Hdr: dns.Header{Name: dnsutil.Fqdn(apex), Class: dns.ClassINET, TTL: 60}}
	nsec.NextDomain = dnsutil.Fqdn("next." + apex)
	nsec.TypeBitMap = []uint16{dns.TypeSOA, dns.TypeNS, dns.TypeDNSKEY, dns.TypeNSEC, dns.TypeRRSIG}
	return tctest.Response(tctest.Question(qname, dns.TypeNSEC), tctest.Secure(),
		tctest.Answers(nsec))
}

// emptyNSEC3PARAMResponse builds a NODATA NSEC3PARAM response for an NSEC
// zone: NSEC in authority confirms NSEC3PARAM does not exist at the apex.
func emptyNSEC3PARAMResponse(qname string, apex string) packet.Packet {
	nsec := &dns.NSEC{Hdr: dns.Header{Name: dnsutil.Fqdn(apex), Class: dns.ClassINET, TTL: 60}}
	nsec.NextDomain = dnsutil.Fqdn("next." + apex)
	nsec.TypeBitMap = []uint16{dns.TypeSOA, dns.TypeNS, dns.TypeDNSKEY, dns.TypeNSEC, dns.TypeRRSIG}
	return tctest.Response(tctest.Question(qname, dns.TypeNSEC3PARAM), tctest.Secure(),
		tctest.Authority(soaRecord(apex), nsec))
}

// TestDNSSEC10NonstandardNSECResponseEmitted exercises the single-nameserver
// case where the NSEC query response carries NSEC in the authority section.
// The tag DS10_NONSTANDARD_NSEC_RESPONSE must fire, the false-positive
// DS10_INCONSISTENT_NSEC must not, and the zone must still register as having
// NSEC evidence (DS10_HAS_NSEC).
func TestDNSSEC10NonstandardNSECResponseEmitted(t *testing.T) {
	ctx := tctest.Context(t)

	log := logger.New()
	log.SetProfile(profile.Effective())
	util.SetLogger(log)

	apex := "example"
	key := tctest.DNSKEYRR(apex, 8, tctest.PublicKey("AwEAAc=="))

	tctest.NS(t, ctx, "ns1.example", "192.0.2.90", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return nsecAuthorityNSECResponse(q.Name, apex)
		case "NSEC3PARAM":
			return emptyNSEC3PARAMResponse(q.Name, apex)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.90"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New(apex)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}

	tctest.RequireTags(t, entries, "DS10_NONSTANDARD_NSEC_RESPONSE")
	tctest.RequireNoTag(t, entries, "DS10_INCONSISTENT_NSEC")
	tctest.RequireTags(t, entries, "DS10_HAS_NSEC")

	entry := tctest.RequireTag(t, entries, "DS10_NONSTANDARD_NSEC_RESPONSE")
	if !strings.EqualFold(entry.Level(), "NOTICE") {
		t.Fatalf("DS10_NONSTANDARD_NSEC_RESPONSE level = %q, want NOTICE", entry.Level())
	}
	servers, ok := entry.Args["servers"]
	if !ok {
		t.Fatalf("DS10_NONSTANDARD_NSEC_RESPONSE missing 'servers' arg, got args=%v", entry.Args)
	}
	rows := tctest.Servers(t, servers)
	if len(rows) != 1 {
		t.Fatalf("DS10_NONSTANDARD_NSEC_RESPONSE 'servers' length = %d, want 1 (got %#v)", len(rows), servers)
	}
}

// TestDNSSEC10NonstandardNSECResponseNotEmittedForStandard verifies that the
// new tag stays silent when every nameserver returns NSEC in the answer
// section (the conventional shape).
func TestDNSSEC10NonstandardNSECResponseNotEmittedForStandard(t *testing.T) {
	ctx := tctest.Context(t)

	log := logger.New()
	log.SetProfile(profile.Effective())
	util.SetLogger(log)

	apex := "example"
	key := tctest.DNSKEYRR(apex, 8, tctest.PublicKey("AwEAAc=="))

	tctest.NS(t, ctx, "ns1.example", "192.0.2.91", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return nsecInAnswerResponse(q.Name, apex)
		case "NSEC3PARAM":
			return emptyNSEC3PARAMResponse(q.Name, apex)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.91"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New(apex)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}

	tctest.RequireNoTag(t, entries, "DS10_NONSTANDARD_NSEC_RESPONSE")
	tctest.RequireTags(t, entries, "DS10_HAS_NSEC")
}

// TestDNSSEC10NonstandardNSECResponseMixedServers checks the mixed case: one
// nameserver returns NSEC-in-answer, another NSEC-in-authority. Both shapes
// represent valid NSEC evidence, so the consistency check must not fire
// (DS10_INCONSISTENT_NSEC absent), but the non-standard tag must call out
// only the nameserver that used the authority-section shape.
func TestDNSSEC10NonstandardNSECResponseMixedServers(t *testing.T) {
	ctx := tctest.Context(t)

	log := logger.New()
	log.SetProfile(profile.Effective())
	util.SetLogger(log)

	apex := "example"
	key := tctest.DNSKEYRR(apex, 8, tctest.PublicKey("AwEAAc=="))

	tctest.NS(t, ctx, "ns1.example", "192.0.2.92", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return nsecInAnswerResponse(q.Name, apex)
		case "NSEC3PARAM":
			return emptyNSEC3PARAMResponse(q.Name, apex)
		default:
			return packet.Packet{}
		}
	})
	tctest.NS(t, ctx, "ns2.example", "192.0.2.93", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		case "NSEC":
			return nsecAuthorityNSECResponse(q.Name, apex)
		case "NSEC3PARAM":
			return emptyNSEC3PARAMResponse(q.Name, apex)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.92", "ns2.example/192.0.2.93"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})

	z, err := zone.New(apex)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}

	tctest.RequireTags(t, entries, "DS10_NONSTANDARD_NSEC_RESPONSE")
	tctest.RequireNoTag(t, entries, "DS10_INCONSISTENT_NSEC")
	tctest.RequireTags(t, entries, "DS10_HAS_NSEC")

	entry := tctest.First(entries, "DS10_NONSTANDARD_NSEC_RESPONSE")
	rows := tctest.Servers(t, entry.Args["servers"])
	if len(rows) != 1 {
		t.Fatalf("'servers' length = %d, want 1 (only the non-standard responder)", len(rows))
	}
	if got, _ := rows[0]["ns"].(string); !strings.HasPrefix(got, "ns2.example") {
		t.Fatalf("servers[0].ns = %q, want ns2.example...", got)
	}
}

func TestDNSSEC11ParallelParentQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2
		tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool { return false })

		ds := tctest.DSRR("example", 12345, 8, 2, "DEADBEEF")

		gate := tctest.NewGate()

		hook := func(id string, withDS bool) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type != "DS" {
					return packet.Packet{}
				}
				gate.Arrive(id)
				if withDS {
					return dsPacketFromDS(q.Name, ds)
				}
				return dsPacketFromDS(q.Name, nil)
			}
		}

		parent1 := tctest.NS(t, ctx, "ns-parent1.example", "192.0.2.80", hook("parent1", true))
		parent2 := tctest.NS(t, ctx, "ns-parent2.example", "192.0.2.81", hook("parent2", false))

		tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{parent1, parent2}, nil
		})
		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z, err := zone.New("example")
		if err != nil {
			t.Fatalf("zone new: %v", err)
		}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC11(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "parent1", "parent2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec11: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS11_INCONSISTENT_DS", "DS11_PARENT_WITHOUT_DS", "DS11_PARENT_WITH_DS")
	})
}

func TestDNSSEC11ParallelChildQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2
		tctest.Stub(t, &hasFakeAddresses, func(_ *zone.Zone) bool { return false })

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
		sig := rrsigRecord("example", dns.TypeDNSKEY, 12345,
			time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())

		gate := tctest.NewGate()

		hook := func(id string, signed bool) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "SOA":
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
				case "DNSKEY":
					if signed {
						// The signed server needs an RRSIG covering DNSKEY, not
						// just the key. Copies keep the shared records out of
						// two goroutines at once.
						keyCopy, sigCopy := *key, *sig
						return answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy, &sigCopy)
					}
					return dnskeyPacket(q.Name, nil)
				default:
					return packet.Packet{}
				}
			}
		}

		child1 := tctest.NS(t, ctx, "ns-child1.example", "192.0.2.90", hook("child1", true))
		child2 := tctest.NS(t, ctx, "ns-child2.example", "192.0.2.91", hook("child2", false))

		tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})
		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{child1, child2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z, err := zone.New("example")
		if err != nil {
			t.Fatalf("zone new: %v", err)
		}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC11(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "child1", "child2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec11: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS11_INCONSISTENT_SIGNED_ZONE", "DS11_NS_WITH_UNSIGNED_ZONE", "DS11_NS_WITH_SIGNED_ZONE")
	})
}

func TestDNSSEC11InconsistentDS(t *testing.T) {
	ctx := tctest.Context(t)

	ds := tctest.DSRR("example", 12345, 8, 1, "DEADBEEF")

	nsWithDS := tctest.NS(t, ctx, "ns1.example", "192.0.2.80", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})
	nsWithoutDS := tctest.NS(t, ctx, "ns2.example", "192.0.2.81", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, nil)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{nsWithDS, nsWithoutDS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC11(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec11: %v", err)
	}
	tctest.RequireTags(t, entries, "DS11_INCONSISTENT_DS", "DS11_PARENT_WITHOUT_DS", "DS11_PARENT_WITH_DS")
}

func TestDNSSEC11DSButUnsignedZone(t *testing.T) {
	ctx := tctest.Context(t)

	ds := tctest.DSRR("example", 54321, 8, 1, "FEEDBEEF")

	parentNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.82", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "nschild.example", "192.0.2.83", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return dnskeyPacket(q.Name, nil)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC11(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec11: %v", err)
	}
	tctest.RequireTags(t, entries, "DS11_DS_BUT_UNSIGNED_ZONE")
}

// signedChildDNSKEY answers a DNSKEY query with the key and an RRSIG covering
// it, the state a validating resolver needs.
func signedChildDNSKEY(name string, key *dns.DNSKEY) packet.Packet {
	sig := rrsigRecord(name, dns.TypeDNSKEY, 12345,
		time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())
	keyCopy := *key
	return answerPacket(name, dns.TypeDNSKEY, &keyCopy, sig)
}

// A child that publishes DNSKEYs but signs nothing is unsigned, so a DS at the
// parent is an error, not a consistently signed zone.
func TestDNSSEC11DSButUnsignedDNSKEYWithoutRRSIG(t *testing.T) {
	ctx := tctest.Context(t)

	ds := tctest.DSRR("example", 54321, 8, 1, "FEEDBEEF")
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	parentNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.82", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})

	var mu sync.Mutex
	var dnskeyDO []bool

	childNS := tctest.NS(t, ctx, "nschild.example", "192.0.2.83", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			mu.Lock()
			dnskeyDO = append(dnskeyDO, q.Opts != nil && q.Opts.DNSSEC != nil && *q.Opts.DNSSEC)
			mu.Unlock()
			return dnskeyPacket(q.Name, key)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC11(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec11: %v", err)
	}

	tctest.RequireTags(t, entries, "DS11_DS_BUT_UNSIGNED_ZONE")
	tctest.RequireNoTag(t, entries, "DS11_CONSISTENT_SIGNED")

	// Without the DO bit the missing RRSIG cannot be observed at all.
	mu.Lock()
	defer mu.Unlock()
	if len(dnskeyDO) == 0 {
		t.Fatalf("expected at least one child DNSKEY query")
	}
	for i, withDO := range dnskeyDO {
		if !withDO {
			t.Fatalf("child DNSKEY query %d was sent without the DO bit", i)
		}
	}
}

// The mirror image: keys plus a covering RRSIG is the only signed state.
func TestDNSSEC11ConsistentSignedRequiresDNSKEYRRSIG(t *testing.T) {
	ctx := tctest.Context(t)

	ds := tctest.DSRR("example", 54321, 8, 1, "FEEDBEEF")
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	parentNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.82", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "nschild.example", "192.0.2.83", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return signedChildDNSKEY(q.Name, key)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC11(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec11: %v", err)
	}

	tctest.RequireTags(t, entries, "DS11_CONSISTENT_SIGNED")
	tctest.RequireNoTag(t, entries, "DS11_DS_BUT_UNSIGNED_ZONE")
}

// One server signs, the other only publishes keys: the unsigned list must name
// the unsigned server and nothing else.
func TestDNSSEC11InconsistentSignedKeysWithoutRRSIGOnOneServer(t *testing.T) {
	ctx := tctest.Context(t)

	ds := tctest.DSRR("example", 54321, 8, 1, "FEEDBEEF")
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	parentNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.82", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})
	signedNS := tctest.NS(t, ctx, "ns-signed.example", "192.0.2.84", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return signedChildDNSKEY(q.Name, key)
		default:
			return packet.Packet{}
		}
	})
	keysOnlyNS := tctest.NS(t, ctx, "ns-keysonly.example", "192.0.2.85", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{signedNS, keysOnlyNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC11(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec11: %v", err)
	}

	tctest.RequireTags(t, entries, "DS11_INCONSISTENT_SIGNED_ZONE")
	unsigned := tctest.RequireTag(t, entries, "DS11_NS_WITH_UNSIGNED_ZONE")
	if got := tctest.Strings(t, unsigned.Args, "addresses"); !slices.Equal(got, []string{"192.0.2.85"}) {
		t.Fatalf("unexpected unsigned addresses: %v", got)
	}
	signed := tctest.RequireTag(t, entries, "DS11_NS_WITH_SIGNED_ZONE")
	if got := tctest.Strings(t, signed.Args, "addresses"); !slices.Equal(got, []string{"192.0.2.84"}) {
		t.Fatalf("unexpected signed addresses: %v", got)
	}
}

// An RRSIG in the answer that covers another type does not sign the DNSKEY
// RRset, matching how DNSSEC07 reads the same response.
func TestDNSSEC11RRSIGCoveringOtherTypeIsUnsigned(t *testing.T) {
	ctx := tctest.Context(t)

	ds := tctest.DSRR("example", 54321, 8, 1, "FEEDBEEF")
	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))

	parentNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.82", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "nschild.example", "192.0.2.83", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			sig := rrsigRecord(q.Name, dns.TypeSOA, 12345,
				time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix())
			keyCopy := *key
			return answerPacket(q.Name, dns.TypeDNSKEY, &keyCopy, sig)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC11(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec11: %v", err)
	}

	tctest.RequireTags(t, entries, "DS11_DS_BUT_UNSIGNED_ZONE")
	tctest.RequireNoTag(t, entries, "DS11_CONSISTENT_SIGNED")
}

func TestDNSSEC13AlgoNotSigned(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	nsRR := &dns.NS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	nsRR.Ns = "ns1.example."

	makeRRSIG := func(owner string, typeCovered uint16) *dns.RRSIG {
		rr := &dns.RRSIG{Hdr: dns.Header{Name: dnsutil.Fqdn(owner), Class: dns.ClassINET, TTL: 60}}
		rr.TypeCovered = typeCovered
		rr.Algorithm = 13
		rr.Inception = 1
		rr.Expiration = 2
		rr.KeyTag = 12345
		rr.SignerName = dnsutil.Fqdn(owner)
		return rr
	}

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.90", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, makeRRSIG(q.Name, dns.TypeDNSKEY))
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name), makeRRSIG(q.Name, dns.TypeSOA))
		case "NS":
			return answerPacket(q.Name, dns.TypeNS, nsRR, makeRRSIG(q.Name, dns.TypeNS))
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC13(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec13: %v", err)
	}
	tctest.RequireTags(t, entries, "DS13_ALGO_NOT_SIGNED_DNSKEY", "DS13_ALGO_NOT_SIGNED_SOA", "DS13_ALGO_NOT_SIGNED_NS")
}

func TestDNSSEC13ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		now := time.Now().UTC()
		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
		keySig := rrsigRecord("example", dns.TypeDNSKEY, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())

		soaSig := rrsigRecord("example", dns.TypeSOA, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())
		soaSig.Algorithm = 13
		nsSig := rrsigRecord("example", dns.TypeNS, key.KeyTag(), now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())
		nsSig.Algorithm = 13

		nsRR := &dns.NS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		nsRR.Ns = dnsutil.Fqdn("ns.example")

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "DNSKEY":
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeDNSKEY, key, keySig)
				case "SOA":
					return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name), soaSig)
				case "NS":
					return answerPacket(q.Name, dns.TypeNS, nsRR, nsSig)
				default:
					return packet.Packet{}
				}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.121", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.122", hook("ns2"))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns1, ns2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC13(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec13: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS13_ALGO_NOT_SIGNED_SOA", "DS13_ALGO_NOT_SIGNED_NS")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS13_ALGO_NOT_SIGNED_SOA" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS13_ALGO_NOT_SIGNED_SOA")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.121;192.0.2.122" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

func TestDNSSEC14KeySizeSmallerThanRec(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8)
	if _, err := key.Generate(1024); err != nil {
		t.Fatalf("generate key: %v", err)
	}

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.91", func(q tctest.Query) packet.Packet {
		if q.Type == "DNSKEY" {
			return dnskeyPacket(q.Name, key)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC14(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec14: %v", err)
	}
	tctest.RequireTags(t, entries, "DNSKEY_SMALLER_THAN_REC")
}

// A key under another owner is not sized as a key of the zone.
func TestDNSSEC14IgnoresForeignOwnerKey(t *testing.T) {
	ctx := tctest.Context(t)

	key, _ := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	small := tctest.DNSKEYRR(".", 8)
	if _, err := small.Generate(1024); err != nil {
		t.Fatalf("generate key: %v", err)
	}

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.92", func(q tctest.Query) packet.Packet {
		if q.Type == "DNSKEY" {
			return answerPacket(q.Name, dns.TypeDNSKEY, key, small)
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	entries, err := DNSSEC14(ctx, &zone.Zone{Name: dnsname.New("example")})
	if err != nil {
		t.Fatalf("dnssec14: %v", err)
	}
	tctest.RequireTags(t, entries, "KEY_SIZE_OK")
	tctest.RequireNoTag(t, entries, "DNSKEY_SMALLER_THAN_REC")
}

// A public exponent above 2^31-1 is reported; the usual 65537 is not.
func TestDNSSEC14RSAExponentLarge(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  *dns.DNSKEY
		want bool
	}{
		{"lv KSK 2^32+1", lvLargeExponentKSK("example"), true},
		{"65537", tctest.DNSKEYRR("example", 8, tctest.PublicKey(dnstest.LBKSK3842)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			ns := tctest.NS(t, ctx, "ns1.example", "198.51.100.9", func(q tctest.Query) packet.Packet {
				if q.Type == "DNSKEY" {
					return dnskeyPacket(q.Name, tc.key)
				}
				return packet.Packet{}
			})
			tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})
			tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return nil, nil
			})
			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC14(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec14: %v", err)
			}
			if !tc.want {
				tctest.RequireNoTag(t, entries, "DNSKEY_RSA_EXPONENT_LARGE")
				return
			}
			tctest.RequireTags(t, entries, "DNSKEY_RSA_EXPONENT_LARGE")
			if got := tctest.First(entries, "DNSKEY_RSA_EXPONENT_LARGE").Args["exponent_bits"]; got != 33 {
				t.Errorf("exponent_bits = %v, want 33", got)
			}
		})
	}
}

func TestDNSSEC14KeySizeOK(t *testing.T) {
	ecdsa := tctest.DNSKEYRR("example", 13)
	if _, err := ecdsa.Generate(256); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	for _, tc := range []struct {
		name string
		key  *dns.DNSKEY
		want bool
	}{
		{"rsa 2048", tctest.DNSKEYRR("example", 8, tctest.PublicKey(dnstest.LBKSK3842)), true},
		{"ecdsa p256", ecdsa, true},
		{"rsa exponent large", lvLargeExponentKSK("example"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			ns := tctest.NS(t, ctx, "ns1.example", "198.51.100.9", func(q tctest.Query) packet.Packet {
				if q.Type == "DNSKEY" {
					return dnskeyPacket(q.Name, tc.key)
				}
				return packet.Packet{}
			})
			tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})
			tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return nil, nil
			})
			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC14(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec14: %v", err)
			}
			if got := tctest.Has(entries, "KEY_SIZE_OK"); got != tc.want {
				t.Fatalf("KEY_SIZE_OK emitted = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestDNSSEC14ParallelDNSKEYQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8)
		if _, err := key.Generate(1024); err != nil {
			t.Fatalf("generate key: %v", err)
		}

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				gate.Arrive(id)
				return dnskeyPacket(q.Name, key)
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.131", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.132", hook("ns2"))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns1, ns2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC14(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec14: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DNSKEY_SMALLER_THAN_REC")
	})
}

func TestDNSSEC14ArgsSplit(t *testing.T) {
	cases := []struct {
		name         string
		ip           string
		handler      tctest.Handler
		ipv4Disabled bool
		wantTag      string
	}{
		{name: "NoResponse", ip: "192.0.2.141", wantTag: "NO_RESPONSE"},
		{
			name: "NoResponseDNSKEY",
			ip:   "192.0.2.142",
			handler: func(q tctest.Query) packet.Packet {
				if q.Type == "DNSKEY" {
					return answerPacket(q.Name, dns.TypeDNSKEY)
				}
				return packet.Packet{}
			},
			wantTag: "NO_RESPONSE_DNSKEY",
		},
		{name: "IPv4Disabled", ip: "192.0.2.143", ipv4Disabled: true, wantTag: "IPV4_DISABLED"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)

			if tc.ipv4Disabled {
				profile.Effective().Net.IPv4 = false
			}

			ns := tctest.NS(t, ctx, "ns1.example", tc.ip, tc.handler)
			tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})
			tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return nil, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC14(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec14: %v", err)
			}
			entry := tctest.RequireTag(t, entries, tc.wantTag)
			tctest.RequireArgShape(t, entry, tctest.ArgShape{NS: "ns1.example", Address: tc.ip})
		})
	}
}

func TestDNSSEC15NoCDSCDNSKEY(t *testing.T) {
	ctx := tctest.Context(t)

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.92", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC15(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec15: %v", err)
	}
	tctest.RequireTags(t, entries, "DS15_NO_CDS_CDNSKEY")
}

func TestDNSSEC15ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		cds.KeyTag = 12345
		cds.Algorithm = 8
		cds.DigestType = 2
		cds.Digest = "DEADBEEF"

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "CDS":
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeCDS, cds)
				case "CDNSKEY":
					return answerPacket(q.Name, dns.TypeCDNSKEY)
				default:
					return packet.Packet{}
				}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.231", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.232", hook("ns2"))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns1, ns2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC15(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec15: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS15_HAS_CDS_NO_CDNSKEY")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS15_HAS_CDS_NO_CDNSKEY" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS15_HAS_CDS_NO_CDNSKEY")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.231;192.0.2.232" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

// RFC 9975 digest-type filter: a CDS whose digest type is not MUST in IANA's
// "Implement for DNSSEC Delegation" column must not join the cross-server
// consistency check. NS1 publishes SHA-256 (MUST) and SHA-1 (MUST NOT), NS2
// only SHA-256, so the raw RRsets differ but the MUST-only views match and
// DS15_INCONSISTENT_CDS must not fire.
func TestDNSSEC15IgnoresNonMUSTCDSDigest(t *testing.T) {
	ctx := tctest.Context(t)

	cdsSHA256 := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdsSHA256.KeyTag = 12345
	cdsSHA256.Algorithm = 8
	cdsSHA256.DigestType = 2
	cdsSHA256.Digest = "DEADBEEF"

	cdsSHA1 := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdsSHA1.KeyTag = 12345
	cdsSHA1.Algorithm = 8
	cdsSHA1.DigestType = 1
	cdsSHA1.Digest = "ABCD"

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.241", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cdsSHA256, cdsSHA1)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		}
		return packet.Packet{}
	})

	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.242", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cdsSHA256)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1, ns2}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC15(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec15: %v", err)
	}
	tctest.RequireNoTag(t, entries, "DS15_INCONSISTENT_CDS")
	// The filter only silences the false-positive ERROR. The operator still
	// needs to know they published an inert record, so the NOTICE must fire,
	// and it must name the IP of the server that returned the SHA-1 CDS.
	notice := tctest.RequireTag(t, entries, "DS15_CDS_NON_MUST_DIGEST")
	gotAddresses, ok := notice.Args["addresses"].([]string)
	if !ok {
		t.Fatalf("DS15_CDS_NON_MUST_DIGEST addresses arg has unexpected type: %#v", notice.Args["addresses"])
	}
	if want := []string{"192.0.2.241"}; len(gotAddresses) != 1 || gotAddresses[0] != want[0] {
		t.Fatalf("DS15_CDS_NON_MUST_DIGEST addresses=%v, want %v (only NS1 published SHA-1)", gotAddresses, want)
	}
}

// TestDNSSEC15InconsistencyOnMUSTCDSDigest is the counterpart of
// TestDNSSEC15IgnoresNonMUSTCDSDigest. When two servers diverge on a CDS
// record that uses a MUST digest type, the filter must not mask the
// divergence: DS15_INCONSISTENT_CDS is still required.
func TestDNSSEC15InconsistencyOnMUSTCDSDigest(t *testing.T) {
	ctx := tctest.Context(t)

	cdsA := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdsA.KeyTag = 12345
	cdsA.Algorithm = 8
	cdsA.DigestType = 2
	cdsA.Digest = "DEADBEEF"

	cdsB := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdsB.KeyTag = 12345
	cdsB.Algorithm = 8
	cdsB.DigestType = 2
	cdsB.Digest = "CAFEBABE"

	ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.243", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cdsA)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		}
		return packet.Packet{}
	})

	ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.244", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cdsB)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns1, ns2}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC15(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec15: %v", err)
	}
	tctest.RequireTags(t, entries, "DS15_INCONSISTENT_CDS")
}

// TestDNSSEC15MismatchOnAlgorithmDifference verifies that the CDS/CDNSKEY
// cross-RRset match requires algorithm equality as well as key-tag
// equality. RFC 9975 talks in terms of the underlying key; two records
// that share a key tag but use different DNSSEC algorithms are not the
// same key. Before this fix the keytag-only match silently treated them
// as paired and did not emit DS15_MISMATCH_CDS_CDNSKEY.
func TestDNSSEC15MismatchOnAlgorithmDifference(t *testing.T) {
	ctx := tctest.Context(t)

	cdnskey := &dns.CDNSKEY{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdnskey.Flags = dns.FlagZONE
	cdnskey.Protocol = 3
	cdnskey.Algorithm = 13
	cdnskey.PublicKey = "AwEAAc=="

	cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cds.KeyTag = cdnskey.KeyTag()
	cds.Algorithm = 8
	cds.DigestType = 2
	cds.Digest = "DEADBEEF"

	if cds.Algorithm == cdnskey.Algorithm {
		t.Fatalf("test setup invalid: CDS and CDNSKEY must have differing algorithms")
	}

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.245", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cds)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey)
		}
		return packet.Packet{}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC15(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec15: %v", err)
	}
	tctest.RequireTags(t, entries, "DS15_MISMATCH_CDS_CDNSKEY")
}

func TestDNSSEC16CDSWithoutDNSKEY(t *testing.T) {
	ctx := tctest.Context(t)

	cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cds.KeyTag = 12345
	cds.Algorithm = 8
	cds.DigestType = 1
	cds.Digest = "DEADBEEF"

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.93", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cds)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC16(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec16: %v", err)
	}
	tctest.RequireTags(t, entries, "DS16_CDS_WITHOUT_DNSKEY")
}

func TestDNSSEC16InvalidRRSIGReason(t *testing.T) {
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	keySig := tctest.Sign(t, key, signer, dns.TypeDNSKEY, []dns.RR{key})
	rr := ds24CDS(t, "example", key)
	for _, tc := range reasonCases(t, key, signer, dns.TypeCDS, []dns.RR{rr}) {
		t.Run(tc.reason, func(t *testing.T) {
			ctx := tctest.Context(t)
			ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.96", func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "CDS":
					return answerPacket(q.Name, dns.TypeCDS, rr, tc.sig)
				case "DNSKEY":
					return answerPacket(q.Name, dns.TypeDNSKEY, key, keySig)
				default:
					return packet.Packet{}
				}
			})
			tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})
			tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return nil, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC16(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec16: %v", err)
			}
			requireReason(t, entries, "DS16_CDS_INVALID_RRSIG", tc)
		})
	}
}

// A CDS signed by a key under another owner is signed by an unknown key.
func TestDNSSEC16ForeignOwnerKeySignsCDS(t *testing.T) {
	ctx := tctest.Context(t)

	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	keySig := tctest.Sign(t, key, signer, dns.TypeDNSKEY, []dns.RR{key})
	other, otherSigner := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	planted := underRoot(other)
	rr := ds24CDS(t, "example", key)
	sig := tctest.Sign(t, planted, otherSigner, dns.TypeCDS, []dns.RR{rr})

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.98", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, rr, sig)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, planted, keySig)
		default:
			return packet.Packet{}
		}
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	entries, err := DNSSEC16(ctx, &zone.Zone{Name: dnsname.New("example")})
	if err != nil {
		t.Fatalf("dnssec16: %v", err)
	}
	tctest.RequireTags(t, entries, "DS16_CDS_SIGNED_BY_UNKNOWN_DNSKEY")
}

func TestDNSSEC16ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		cds.KeyTag = 12345
		cds.Algorithm = 8
		cds.DigestType = 2
		cds.Digest = "DEADBEEF"

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "CDS":
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeCDS, cds)
				case "DNSKEY":
					return answerPacket(q.Name, dns.TypeDNSKEY)
				default:
					return packet.Packet{}
				}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.241", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.242", hook("ns2"))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns1, ns2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC16(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec16: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS16_CDS_WITHOUT_DNSKEY")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS16_CDS_WITHOUT_DNSKEY" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS16_CDS_WITHOUT_DNSKEY")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.241;192.0.2.242" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

func TestDNSSEC17CDNSKEYWithoutDNSKEY(t *testing.T) {
	ctx := tctest.Context(t)

	cdnskey := &dns.CDNSKEY{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdnskey.Flags = dns.FlagZONE
	cdnskey.Protocol = 3
	cdnskey.Algorithm = 8
	cdnskey.PublicKey = "AwEAAc=="

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.94", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC17(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec17: %v", err)
	}
	tctest.RequireTags(t, entries, "DS17_CDNSKEY_WITHOUT_DNSKEY")
}

func TestDNSSEC17InvalidRRSIGReason(t *testing.T) {
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	keySig := tctest.Sign(t, key, signer, dns.TypeDNSKEY, []dns.RR{key})
	rr := ds24CDNSKEY("example", key)
	for _, tc := range reasonCases(t, key, signer, dns.TypeCDNSKEY, []dns.RR{rr}) {
		t.Run(tc.reason, func(t *testing.T) {
			ctx := tctest.Context(t)
			ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.97", func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "CDNSKEY":
					return answerPacket(q.Name, dns.TypeCDNSKEY, rr, tc.sig)
				case "DNSKEY":
					return answerPacket(q.Name, dns.TypeDNSKEY, key, keySig)
				default:
					return packet.Packet{}
				}
			})
			tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})
			tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return nil, nil
			})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC17(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec17: %v", err)
			}
			requireReason(t, entries, "DS17_CDNSKEY_INVALID_RRSIG", tc)
		})
	}
}

// A CDNSKEY signed by a key under another owner is signed by an unknown key.
func TestDNSSEC17ForeignOwnerKeySignsCDNSKEY(t *testing.T) {
	ctx := tctest.Context(t)

	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	keySig := tctest.Sign(t, key, signer, dns.TypeDNSKEY, []dns.RR{key})
	other, otherSigner := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256, tctest.SEP())
	planted := underRoot(other)
	rr := ds24CDNSKEY("example", key)
	sig := tctest.Sign(t, planted, otherSigner, dns.TypeCDNSKEY, []dns.RR{rr})

	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.99", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY, rr, sig)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, planted, keySig)
		default:
			return packet.Packet{}
		}
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	entries, err := DNSSEC17(ctx, &zone.Zone{Name: dnsname.New("example")})
	if err != nil {
		t.Fatalf("dnssec17: %v", err)
	}
	tctest.RequireTags(t, entries, "DS17_CDNSKEY_SIGNED_BY_UNKNOWN_DNSKEY")
}

func TestDNSSEC17ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		cdnskey := &dns.CDNSKEY{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		cdnskey.Flags = dns.FlagZONE | dns.FlagSEP
		cdnskey.Protocol = 3
		cdnskey.Algorithm = 8
		cdnskey.PublicKey = "AwEAAc=="

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "CDNSKEY":
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey)
				case "DNSKEY":
					return answerPacket(q.Name, dns.TypeDNSKEY)
				default:
					return packet.Packet{}
				}
			}
		}

		ns1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.243", hook("ns1"))
		ns2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.244", hook("ns2"))

		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{ns1, ns2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC17(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec17: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS17_CDNSKEY_WITHOUT_DNSKEY")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS17_CDNSKEY_WITHOUT_DNSKEY" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS17_CDNSKEY_WITHOUT_DNSKEY")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.243;192.0.2.244" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

func TestDNSSEC18NoMatchRRSIGDS(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	keytag := key.KeyTag()

	ds := tctest.DSRR("example", keytag, 8, 1, "DEADBEEF")

	cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cds.KeyTag = keytag
	cds.Algorithm = 8
	cds.DigestType = 1
	cds.Digest = "DEADBEEF"

	cdnskey := &dns.CDNSKEY{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdnskey.Flags = dns.FlagZONE
	cdnskey.Protocol = 3
	cdnskey.Algorithm = 8
	cdnskey.PublicKey = "AwEAAc=="

	badKeytag := keytag + 1
	cdsSig := rrsigRecord("example", dns.TypeCDS, badKeytag, 1, 2)
	cdnskeySig := rrsigRecord("example", dns.TypeCDNSKEY, badKeytag, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.95", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.96", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cds, cdsSig)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey, cdnskeySig)
		case "DNSKEY":
			return dnskeyPacket(q.Name, key)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{childNS}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_NO_MATCH_CDS_RRSIG_DS", "DS18_NO_MATCH_CDNSKEY_RRSIG_DS")
}

// A DS keytag carried only by a key under another owner names no key of the zone.
func TestDNSSEC18IgnoresForeignOwnerKey(t *testing.T) {
	ctx := tctest.Context(t)

	key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
	other := tctest.DNSKEYRR(".", 8, tctest.PublicKey("AwEAAg=="))
	otherTag := keyTag(other)
	ds := tctest.DSRR("example", otherTag, 8, 1, "DEADBEEF")

	cds := &dns.CDS{DS: *ds}
	cdnskey := ds24CDNSKEY("example", other)
	cdsSig := rrsigRecord("example", dns.TypeCDS, otherTag, 1, 2)
	cdnskeySig := rrsigRecord("example", dns.TypeCDNSKEY, otherTag, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.93", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS(q.Name, ds)
		}
		return packet.Packet{}
	})
	ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.94", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cds, cdsSig)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey, cdnskeySig)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, other)
		default:
			return packet.Packet{}
		}
	})
	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{ns}, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})

	entries, err := DNSSEC18(ctx, &zone.Zone{Name: dnsname.New("example")})
	if err != nil {
		t.Fatalf("dnssec18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_NO_MATCH_CDS_RRSIG_DS", "DS18_NO_MATCH_CDNSKEY_RRSIG_DS")
	tctest.RequireNoTag(t, entries, "DS18_MATCH_CDS_RRSIG_DS", "DS18_MATCH_CDNSKEY_RRSIG_DS")
}

func TestDNSSEC18ParallelQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := tctest.Context(t)

		profile.Effective().Resolver.Defaults.Parallel = 2

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
		keytag := key.KeyTag()

		ds := tctest.DSRR("example", keytag, 8, 1, "DEADBEEF")

		cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		cds.KeyTag = keytag
		cds.Algorithm = 8
		cds.DigestType = 1
		cds.Digest = "DEADBEEF"

		cdnskey := &dns.CDNSKEY{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		cdnskey.Flags = dns.FlagZONE
		cdnskey.Protocol = 3
		cdnskey.Algorithm = 8
		cdnskey.PublicKey = "AwEAAc=="

		badKeytag := keytag + 1
		cdsSig := rrsigRecord("example", dns.TypeCDS, badKeytag, 1, 2)
		cdnskeySig := rrsigRecord("example", dns.TypeCDNSKEY, badKeytag, 1, 2)

		parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.250", func(q tctest.Query) packet.Packet {
			if q.Type == "DS" {
				return dsPacketFromDS(q.Name, ds)
			}
			return packet.Packet{}
		})

		gate := tctest.NewGate()

		hook := func(id string) tctest.Handler {
			return func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "CDS":
					gate.Arrive(id)
					return answerPacket(q.Name, dns.TypeCDS, cds, cdsSig)
				case "CDNSKEY":
					return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey, cdnskeySig)
				case "DNSKEY":
					return dnskeyPacket(q.Name, key)
				default:
					return packet.Packet{}
				}
			}
		}

		child1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.251", hook("ns1"))
		child2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.252", hook("ns2"))

		tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{parentNS}, nil
		})
		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{child1, child2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}

		done := make(chan struct{})
		var entries []*logger.Entry
		var dsErr error
		go func() {
			entries, dsErr = DNSSEC18(ctx, &z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "ns1", "ns2")
		gate.Release()

		<-done
		if dsErr != nil {
			t.Fatalf("dnssec18: %v", dsErr)
		}

		tctest.RequireTags(t, entries, "DS18_NO_MATCH_CDS_RRSIG_DS", "DS18_NO_MATCH_CDNSKEY_RRSIG_DS")

		var gotAddresses []string
		for _, entry := range entries {
			if entry == nil || entry.Tag != "DS18_NO_MATCH_CDS_RRSIG_DS" {
				continue
			}
			if addresses, ok := entry.Args["addresses"].([]string); ok {
				gotAddresses = addresses
			}
			if _, ok := entry.Args["ns_ip_list"]; ok {
				t.Fatalf("legacy key ns_ip_list should not be present: %#v", entry.Args)
			}
			break
		}
		if len(gotAddresses) == 0 {
			t.Fatalf("expected addresses for DS18_NO_MATCH_CDS_RRSIG_DS")
		}
		if strings.Join(gotAddresses, ";") != "192.0.2.251;192.0.2.252" {
			t.Fatalf("expected deterministic addresses order, got %#v", gotAddresses)
		}
	})
}

func TestDNSSEC18ParallelOutputStable(t *testing.T) {

	runDNSSEC18 := func(parallel int) []*logger.Entry {
		profile.ResetEffective()
		if err := profile.Effective().Set("resolver.defaults.parallel", parallel); err != nil {
			t.Fatalf("set parallel: %v", err)
		}

		ctx := tctest.Context(t)

		key := tctest.DNSKEYRR("example", 8, tctest.PublicKey("AwEAAc=="))
		keytag := key.KeyTag()

		ds := tctest.DSRR("example", keytag, 8, 1, "DEADBEEF")

		cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		cds.KeyTag = keytag
		cds.Algorithm = 8
		cds.DigestType = 1
		cds.Digest = "DEADBEEF"

		cdnskey := &dns.CDNSKEY{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
		cdnskey.Flags = dns.FlagZONE
		cdnskey.Protocol = 3
		cdnskey.Algorithm = 8
		cdnskey.PublicKey = "AwEAAc=="

		badKeytag := keytag + 1
		cdsSig := rrsigRecord("example", dns.TypeCDS, badKeytag, 1, 2)
		cdnskeySig := rrsigRecord("example", dns.TypeCDNSKEY, badKeytag, 1, 2)

		parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.253", func(q tctest.Query) packet.Packet {
			if q.Type == "DS" {
				return dsPacketFromDS(q.Name, ds)
			}
			return packet.Packet{}
		})

		childHook := func(q tctest.Query) packet.Packet {
			switch q.Type {
			case "CDS":
				return answerPacket(q.Name, dns.TypeCDS, cds, cdsSig)
			case "CDNSKEY":
				return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey, cdnskeySig)
			case "DNSKEY":
				return dnskeyPacket(q.Name, key)
			default:
				return packet.Packet{}
			}
		}

		child1 := tctest.NS(t, ctx, "ns1.example", "192.0.2.254", childHook)
		child2 := tctest.NS(t, ctx, "ns2.example", "192.0.2.255", childHook)

		tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{parentNS}, nil
		})
		tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return []nameserver.Nameserver{child1, child2}, nil
		})
		tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
			return nil, nil
		})

		z := zone.Zone{Name: dnsname.New("example")}
		entries, err := DNSSEC18(ctx, &z)
		if err != nil {
			t.Fatalf("dnssec18: %v", err)
		}
		if !tctest.Has(entries, "DS18_NO_MATCH_CDS_RRSIG_DS") || !tctest.Has(entries, "DS18_NO_MATCH_CDNSKEY_RRSIG_DS") {
			t.Fatalf("expected no-match tags in dnssec18 output")
		}
		return entries
	}

	sequentialEntries := runDNSSEC18(1)
	parallelEntries := runDNSSEC18(2)

	sequentialNormalized := tctest.NormalizeStable(sequentialEntries)
	parallelNormalized := tctest.NormalizeStable(parallelEntries)
	if len(sequentialNormalized) != len(parallelNormalized) {
		t.Fatalf("entry count changed with parallelism: sequential=%v parallel=%v", sequentialNormalized, parallelNormalized)
	}
	for i := range sequentialNormalized {
		if sequentialNormalized[i] != parallelNormalized[i] {
			t.Fatalf("entry[%d] changed with parallelism: %q != %q", i, sequentialNormalized[i], parallelNormalized[i])
		}
	}
}

// ---- DNSSEC18 rollover-detection tests ----------------------------------------

// setDNSSEC18Mocks wires the three injectable function variables and returns a
// cleanup function.  Both glueNameservers and apexNameservers serve childNSs; parentNSs is
// served by parentApexNameservers.
func setDNSSEC18Mocks(
	t *testing.T,
	parentNSs []nameserver.Nameserver,
	childNSs []nameserver.Nameserver,
) {
	t.Helper()
	tctest.Stub(t, &parentApexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return parentNSs, nil
	})
	tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return childNSs, nil
	})
	tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	})
}

// makeSEPKey returns a DNSKEY with the zone and SEP flags set.
func makeSEPKey(owner string, pubKey string) *dns.DNSKEY {
	k := tctest.DNSKEYRR(owner, 8, tctest.SEP(), tctest.PublicKey(pubKey))
	return k
}

func TestDNSSEC18CDSMatchesDS(t *testing.T) {
	ctx := tctest.Context(t)

	key := makeSEPKey("example", "AwEAAc==")
	keytag := key.KeyTag()

	// DS and CDS have identical (KeyTag,Algorithm,DigestType,Digest) tuples.
	ds := tctest.DSRR("example", keytag, 8, 2, "DEADBEEF")

	cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cds.KeyTag = keytag
	cds.Algorithm = 8
	cds.DigestType = 2
	cds.Digest = "DEADBEEF"

	cdsSig := rrsigRecord("example", dns.TypeCDS, keytag, 1, 2)
	dnskeyRRSIG := rrsigRecord("example", dns.TypeDNSKEY, keytag, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.70", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS("example", ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.71", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cds, cdsSig)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY) // no CDNSKEY records
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, dnskeyRRSIG)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_CDS_MATCHES_DS")
	tctest.RequireNoTag(t, entries, "DS18_CDS_ROLLOVER_SIGNALED")
	e := tctest.First(entries, "DS18_CDS_MATCHES_DS")
	cdsKTs, ok := e.Args["cds_keytags"].([]uint16)
	if !ok || len(cdsKTs) != 1 || cdsKTs[0] != keytag {
		t.Errorf("expected cds_keytags=[%d], got %v", keytag, e.Args["cds_keytags"])
	}
	dsKTs, ok := e.Args["ds_keytags"].([]uint16)
	if !ok || len(dsKTs) != 1 || dsKTs[0] != keytag {
		t.Errorf("expected ds_keytags=[%d], got %v", keytag, e.Args["ds_keytags"])
	}
}

func TestDNSSEC18CDSRolloverSignaled(t *testing.T) {
	ctx := tctest.Context(t)

	key := makeSEPKey("example", "AwEAAc==")
	keytag := key.KeyTag()

	ds := tctest.DSRR("example", keytag, 8, 2, "AAAABBBB")

	// CDS has a different keytag/digest than the parent DS → rollover signaled.
	newKeytag := keytag + 1
	cds := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cds.KeyTag = newKeytag
	cds.Algorithm = 8
	cds.DigestType = 2
	cds.Digest = "CCCCDDDD"

	// RRSIG still signed by the current DS keytag (chain of trust intact).
	cdsSig := rrsigRecord("example", dns.TypeCDS, keytag, 1, 2)
	dnskeyRRSIG := rrsigRecord("example", dns.TypeDNSKEY, keytag, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.72", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS("example", ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.73", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cds, cdsSig)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, dnskeyRRSIG)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_CDS_ROLLOVER_SIGNALED")
	tctest.RequireNoTag(t, entries, "DS18_CDS_MATCHES_DS")
	// Verify keytag args are present and correct.
	e := tctest.First(entries, "DS18_CDS_ROLLOVER_SIGNALED")
	if e == nil {
		t.Fatal("no entry for DS18_CDS_ROLLOVER_SIGNALED")
	}
	cdsKTs, ok := e.Args["cds_keytags"].([]uint16)
	if !ok || len(cdsKTs) == 0 {
		t.Errorf("expected cds_keytags []uint16, got %T %v", e.Args["cds_keytags"], e.Args["cds_keytags"])
	}
	dsKTs, ok := e.Args["ds_keytags"].([]uint16)
	if !ok || len(dsKTs) == 0 {
		t.Errorf("expected ds_keytags []uint16, got %T %v", e.Args["ds_keytags"], e.Args["ds_keytags"])
	}
}

func TestDNSSEC18CDNSKEYMatchesDS(t *testing.T) {
	ctx := tctest.Context(t)

	// Use ToCDNSKEY so the digest computation is guaranteed to match ToDS.
	key := makeSEPKey("example", "AwEAAc==")
	keytag := key.KeyTag()
	parentDS := key.ToDS(dns.SHA256) // actual cryptographic hash

	cdnskey := key.ToCDNSKEY()

	cdnskeySig := rrsigRecord("example", dns.TypeCDNSKEY, keytag, 1, 2)
	dnskeyRRSIG := rrsigRecord("example", dns.TypeDNSKEY, keytag, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.74", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS("example", parentDS)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.75", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS) // no CDS
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey, cdnskeySig)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, dnskeyRRSIG)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_CDNSKEY_MATCHES_DS")
	tctest.RequireNoTag(t, entries, "DS18_CDNSKEY_ROLLOVER_SIGNALED")
	e := tctest.First(entries, "DS18_CDNSKEY_MATCHES_DS")
	cdnsKTs, ok := e.Args["cdnskey_keytags"].([]uint16)
	if !ok || len(cdnsKTs) != 1 || cdnsKTs[0] != keytag {
		t.Errorf("expected cdnskey_keytags=[%d], got %v", keytag, e.Args["cdnskey_keytags"])
	}
	dsKTs, ok := e.Args["ds_keytags"].([]uint16)
	if !ok || len(dsKTs) != 1 || dsKTs[0] != keytag {
		t.Errorf("expected ds_keytags=[%d], got %v", keytag, e.Args["ds_keytags"])
	}
}

func TestDNSSEC18CDNSKEYRolloverSignaled(t *testing.T) {
	ctx := tctest.Context(t)

	// key1 is the current KSK (DS at parent).
	key1 := makeSEPKey("example", "AwEAAc==")
	keytag1 := key1.KeyTag()
	parentDS := key1.ToDS(dns.SHA256)

	// key2 is the incoming KSK; CDNSKEY signals "install this instead".
	key2 := makeSEPKey("example", "AwEAAb0=")
	cdnskey2 := key2.ToCDNSKEY()

	// RRSIG still from key1 (current chain of trust).
	cdnskeySig := rrsigRecord("example", dns.TypeCDNSKEY, keytag1, 1, 2)
	dnskeyRRSIG := rrsigRecord("example", dns.TypeDNSKEY, keytag1, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.76", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS("example", parentDS)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.77", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY, cdnskey2, cdnskeySig)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key1, dnskeyRRSIG)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_CDNSKEY_ROLLOVER_SIGNALED")
	tctest.RequireNoTag(t, entries, "DS18_CDNSKEY_MATCHES_DS")
}

func TestDNSSEC18RolloverEvidence(t *testing.T) {
	// keyOld carries the DS at the parent; keyNew is the incoming SEP. Each case
	// publishes a different DNSKEY RRset and RRSIG set over the same pair.
	keyOld := makeSEPKey("example", "AwEAAc==")
	keyNew := makeSEPKey("example", "AwEAAb0=")
	keytagOld, keytagNew := keyOld.KeyTag(), keyNew.KeyTag()

	sigOld := rrsigRecord("example", dns.TypeDNSKEY, keytagOld, 1, 2)
	sigNew := rrsigRecord("example", dns.TypeDNSKEY, keytagNew, 1, 2)

	// want is one expected entry: the tag, its keytags count, and the exact
	// keytags where the case pins them.
	type want struct {
		tag     string
		count   int
		keytags []uint16
	}

	cases := []struct {
		name     string
		parentIP string
		childIP  string
		dnskeys  []dns.RR
		wants    []want
	}{
		{
			// Both keys published, only signed by the old one.
			name:     "MultiKSK",
			parentIP: "192.0.2.78",
			childIP:  "192.0.2.79",
			dnskeys:  []dns.RR{keyOld, keyNew, sigOld},
			wants: []want{
				{tag: "DS18_ROLLOVER_EVIDENCE_MULTI_KSK", count: 2},
				// keyNew has no DS, so DNSKEY_WITHOUT_DS also fires.
				{tag: "DS18_ROLLOVER_EVIDENCE_DNSKEY_WITHOUT_DS", count: 1, keytags: []uint16{keytagNew}},
			},
		},
		{
			// Both keys sign the DNSKEY RRset: classic double-signature phase.
			name:     "DoubleSig",
			parentIP: "192.0.2.80",
			childIP:  "192.0.2.81",
			dnskeys:  []dns.RR{keyOld, keyNew, sigOld, sigNew},
			wants:    []want{{tag: "DS18_ROLLOVER_EVIDENCE_DOUBLE_SIG", count: 2}},
		},
		{
			// Parent still has the DS but the old key left the DNSKEY RRset.
			name:     "DSWithoutDNSKEY",
			parentIP: "192.0.2.82",
			childIP:  "192.0.2.83",
			dnskeys:  []dns.RR{keyNew, sigNew},
			wants:    []want{{tag: "DS18_ROLLOVER_EVIDENCE_DS_WITHOUT_DNSKEY", count: 1, keytags: []uint16{keytagOld}}},
		},
		{
			// Both keys published, DS only for the old one.
			name:     "DNSKEYWithoutDS",
			parentIP: "192.0.2.84",
			childIP:  "192.0.2.85",
			dnskeys:  []dns.RR{keyOld, keyNew, sigOld},
			wants:    []want{{tag: "DS18_ROLLOVER_EVIDENCE_DNSKEY_WITHOUT_DS", count: 1, keytags: []uint16{keytagNew}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tctest.Context(t)

			ds := tctest.DSRR("example", keytagOld, 8, 2, "AABB")

			parentNS := tctest.NS(t, ctx, "pns1.example", tc.parentIP, func(q tctest.Query) packet.Packet {
				if q.Type == "DS" {
					return dsPacketFromDS("example", ds)
				}
				return packet.Packet{}
			})
			childNS := tctest.NS(t, ctx, "ns1.example", tc.childIP, func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "CDS":
					return answerPacket(q.Name, dns.TypeCDS)
				case "CDNSKEY":
					return answerPacket(q.Name, dns.TypeCDNSKEY)
				case "DNSKEY":
					return answerPacket(q.Name, dns.TypeDNSKEY, tc.dnskeys...)
				default:
					return packet.Packet{}
				}
			})

			setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

			z := zone.Zone{Name: dnsname.New("example")}
			entries, err := DNSSEC18(ctx, &z)
			if err != nil {
				t.Fatalf("DNSSEC18: %v", err)
			}
			for _, w := range tc.wants {
				e := tctest.RequireTag(t, entries, w.tag)
				kts, ok := e.Args["keytags"].([]uint16)
				if !ok || len(kts) != w.count {
					t.Errorf("expected %s keytags with %d entries, got %v", w.tag, w.count, e.Args["keytags"])
					continue
				}
				if w.keytags != nil && !slices.Equal(kts, w.keytags) {
					t.Errorf("expected %s keytags=%v, got %v", w.tag, w.keytags, kts)
				}
			}
		})
	}
}

func TestDNSSEC18NoCDSCDNSKEYButRolloverEvidence(t *testing.T) {
	ctx := tctest.Context(t)

	// No CDS/CDNSKEY published but multi-KSK is visible: on-demand publication model.
	key1 := makeSEPKey("example", "AwEAAc==")
	keytag1 := key1.KeyTag()
	key2 := makeSEPKey("example", "AwEAAb0=")

	ds := tctest.DSRR("example", keytag1, 8, 2, "AABB")

	dnskeyRRSIG := rrsigRecord("example", dns.TypeDNSKEY, keytag1, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.86", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS("example", ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.87", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key1, key2, dnskeyRRSIG)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_NO_CDS_CDNSKEY_BUT_ROLLOVER_EVIDENCE")
	// Underlying evidence that triggered the tag must also be present.
	tctest.RequireTags(t, entries, "DS18_ROLLOVER_EVIDENCE_MULTI_KSK")
}

// TestDNSSEC18CDSDeleteOnlySkipsContentComparison verifies that a CDS RRset
// containing only DELETE sentinels (Algorithm == 0) skips MATCHES_DS and
// ROLLOVER_SIGNALED in favour of DNSSEC16/17.
func TestDNSSEC18CDSDeleteOnlySkipsContentComparison(t *testing.T) {
	ctx := tctest.Context(t)

	key := makeSEPKey("example", "AwEAAc==")
	keytag := key.KeyTag()

	ds := tctest.DSRR("example", keytag, 8, 2, "DEADBEEF")

	// DELETE sentinel: Algorithm == 0 per RFC 8078.
	cdsDelete := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdsDelete.KeyTag = 0
	cdsDelete.Algorithm = 0
	cdsDelete.DigestType = 0
	cdsDelete.Digest = "00"

	cdsSig := rrsigRecord("example", dns.TypeCDS, keytag, 1, 2)
	dnskeyRRSIG := rrsigRecord("example", dns.TypeDNSKEY, keytag, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.88", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS("example", ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.89", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cdsDelete, cdsSig)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key, dnskeyRRSIG)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireNoTag(t, entries, "DS18_CDS_MATCHES_DS", "DS18_CDS_ROLLOVER_SIGNALED")
}

// TestDNSSEC18CDSBothOldAndNewKeyMidRollover verifies that a CDS RRset listing
// both the current DS keytag and an incoming keytag emits ROLLOVER_SIGNALED
// (the canonical bootstrap state).
func TestDNSSEC18CDSBothOldAndNewKeyMidRollover(t *testing.T) {
	ctx := tctest.Context(t)

	keyOld := makeSEPKey("example", "AwEAAc==")
	keytagOld := keyOld.KeyTag()
	keyNew := makeSEPKey("example", "AwEAAb0=")
	keytagNew := keyNew.KeyTag()

	ds := tctest.DSRR("example", keytagOld, 8, 2, "AABB")

	cdsOld := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdsOld.KeyTag = keytagOld
	cdsOld.Algorithm = 8
	cdsOld.DigestType = 2
	cdsOld.Digest = "AABB"

	cdsNew := &dns.CDS{Hdr: dns.Header{Name: dnsutil.Fqdn("example"), Class: dns.ClassINET, TTL: 60}}
	cdsNew.KeyTag = keytagNew
	cdsNew.Algorithm = 8
	cdsNew.DigestType = 2
	cdsNew.Digest = "CCDD"

	cdsSig := rrsigRecord("example", dns.TypeCDS, keytagOld, 1, 2)
	dnskeyRRSIG := rrsigRecord("example", dns.TypeDNSKEY, keytagOld, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.90", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return dsPacketFromDS("example", ds)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.91", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS, cdsOld, cdsNew, cdsSig)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, keyOld, keyNew, dnskeyRRSIG)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_CDS_ROLLOVER_SIGNALED")
	tctest.RequireNoTag(t, entries, "DS18_CDS_MATCHES_DS")
	e := tctest.First(entries, "DS18_CDS_ROLLOVER_SIGNALED")
	cdsKTs, _ := e.Args["cds_keytags"].([]uint16)
	if len(cdsKTs) != 2 {
		t.Errorf("expected 2 CDS keytags (old+new), got %v", cdsKTs)
	}
}

// TestDNSSEC18NoCDSCDNSKEYButOnlyDoubleSig verifies the umbrella tag fires when
// the only step-15 evidence is DOUBLE_SIG.
func TestDNSSEC18NoCDSCDNSKEYButOnlyDoubleSig(t *testing.T) {
	ctx := tctest.Context(t)

	// Both keys are SEP and both sign DNSKEY: DOUBLE_SIG fires.
	// Both keys are also covered by parent DS, so DNSKEY_WITHOUT_DS and
	// DS_WITHOUT_DNSKEY do NOT fire. MULTI_KSK fires too (two SEP keys).
	// To isolate DOUBLE_SIG as a contributor we still rely on rolloverEvidence
	// being any of {MULTI_KSK, DOUBLE_SIG, DS_WITHOUT_DNSKEY, DNSKEY_WITHOUT_DS}.
	// This test asserts the umbrella tag is present and DOUBLE_SIG is emitted.
	key1 := makeSEPKey("example", "AwEAAc==")
	keytag1 := key1.KeyTag()
	key2 := makeSEPKey("example", "AwEAAb0=")
	keytag2 := key2.KeyTag()

	ds1 := tctest.DSRR("example", keytag1, 8, 2, "AABB")

	ds2 := tctest.DSRR("example", keytag2, 8, 2, "CCDD")

	dnskeyRRSIG1 := rrsigRecord("example", dns.TypeDNSKEY, keytag1, 1, 2)
	dnskeyRRSIG2 := rrsigRecord("example", dns.TypeDNSKEY, keytag2, 1, 2)

	parentNS := tctest.NS(t, ctx, "pns1.example", "192.0.2.92", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" {
			return answerPacket(q.Name, dns.TypeDS, ds1, ds2)
		}
		return packet.Packet{}
	})
	childNS := tctest.NS(t, ctx, "ns1.example", "192.0.2.93", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "CDS":
			return answerPacket(q.Name, dns.TypeCDS)
		case "CDNSKEY":
			return answerPacket(q.Name, dns.TypeCDNSKEY)
		case "DNSKEY":
			return answerPacket(q.Name, dns.TypeDNSKEY, key1, key2, dnskeyRRSIG1, dnskeyRRSIG2)
		default:
			return packet.Packet{}
		}
	})

	setDNSSEC18Mocks(t, []nameserver.Nameserver{parentNS}, []nameserver.Nameserver{childNS})

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := DNSSEC18(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC18: %v", err)
	}
	tctest.RequireTags(t, entries, "DS18_NO_CDS_CDNSKEY_BUT_ROLLOVER_EVIDENCE", "DS18_ROLLOVER_EVIDENCE_DOUBLE_SIG")
	// Both keys are in DS, so these orphan tags must NOT fire.
	tctest.RequireNoTag(t, entries, "DS18_ROLLOVER_EVIDENCE_DNSKEY_WITHOUT_DS", "DS18_ROLLOVER_EVIDENCE_DS_WITHOUT_DNSKEY")
}

func TestDNSSEC19CleanZone(t *testing.T) {
	ctx := tctest.Context(t)

	if err := profile.Effective().Set("badkeys.path", filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("set badkeys.path: %v", err)
	}

	tctest.NS(t, ctx, "ns1.example", "192.0.2.201", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name:       dnsname.New("ns1.example"),
			Address:    netip.MustParseAddr("192.0.2.201"),
			HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC19(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec19: %v", err)
	}

	tctest.RequireTags(t, entries, "DS19_KEY_OK", "DS19_BLOCKLIST_NOT_FOUND")
}

func TestDNSSEC19ReadsBlocklistThroughContextLoader(t *testing.T) {
	key := dnssec19P256Key("example")
	dir := t.TempDir()
	writeDNSSEC19BlocklistFixture(t, dir, key.Algorithm, key.PublicKey, 7, "unit-blocklist")
	if err := profile.Effective().Set("badkeys.path", dir); err != nil {
		t.Fatalf("set badkeys.path: %v", err)
	}
	loader := new(badkeys.Loader)
	if _, err := loader.Load(dir); err != nil {
		t.Fatalf("preload: %v", err)
	}
	// Same size and time, no entries: only the loader's copy still lists the key.
	path := filepath.Join(dir, "blocklist.dat")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if err := os.WriteFile(path, make([]byte, info.Size()), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	ctx := badkeys.WithLoader(tctest.Context(t), loader)

	tctest.NS(t, ctx, "ns1.example", "192.0.2.203", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
	})
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name:       dnsname.New("ns1.example"),
			Address:    netip.MustParseAddr("192.0.2.203"),
			HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC19(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec19: %v", err)
	}
	tctest.RequireTags(t, entries, "DS19_BADKEY_BLOCKLIST")
}

func TestDNSSEC19BlocklistedKey(t *testing.T) {
	ctx := tctest.Context(t)

	key := dnssec19P256Key("example")
	dir := t.TempDir()
	writeDNSSEC19BlocklistFixture(t, dir, key.Algorithm, key.PublicKey, 7, "unit-blocklist")
	if err := profile.Effective().Set("badkeys.path", dir); err != nil {
		t.Fatalf("set badkeys.path: %v", err)
	}

	tctest.NS(t, ctx, "ns1.example", "192.0.2.202", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name:       dnsname.New("ns1.example"),
			Address:    netip.MustParseAddr("192.0.2.202"),
			HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC19(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec19: %v", err)
	}

	tctest.RequireTags(t, entries, "DS19_BADKEY_BLOCKLIST")
	tctest.RequireNoTag(t, entries, "DS19_KEY_OK", "DS19_BLOCKLIST_NOT_FOUND")

	blocklisted := tctest.RequireTag(t, entries, "DS19_BADKEY_BLOCKLIST")
	if got, _ := blocklisted.Args["blocklist_name"].(string); got != "unit-blocklist" {
		t.Fatalf("unexpected blocklist_name: got %q want %q", got, "unit-blocklist")
	}
}

func TestDNSSEC19NoDNSKEY(t *testing.T) {
	ctx := tctest.Context(t)

	if err := profile.Effective().Set("badkeys.path", filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("set badkeys.path: %v", err)
	}

	tctest.NS(t, ctx, "ns1.example", "192.0.2.203", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, nil)
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name:       dnsname.New("ns1.example"),
			Address:    netip.MustParseAddr("192.0.2.203"),
			HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC19(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec19: %v", err)
	}

	tctest.RequireTags(t, entries, "DS19_NO_DNSKEY")
	tctest.RequireNoTag(t, entries, "DS19_NO_RESPONSE")
}

func TestDNSSEC19NoResponse(t *testing.T) {
	ctx := tctest.Context(t)

	if err := profile.Effective().Set("badkeys.path", filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("set badkeys.path: %v", err)
	}

	tctest.NS(t, ctx, "ns1.example", "192.0.2.204", func(q tctest.Query) packet.Packet {
		return packet.Packet{}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name:       dnsname.New("ns1.example"),
			Address:    netip.MustParseAddr("192.0.2.204"),
			HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC19(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec19: %v", err)
	}

	tctest.RequireTags(t, entries, "DS19_NO_RESPONSE")
	tctest.RequireNoTag(t, entries, "DS19_NO_DNSKEY")
}

func TestDNSSEC19TransportDisabled(t *testing.T) {
	ctx := tctest.Context(t)

	if err := profile.Effective().Set("net.ipv4", false); err != nil {
		t.Fatalf("set net.ipv4: %v", err)
	}
	if err := profile.Effective().Set("badkeys.path", filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("set badkeys.path: %v", err)
	}

	tctest.NS(t, ctx, "ns1.example", "192.0.2.205", func(q tctest.Query) packet.Packet {
		if q.Type != "DNSKEY" {
			return packet.Packet{}
		}
		return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name:       dnsname.New("ns1.example"),
			Address:    netip.MustParseAddr("192.0.2.205"),
			HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC19(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec19: %v", err)
	}

	tctest.RequireTags(t, entries, "IPV4_DISABLED")
}

// RSA moduli that each trigger one badkeys check, hex encoded.
const (
	dnssec19FermatN       = "ea24cb608de13557ba9e581e92c5c2452800e957fc27719c51d6e5e0cf08ec0c431533ae968a66d48252200d4ec93c2270fce6a2c94d780b1bf9bbae3fad3889e33e32748430e682df092d676df87539f4869efda42ba738d9c9560b2b65e6877ec49be20ec33f01c0769f44f978b4e8599c143437a66ab9c492863a5f2aa69d"
	dnssec19SmallFactorsN = "285f5f09b38d6a998935567cc0c25d8be818426c69142cf6c0b4a3cfb0421fee49ac6d3d65706f39026023c1f973b08735b7fc0b545d78f40bdff4e20901f5791dfdfd3935c0ce15d98bffc9a3820a7664c1c01ddbe2d59c507650918be0ba50d07ec8781af1cce3232bb440b5666b7473f26cb6073c3a2bc29d5a3cefc5db7"
	dnssec19PatternN      = "b14c3db07cd3067db53a155ee5b8c5f4f54dc954c972a21825cb0a0aa36179b8b1650196bb359037aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaea3adbc6470b3fd2c0f9f0e6c518111509b47a6f02f3fe853789fd268886fb39901d3cc4e238e778c1770d38f21322a4414413b4dee63a4299be89d367e3cbc746c20d6498cb"
	dnssec19ROCAN         = "7d12998bbf6752b494947fb98be7c472e33923b8dde8937a52b67b4b46ee7f71993677162eb9170f404c5cbbd2b256bb9c9e809c9f11a7134af6116cda04219dce34853c2dd353ca26364de98a7064e6d5ea2b0bfe8a1e23d022ef3b715052122a05a76bf20762f1ac55b638e9153e3e1655a27eb7d6fb48f6096c75cdc88293ef7ec521bfb2ec906410e868d7dbd716f30482f008fb04f9818edaf"
	dnssec19SoundN        = "6d98eaa945de464387ad0aea857c6c98bc8dad91ea77b924aa8bd5a713db04348a20aec98884ea375164dab7a1ac21db53592bd80f391eb436d2fa706068cf521ade134f27cdfc29454a204da61f6c36c680eb7bf46c35004f13a11f9d993fcacc58bfe9f199504e7d898ecbce73522e23184e2fad0625dbddbef08d9c2dbbd5"
	dnssec19SmallDN       = "cdec712893e6e0e7f7a4f567d0eed420c2d1753bf53d94e536be1fe893da5164a0ae6287e08be416afdfba68694139066f92d3ad0461d549e350dd469bd95c92659a4c3fc19a2bdcaff8461a1a7eb74bcb736861c1cd574184c7f697d4491c24fccb089a2a0e08b76c1d3d01f8d1c30fbd6fbd1cec2ba4fa806c5c5cf0dd2e3f"
	dnssec19SmallDE       = "c9e987ac0c187c242f608654df9c8dd2d6b76e0bf6f3fc4a0e21b4a569696c1bd1a70d3c1ad1b2220aa87ad71f62a9c8ec7fc93b77ba6ce868f2e25b3166bf188da6b61f48883cde3e844f10e2445e0dfebd2425cc5a45b3f29d5fc6995660378e43feb4caa18874c06031f5e4a6c6380b42229d8563dfbd70e44bb5a7c5588d"
)

// dnssec19RSAKey builds an RSA DNSKEY in the RFC 3110 section 2 wire format.
func dnssec19RSAKey(t *testing.T, owner, modulusHex, exponentHex string) *dns.DNSKEY {
	t.Helper()

	n, ok := new(big.Int).SetString(modulusHex, 16)
	if !ok {
		t.Fatalf("parse modulus %q", modulusHex)
	}
	e, ok := new(big.Int).SetString(exponentHex, 16)
	if !ok {
		t.Fatalf("parse exponent %q", exponentHex)
	}

	eb := e.Bytes()
	var wire []byte
	if len(eb) < 256 {
		wire = append(wire, byte(len(eb)))
	} else {
		wire = append(wire, 0, byte(len(eb)>>8), byte(len(eb)))
	}
	wire = append(wire, eb...)
	wire = append(wire, n.Bytes()...)

	return tctest.DNSKEYRR(owner, dns.RSASHA256, tctest.PublicKey(base64.StdEncoding.EncodeToString(wire)))
}

func TestDNSSEC19WeakRSAKeys(t *testing.T) {
	keyOK := []string{"DS19_KEY_OK"}
	tests := []struct {
		name     string
		modulus  string
		exponent string
		tag      string
		wantNo   []string
	}{
		{name: "close primes", modulus: dnssec19FermatN, exponent: "010001", tag: "DS19_BADKEY_FERMAT", wantNo: keyOK},
		{name: "small factors", modulus: dnssec19SmallFactorsN, exponent: "010001", tag: "DS19_BADKEY_SMALL_FACTORS", wantNo: keyOK},
		{name: "repeated bytes", modulus: dnssec19PatternN, exponent: "010001", tag: "DS19_BADKEY_PATTERN", wantNo: keyOK},
		{name: "roca fingerprint", modulus: dnssec19ROCAN, exponent: "010001", tag: "DS19_BADKEY_ROCA", wantNo: keyOK},
		{name: "exponent below three", modulus: dnssec19SoundN, exponent: "01", tag: "DS19_BADKEY_RSA_INVALID", wantNo: keyOK},
		{name: "small private exponent", modulus: dnssec19SmallDN, exponent: dnssec19SmallDE, tag: "DS19_BADKEY_SMALL_D", wantNo: keyOK},
		{name: "sound key", modulus: dnssec19SoundN, exponent: "010001", tag: "DS19_KEY_OK", wantNo: []string{
			"DS19_BADKEY_FERMAT", "DS19_BADKEY_PATTERN", "DS19_BADKEY_ROCA",
			"DS19_BADKEY_RSA_INVALID", "DS19_BADKEY_SMALL_FACTORS", "DS19_BADKEY_SMALL_D"}},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tctest.Context(t)
			addr := netip.AddrFrom4([4]byte{192, 0, 2, byte(210 + i)})

			if err := profile.Effective().Set("badkeys.path", filepath.Join(t.TempDir(), "missing")); err != nil {
				t.Fatalf("set badkeys.path: %v", err)
			}

			tctest.NS(t, ctx, "ns1.example", addr.String(), func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				return dnskeyPacket(q.Name, dnssec19RSAKey(t, q.Name, tt.modulus, tt.exponent))
			})

			tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
				return tctest.NSItems("ns1.example/" + addr.String()), nil
			})
			tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
				return nil, nil
			})

			z, err := zone.New("example")
			if err != nil {
				t.Fatalf("zone new: %v", err)
			}
			entries, err := DNSSEC19(ctx, &z)
			if err != nil {
				t.Fatalf("dnssec19: %v", err)
			}

			tctest.RequireNoTag(t, entries, tt.wantNo...)

			finding := tctest.RequireTag(t, entries, tt.tag)
			if got, _ := finding.Args["algo_num"].(uint8); got != dns.RSASHA256 {
				t.Errorf("algo_num = %v, want %d", finding.Args["algo_num"], dns.RSASHA256)
			}
			if tt.tag == "DS19_BADKEY_RSA_INVALID" {
				if got, _ := finding.Args["subtest"].(string); got != "invalid_params" {
					t.Errorf("subtest = %q, want %q", got, "invalid_params")
				}
			}
		})
	}
}

// dnssec19P256Keys builds n ECDSA P-256 DNSKEYs whose public keys start with the octets 1 to n.
func dnssec19P256Keys(owner string, n int) []dns.RR {
	keys := make([]dns.RR, 0, n)
	for i := range n {
		pub := bytes.Repeat([]byte{0x11}, 64)
		pub[0] = byte(i + 1)
		keys = append(keys, tctest.DNSKEYRR(owner, dns.ECDSAP256SHA256, tctest.PublicKey(base64.StdEncoding.EncodeToString(pub))))
	}
	return keys
}

// countChecked records the first public key octet of each key the badkeys checks run on, through the seam.
func countChecked(t *testing.T) func() []byte {
	t.Helper()
	var mu sync.Mutex
	var checked []byte
	tctest.Stub(t, &checkDNSKEY, func(algo uint8, keyData []byte, bl *badkeys.Blocklist) ([]badkeys.Finding, error) {
		mu.Lock()
		checked = append(checked, keyData[0])
		mu.Unlock()
		return badkeys.CheckDNSKEY(algo, keyData, bl)
	})
	return func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(checked)
	}
}

// dnssec19Run runs DNSSEC19 on example against one stub nameserver per address, each answering with keys.
func dnssec19Run(t *testing.T, ctx context.Context, keys func(owner string) []dns.RR, addrs ...string) []*logger.Entry {
	t.Helper()
	if err := profile.Effective().Set("badkeys.path", filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Fatalf("set badkeys.path: %v", err)
	}
	var specs []string
	for i, addr := range addrs {
		name := fmt.Sprintf("ns%d.example", i+1)
		tctest.NS(t, ctx, name, addr, func(q tctest.Query) packet.Packet {
			if q.Type != "DNSKEY" {
				return packet.Packet{}
			}
			return answerPacket(q.Name, dns.TypeDNSKEY, keys(q.Name)...)
		})
		specs = append(specs, name+"/"+addr)
	}
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems(specs...), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})
	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC19(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec19: %v", err)
	}
	return entries
}

func TestDNSSEC19RSAKeyOver4096Bits(t *testing.T) {
	badkeyTags := []string{"DS19_BADKEY_BLOCKLIST", "DS19_BADKEY_FERMAT", "DS19_BADKEY_PATTERN",
		"DS19_BADKEY_ROCA", "DS19_BADKEY_RSA_INVALID", "DS19_BADKEY_SMALL_FACTORS", "DS19_BADKEY_SMALL_D"}
	cases := []struct {
		name     string
		modulus  string
		exponent string
		addr     string
		want     string
	}{
		{"modulus over 4096 bits is skipped", strings.Repeat("ff", 513), "010001", "192.0.2.230", ""},
		{"exponent over 4096 bits and the modulus is invalid", dnssec19SoundN, strings.Repeat("ff", 513), "192.0.2.236", "DS19_BADKEY_RSA_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := dnssec19Run(t, tctest.Context(t), func(owner string) []dns.RR {
				return []dns.RR{dnssec19RSAKey(t, owner, tc.modulus, tc.exponent), dnssec19P256Key(owner)}
			}, tc.addr)

			tctest.RequireNoTag(t, entries, slices.DeleteFunc(slices.Clone(badkeyTags), func(tag string) bool { return tag == tc.want })...)
			if tc.want != "" {
				tctest.RequireCount(t, entries, tc.want, 1)
			}
			tctest.RequireCount(t, entries, "DS19_KEY_OK", 1)
			if got := tctest.RequireTag(t, entries, "DS19_KEY_OK").Args["algo_num"]; got != dns.ECDSAP256SHA256 {
				t.Errorf("DS19_KEY_OK algo_num = %v, want %d", got, dns.ECDSAP256SHA256)
			}
		})
	}
}

func TestDNSSEC19ChecksSixteenKeysPerAnswer(t *testing.T) {
	first16 := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	cases := []struct {
		name  string
		keys  int
		addr  string
		limit bool
	}{
		{"sixteen keys", 16, "192.0.2.231", false},
		{"seventeen keys", 17, "192.0.2.232", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checked := countChecked(t)
			log := logger.New()
			ctx := logger.WithContext(tctest.Context(t), log)

			entries := dnssec19Run(t, ctx, func(owner string) []dns.RR { return dnssec19P256Keys(owner, tc.keys) }, tc.addr)

			if got := checked(); !slices.Equal(got, first16) {
				t.Errorf("keys checked = %v, want %v", got, first16)
			}
			tctest.RequireTags(t, entries, "DS19_KEY_OK")
			if tc.limit {
				tctest.RequireLimit(t, log.Entries(), "DNSSEC19", "keys_per_answer", 16, 17)
			} else {
				tctest.RequireNoTag(t, log.Entries(), "LIMIT_REACHED")
			}
		})
	}
}

func TestDNSSEC19ChecksEachKeyOncePerRun(t *testing.T) {
	checked := countChecked(t)

	entries := dnssec19Run(t, tctest.Context(t), func(owner string) []dns.RR { return dnssec19P256Keys(owner, 2) },
		"192.0.2.233", "192.0.2.234", "192.0.2.235")

	got := checked()
	slices.Sort(got)
	if !slices.Equal(got, []byte{1, 2}) {
		t.Errorf("keys checked = %v, want [1 2]", got)
	}
	tctest.RequireCount(t, entries, "DS19_KEY_OK", 2)
	for _, entry := range tctest.All(entries, "DS19_KEY_OK") {
		if servers := tctest.Servers(t, entry.Args["servers"]); len(servers) != 3 {
			t.Errorf("DS19_KEY_OK servers = %v, want 3", servers)
		}
	}
}

func dsPacket(owner string, keytag uint16, algo uint8, digestType uint8) packet.Packet {
	return dsPacketFromDS(owner, tctest.DSRR(owner, keytag, algo, digestType, "DEADBEEF"))
}

func dsPacketFromDS(owner string, ds *dns.DS) packet.Packet {
	opts := []tctest.MsgOpt{tctest.Question(owner, dns.TypeDS), tctest.Secure()}
	if ds != nil {
		opts = append(opts, tctest.Answers(ds))
	}
	return tctest.Response(opts...)
}

func dnskeyPacket(owner string, key *dns.DNSKEY) packet.Packet {
	opts := []tctest.MsgOpt{tctest.Question(owner, dns.TypeDNSKEY), tctest.Secure()}
	if key != nil {
		// Clone so each caller gets its own copy; DNSKEY.KeyTag() lazily
		// writes a cached field, which races with Len() when callers share
		// the same pointer across goroutines.
		keyCopy := *key
		opts = append(opts, tctest.Answers(&keyCopy))
	}
	return tctest.Response(opts...)
}

// nsecPacket is the one NSEC reply built without the DNSSEC response bits.
func nsecPacket(owner string) packet.Packet {
	return tctest.Response(tctest.Question(owner, dns.TypeNSEC))
}

func nsec3Packet(owner string, nsec3 *dns.NSEC3) packet.Packet {
	opts := []tctest.MsgOpt{tctest.Question(owner, dns.TypeNSEC), tctest.Secure()}
	if nsec3 != nil {
		opts = append(opts, tctest.Authority(nsec3))
	}
	return tctest.Response(opts...)
}

func rrsigRecord(owner string, typeCovered uint16, keytag uint16, inception int64, expiration int64) *dns.RRSIG {
	return tctest.RRSIGRR(owner, typeCovered, tctest.SigAlgo(dns.RSASHA256),
		tctest.KeyTag(keytag), tctest.Inception(time.Unix(inception, 0)),
		tctest.Expiration(time.Unix(expiration, 0)))
}

// reasonCase is an RRSIG that does not verify and the reason its finding carries.
type reasonCase struct {
	reason string
	sig    *dns.RRSIG
}

// reasonCases signs rrset with key as the root wildcard and with a tampered signature.
func reasonCases(t *testing.T, key *dns.DNSKEY, signer crypto.Signer, typeCovered uint16, rrset []dns.RR, opts ...tctest.SigOpt) []reasonCase {
	t.Helper()
	tampered := tctest.Sign(t, key, signer, typeCovered, rrset, opts...)
	tampered.OrigTTL++
	return []reasonCase{
		{"labels", tctest.SignWildcard(t, key, signer, typeCovered, rrset, 0, opts...)},
		{"signature", tampered},
	}
}

// requireReason asserts one tag finding with the keytag and reason of tc.
func requireReason(t *testing.T, entries []*logger.Entry, tag string, tc reasonCase) {
	t.Helper()
	tctest.RequireCount(t, entries, tag, 1)
	entry := tctest.RequireTag(t, entries, tag)
	tctest.RequireArg(t, entry, "reason", tc.reason)
	if entry.Args["keytag"] != tc.sig.KeyTag {
		t.Fatalf("keytag = %#v, want %d", entry.Args["keytag"], tc.sig.KeyTag)
	}
}

// nsecRecord builds an NSEC at owner with the given type bitmap and the minimal next owner.
func nsecRecord(owner string, types ...uint16) *dns.NSEC {
	rr := &dns.NSEC{Hdr: dns.Header{Name: dnsutil.Fqdn(owner), Class: dns.ClassINET, TTL: 60}}
	rr.NextDomain = "\\000." + dnsutil.Fqdn(owner)
	rr.TypeBitMap = types
	return rr
}

// nsec3At builds an NSEC3 owned by owner, claiming the given salt and iterations.
func nsec3At(owner string, salt string, iterations uint16, types ...uint16) *dns.NSEC3 {
	rr := &dns.NSEC3{Hdr: dns.Header{Name: dnsutil.Fqdn(owner), Class: dns.ClassINET, TTL: 60}}
	rr.Hash = dns.SHA1
	rr.Iterations = iterations
	rr.Salt = salt
	rr.SaltLength = uint8(len(salt) / 2)
	rr.TypeBitMap = types
	return rr
}

// nsec3Record builds the NSEC3 owned by the unsalted hash of name in zoneName.
func nsec3Record(name string, zoneName string, types ...uint16) *dns.NSEC3 {
	return nsec3At(dnsutil.NSEC3Name(dnsutil.Fqdn(name), "", 0)+"."+zoneName, "", 0, types...)
}

// nsec3Span builds an unsalted NSEC3 in zoneName spanning the hashes from to next.
func nsec3Span(zoneName string, from string, next string, flags uint8) *dns.NSEC3 {
	rr := nsec3At(from+"."+zoneName, "", 0, dns.TypeNS, dns.TypeDS, dns.TypeRRSIG)
	rr.Flags = flags
	rr.HashLength = 20
	rr.NextDomain = next
	return rr
}

func answerPacket(owner string, qtype uint16, answers ...dns.RR) packet.Packet {
	return tctest.Response(tctest.Question(owner, qtype), tctest.Secure(),
		tctest.Answers(answers...))
}

func soaRecord(owner string) *dns.SOA {
	return tctest.SOARR(owner, tctest.MName("ns1.example"),
		tctest.RName("hostmaster.example"), tctest.SOATimers(60, 60, 60, 60))
}

func dnssec19P256Key(owner string) *dns.DNSKEY {
	key := tctest.DNSKEYRR(owner, dns.ECDSAP256SHA256, tctest.PublicKey("GojIhhXUN/u4v54ZQqGSnyhWJwaubCvTmeexv7bR6edbkrSqQpF64cYbcB7wNcP+e+MAnLr+Wi9xMWyQLc8NAA=="))
	return key
}

// --- DNSSEC20 tests ---

func TestDNSSEC20BitmapOK(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.NS(t, ctx, "ns1.example", "192.0.2.201", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
		case "NSEC":
			nsecRR := &dns.NSEC{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			nsecRR.NextDomain = "\\000." + dnsutil.Fqdn(q.Name)
			nsecRR.TypeBitMap = []uint16{dns.TypeA, dns.TypeNS, dns.TypeSOA, dns.TypeAAAA, dns.TypeRRSIG, dns.TypeNSEC, dns.TypeDNSKEY}
			return answerPacket(q.Name, dns.TypeNSEC, nsecRR)
		case "A":
			aRR := &dns.A{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			aRR.Addr = netip.MustParseAddr("192.0.2.1")
			return answerPacket(q.Name, dns.TypeA, aRR)
		case "AAAA":
			aaaaRR := &dns.AAAA{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			aaaaRR.Addr = netip.MustParseAddr("2001:db8::1")
			return answerPacket(q.Name, dns.TypeAAAA, aaaaRR)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name: dnsname.New("ns1.example"), Address: netip.MustParseAddr("192.0.2.201"), HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC20(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec20: %v", err)
	}

	tctest.RequireTags(t, entries, "DS20_BITMAP_OK")
	tctest.RequireNoTag(t, entries, "DS20_NSEC_BITMAP_MISMATCHES_RRTYPE")
}

func TestDNSSEC20NSECSubsetBitmap(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.NS(t, ctx, "ns1.example", "192.0.2.201", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
		case "NSEC":
			nsecRR := &dns.NSEC{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			nsecRR.NextDomain = "\\000." + dnsutil.Fqdn(q.Name)
			nsecRR.TypeBitMap = []uint16{dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeNSEC, dns.TypeDNSKEY}
			return answerPacket(q.Name, dns.TypeNSEC, nsecRR)
		case "A":
			aRR := &dns.A{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			aRR.Addr = netip.MustParseAddr("3.13.31.214")
			return answerPacket(q.Name, dns.TypeA, aRR)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name: dnsname.New("ns1.example"), Address: netip.MustParseAddr("192.0.2.201"), HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC20(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec20: %v", err)
	}

	entry := tctest.RequireTag(t, entries, "DS20_NSEC_BITMAP_MISMATCHES_RRTYPE")
	if entry == nil {
		t.Fatal("missing DS20_NSEC_BITMAP_MISMATCHES_RRTYPE entry")
	}
	if rrtype, _ := entry.Args["query_type"].(string); rrtype != "A" {
		t.Fatalf("expected rrtype=A, got %q", rrtype)
	}
	tctest.RequireNoTag(t, entries, "DS20_BITMAP_OK")
}

// runDS20 runs DNSSEC20 on zoneName with ns1.example/192.0.2.201 as its only delegated nameserver.
func runDS20(t *testing.T, ctx context.Context, zoneName string) []*logger.Entry {
	t.Helper()
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.example/192.0.2.201"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})
	z, err := zone.New(zoneName)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC20(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec20: %v", err)
	}
	return entries
}

func TestDNSSEC20ParentSideNSECIgnored(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.NS(t, ctx, "ns1.example", "192.0.2.201", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
		case "NSEC":
			// The parent zone answers with its delegation NSEC.
			nsecRR := nsecRecord(q.Name, dns.TypeNS, dns.TypeDS, dns.TypeRRSIG, dns.TypeNSEC)
			nsecRR.NextDomain = "child-b.example."
			return answerPacket(q.Name, dns.TypeNSEC, nsecRR, tctest.RRSIGRR(q.Name, dns.TypeNSEC, tctest.Signer("example")))
		case "NSEC3PARAM":
			nsecRR := nsecRecord(q.Name, dns.TypeA, dns.TypeNS, dns.TypeSOA, dns.TypeAAAA, dns.TypeRRSIG, dns.TypeNSEC, dns.TypeDNSKEY)
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC3PARAM), tctest.Secure(),
				tctest.Authority(soaRecord(q.Name), nsecRR, tctest.RRSIGRR(q.Name, dns.TypeNSEC)))
		case "A":
			return answerPacket(q.Name, dns.TypeA, tctest.ARR(q.Name, "192.0.2.1"))
		case "AAAA":
			return answerPacket(q.Name, dns.TypeAAAA, tctest.AAAARR(q.Name, "2001:db8::1"))
		default:
			return packet.Packet{}
		}
	})

	entries := runDS20(t, ctx, "child.example")
	tctest.RequireTags(t, entries, "DS20_BITMAP_OK")
	tctest.RequireNoTag(t, entries, "DS20_NSEC_BITMAP_MISMATCHES_RRTYPE", "DS20_NO_BITMAP")
}

func TestDNSSEC20ParentSideNSEC3Ignored(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.NS(t, ctx, "ns1.example", "192.0.2.201", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
		case "NSEC":
			// The parent zone answers NODATA with the NSEC3 matching the delegation name.
			nsec3RR := nsec3Record("child.example", "example", dns.TypeNS, dns.TypeDS, dns.TypeRRSIG)
			return tctest.Response(tctest.Question(q.Name, dns.TypeNSEC), tctest.Secure(),
				tctest.Authority(soaRecord("example"), nsec3RR, tctest.RRSIGRR(nsec3RR.Hdr.Name, dns.TypeNSEC3, tctest.Signer("example"))))
		case "A":
			return answerPacket(q.Name, dns.TypeA, tctest.ARR(q.Name, "192.0.2.1"))
		default:
			return packet.Packet{}
		}
	})

	entries := runDS20(t, ctx, "child.example")
	tctest.RequireTags(t, entries, "DS20_NO_BITMAP")
	tctest.RequireNoTag(t, entries, "DS20_NSEC3_BITMAP_MISMATCHES_RRTYPE", "DS20_BITMAP_OK")
}

func TestDNSSEC20NSEC3SubsetBitmap(t *testing.T) {
	ctx := tctest.Context(t)

	// Build an NSEC3 record whose owner hash matches the apex.
	apexHash := dnsutil.NSEC3Name("example.", "", 0)
	nsec3Owner := apexHash + ".example."

	tctest.NS(t, ctx, "ns1.example", "192.0.2.201", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
		case "NSEC":
			// NSEC3 zone: return NSEC3 in authority section (NODATA).
			nsec3RR := &dns.NSEC3{Hdr: dns.Header{Name: nsec3Owner, Class: dns.ClassINET, TTL: 60}}
			nsec3RR.Hash = dns.SHA1
			nsec3RR.Iterations = 0
			nsec3RR.Salt = ""
			nsec3RR.TypeBitMap = []uint16{dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeDNSKEY, dns.TypeNSEC3PARAM}
			return nsec3Packet(q.Name, nsec3RR)
		case "A":
			aRR := &dns.A{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			aRR.Addr = netip.MustParseAddr("3.13.31.214")
			return answerPacket(q.Name, dns.TypeA, aRR)
		case "AAAA":
			aaaaRR := &dns.AAAA{Hdr: dns.Header{Name: dnsutil.Fqdn(q.Name), Class: dns.ClassINET, TTL: 60}}
			aaaaRR.Addr = netip.MustParseAddr("2001:db8::1")
			return answerPacket(q.Name, dns.TypeAAAA, aaaaRR)
		default:
			return packet.Packet{}
		}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name: dnsname.New("ns1.example"), Address: netip.MustParseAddr("192.0.2.201"), HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC20(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec20: %v", err)
	}

	tctest.RequireTags(t, entries, "DS20_NSEC3_BITMAP_MISMATCHES_RRTYPE")
	// Both A and AAAA should be missing from the bitmap.
	count := 0
	for _, e := range entries {
		if e != nil && e.Tag == "DS20_NSEC3_BITMAP_MISMATCHES_RRTYPE" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("expected 2 NSEC3 mismatch tags (A and AAAA), got %d", count)
	}
}

func TestDNSSEC20NoDNSSEC(t *testing.T) {
	ctx := tctest.Context(t)

	tctest.NS(t, ctx, "ns1.example", "192.0.2.201", func(q tctest.Query) packet.Packet {
		return packet.Packet{}
	})

	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{{
			Name: dnsname.New("ns1.example"), Address: netip.MustParseAddr("192.0.2.201"), HasAddress: true,
		}}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC20(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec20: %v", err)
	}

	tctest.RequireTags(t, entries, "DS20_NO_DNSSEC")
}

func writeDNSSEC19BlocklistFixture(t *testing.T, dir string, algo uint8, publicKey string, sourceID byte, sourceName string) {
	t.Helper()

	keyData, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKey))
	if err != nil {
		t.Fatalf("decode DNSKEY public key: %v", err)
	}
	parsed, err := badkeys.ParseDNSKEY(algo, keyData)
	if err != nil {
		t.Fatalf("parse DNSKEY for blocklist fixture: %v", err)
	}

	hash := badkeys.BKHASH120(parsed.Val)
	entry := append(append([]byte{}, hash[:]...), sourceID)

	if err := os.WriteFile(filepath.Join(dir, "blocklist.dat"), entry, 0o644); err != nil {
		t.Fatalf("write blocklist.dat: %v", err)
	}

	meta := map[string]any{
		"blocklists": []map[string]any{
			{
				"id":   int(sourceID),
				"name": sourceName,
			},
		},
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal badkeysdata.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "badkeysdata.json"), raw, 0o644); err != nil {
		t.Fatalf("write badkeysdata.json: %v", err)
	}
}

// --- DNSSEC21 tests ---

type dnssec21Fixture struct {
	parentName string
	childName  string
	parentKey  *dns.DNSKEY
	parentPriv crypto.PrivateKey
	childDS    *dns.DS
}

func newDNSSEC21Fixture(t *testing.T) dnssec21Fixture {
	t.Helper()
	parentName := "parent"
	childName := "child.parent"

	key := tctest.DNSKEYRR(parentName, dns.RSASHA256, tctest.SEP(), tctest.KeyTTL(3600))
	priv, err := key.Generate(1024)
	if err != nil {
		t.Fatalf("generate parent key: %v", err)
	}

	childKey := tctest.DNSKEYRR(childName, dns.RSASHA256, tctest.SEP(), tctest.KeyTTL(3600), tctest.PublicKey("AwEAAc=="))
	ds := childKey.ToDS(dns.SHA256)
	if ds == nil {
		t.Fatalf("child DS is nil")
	}

	return dnssec21Fixture{
		parentName: parentName,
		childName:  childName,
		parentKey:  key,
		parentPriv: priv,
		childDS:    ds,
	}
}

func (f dnssec21Fixture) signedDSResponse(t *testing.T, sigKey *dns.DNSKEY, sigPriv crypto.PrivateKey) packet.Packet {
	t.Helper()
	return f.signedDSResponseForcedKeytag(t, sigKey, sigPriv, 0)
}

func (f dnssec21Fixture) unsignedDSResponse() packet.Packet {
	ds := *f.childDS
	return tctest.Response(tctest.Question(f.childName, dns.TypeDS), tctest.Secure(),
		tctest.Answers(&ds))
}

func (f dnssec21Fixture) parentDNSKEYResponse(keys ...*dns.DNSKEY) packet.Packet {
	answers := make([]dns.RR, 0, len(keys))
	for _, k := range keys {
		copyKey := *k
		answers = append(answers, &copyKey)
	}
	return tctest.Response(tctest.Question(f.parentName, dns.TypeDNSKEY), tctest.Secure(),
		tctest.Answers(answers...))
}

func (f dnssec21Fixture) emptyDNSKEYResponse() packet.Packet {
	return tctest.Response(tctest.Question(f.parentName, dns.TypeDNSKEY), tctest.Secure())
}

func (f dnssec21Fixture) emptyDSResponse() packet.Packet {
	return tctest.Response(tctest.Question(f.childName, dns.TypeDS), tctest.Secure())
}

func (f dnssec21Fixture) installMocks(t *testing.T, parentNS nameserver.Nameserver) {
	t.Helper()
	parentZone, err := zone.New(f.parentName)
	if err != nil {
		t.Fatalf("parent zone new: %v", err)
	}
	tctest.Stub(t, &zoneParent, func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return &parentZone, nil
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return []nameserver.Nameserver{parentNS}, nil
	})
}

func TestDNSSEC21Verified(t *testing.T) {
	ctx := tctest.Context(t)

	f := newDNSSEC21Fixture(t)
	dsResp := f.signedDSResponse(t, f.parentKey, f.parentPriv)
	dnskeyResp := f.parentDNSKEYResponse(f.parentKey)

	parentNS := tctest.NS(t, ctx, "ns1.parent", "192.0.2.221", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DS":
			return dsResp
		case "DNSKEY":
			return dnskeyResp
		}
		return packet.Packet{}
	})
	f.installMocks(t, parentNS)

	z, err := zone.New(f.childName)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC21(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC21: %v", err)
	}
	tctest.RequireTags(t, entries, "DS21_DS_RRSIG_VERIFIED")
	for _, badTag := range []string{"DS21_DS_RRSIG_NOT_VERIFIABLE", "DS21_DS_RRSIG_NOT_VALID_BY_DNSKEY", "DS21_NO_DS_RRSIG", "DS21_PARENT_DNSKEY_MISSING"} {
		tctest.RequireNoTag(t, entries, badTag)
	}
}

func TestDNSSEC21RRSIGNotVerifiable(t *testing.T) {
	ctx := tctest.Context(t)

	f := newDNSSEC21Fixture(t)
	// Sign the DS RRset with a key that is NOT published at the parent.
	otherKey := tctest.DNSKEYRR(f.parentName, dns.RSASHA256, tctest.SEP(), tctest.KeyTTL(3600))
	otherPriv, err := otherKey.Generate(1024)
	if err != nil {
		t.Fatalf("generate impostor key: %v", err)
	}

	// Force the impostor RRSIG to claim a keytag that DOES exist at the parent,
	// so the testcase reaches signature verification (instead of NO_DNSKEY_FOR_DS_RRSIG).
	dsResp := f.signedDSResponseForcedKeytag(t, otherKey, otherPriv, f.parentKey.KeyTag())
	dnskeyResp := f.parentDNSKEYResponse(f.parentKey)

	parentNS := tctest.NS(t, ctx, "ns1.parent", "192.0.2.222", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DS":
			return dsResp
		case "DNSKEY":
			return dnskeyResp
		}
		return packet.Packet{}
	})
	f.installMocks(t, parentNS)

	z, err := zone.New(f.childName)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC21(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC21: %v", err)
	}
	tctest.RequireTags(t, entries, "DS21_DS_RRSIG_NOT_VALID_BY_DNSKEY", "DS21_DS_RRSIG_NOT_VERIFIABLE")
	tctest.RequireNoTag(t, entries, "DS21_DS_RRSIG_VERIFIED")
}

func TestDNSSEC21NotValidReason(t *testing.T) {
	f := newDNSSEC21Fixture(t)
	key, signer := tctest.SignedKey(t, f.parentName, dns.ECDSAP256SHA256, tctest.SEP())
	for _, tc := range reasonCases(t, key, signer, dns.TypeDS, []dns.RR{f.childDS}) {
		t.Run(tc.reason, func(t *testing.T) {
			ctx := tctest.Context(t)
			dsResp := tctest.Response(tctest.Question(f.childName, dns.TypeDS), tctest.Secure(), tctest.Answers(f.childDS, tc.sig))
			parentNS := tctest.NS(t, ctx, "ns1.parent", "192.0.2.224", func(q tctest.Query) packet.Packet {
				switch q.Type {
				case "DS":
					return dsResp
				case "DNSKEY":
					return f.parentDNSKEYResponse(key)
				}
				return packet.Packet{}
			})
			f.installMocks(t, parentNS)

			z, err := zone.New(f.childName)
			if err != nil {
				t.Fatalf("zone new: %v", err)
			}
			entries, err := DNSSEC21(ctx, &z)
			if err != nil {
				t.Fatalf("DNSSEC21: %v", err)
			}
			requireReason(t, entries, "DS21_DS_RRSIG_NOT_VALID_BY_DNSKEY", tc)
		})
	}
}

func TestDNSSEC21NoParentDNSKEY(t *testing.T) {
	ctx := tctest.Context(t)

	f := newDNSSEC21Fixture(t)
	dsResp := f.signedDSResponse(t, f.parentKey, f.parentPriv)
	emptyDNSKEY := f.emptyDNSKEYResponse()

	parentNS := tctest.NS(t, ctx, "ns1.parent", "192.0.2.223", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DS":
			return dsResp
		case "DNSKEY":
			return emptyDNSKEY
		}
		return packet.Packet{}
	})
	f.installMocks(t, parentNS)

	z, err := zone.New(f.childName)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC21(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC21: %v", err)
	}
	tctest.RequireTags(t, entries, "DS21_PARENT_DNSKEY_MISSING")
	tctest.RequireNoTag(t, entries, "DS21_DS_RRSIG_VERIFIED")
}

func TestDNSSEC21NoDSRRSIG(t *testing.T) {
	ctx := tctest.Context(t)

	f := newDNSSEC21Fixture(t)
	parentNS := tctest.NS(t, ctx, "ns1.parent", "192.0.2.224", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DS":
			return f.unsignedDSResponse()
		case "DNSKEY":
			return f.parentDNSKEYResponse(f.parentKey)
		}
		return packet.Packet{}
	})
	f.installMocks(t, parentNS)

	z, err := zone.New(f.childName)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC21(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC21: %v", err)
	}
	tctest.RequireTags(t, entries, "DS21_NO_DS_RRSIG")
}

func TestDNSSEC21RootZone(t *testing.T) {
	ctx := tctest.Context(t)

	parentNameservers = func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
		return nil, nil
	}
	zoneParent = func(_ context.Context, _ *zone.Zone) (*zone.Zone, error) {
		return nil, nil
	}

	z, err := zone.New(".")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC21(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC21: %v", err)
	}
	tctest.RequireTags(t, entries, "DS21_NO_PARENT_ZONE")
}

func TestDNSSEC21UnsignedDelegation(t *testing.T) {
	ctx := tctest.Context(t)

	f := newDNSSEC21Fixture(t)
	emptyDS := f.emptyDSResponse()
	parentNS := tctest.NS(t, ctx, "ns1.parent", "192.0.2.225", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DS":
			return emptyDS
		case "DNSKEY":
			return f.parentDNSKEYResponse(f.parentKey)
		}
		return packet.Packet{}
	})
	f.installMocks(t, parentNS)

	z, err := zone.New(f.childName)
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC21(ctx, &z)
	if err != nil {
		t.Fatalf("DNSSEC21: %v", err)
	}
	for _, badTag := range []string{
		"DS21_DS_RRSIG_VERIFIED",
		"DS21_DS_RRSIG_NOT_VERIFIABLE",
		"DS21_DS_RRSIG_NOT_VALID_BY_DNSKEY",
		"DS21_NO_DS_RRSIG",
		"DS21_PARENT_DNSKEY_MISSING",
	} {
		tctest.RequireNoTag(t, entries, badTag)
	}
}

// A non-zero forcedKeytag replaces the key tag after signing, which models a DS
// RRSIG pointing at a parent key that did not sign it.
func (f dnssec21Fixture) signedDSResponseForcedKeytag(t *testing.T, sigKey *dns.DNSKEY, sigPriv crypto.PrivateKey, forcedKeytag uint16) packet.Packet {
	t.Helper()
	signer, ok := sigPriv.(crypto.Signer)
	if !ok {
		t.Fatalf("private key does not implement crypto.Signer")
	}
	ds := *f.childDS
	sig := tctest.Sign(t, sigKey, signer, dns.TypeDS, []dns.RR{&ds}, tctest.Signer(f.parentName))
	if forcedKeytag != 0 {
		sig.KeyTag = forcedKeytag
	}
	return tctest.Response(tctest.Question(f.childName, dns.TypeDS), tctest.Secure(),
		tctest.Answers(&ds, sig))
}

// The apex NSEC3 is owned by the hash of the apex name in canonical form, compared with the first owner label.
func TestNSEC3OwnerMatchesApex(t *testing.T) {
	const apex = "example.com"
	apexHash := dnsutil.NSEC3Name(dnsutil.Fqdn(apex), "", 0)
	if apexHash == "" {
		t.Fatal("could not hash the apex name")
	}
	cases := []struct {
		name   string
		rr     *dns.NSEC3
		apex   string
		match  bool
		hashed bool
	}{
		{"apex hash owner", nsec3At(apexHash+"."+apex, "", 0), apex, true, true},
		{"upper-case owner label", nsec3At(strings.ToUpper(apexHash)+"."+apex, "", 0), apex, true, true},
		{"upper-case apex name", nsec3At(apexHash+"."+apex, "", 0), "EXAMPLE.com", true, true},
		{"nil record", nil, apex, false, true},
		{"unhashed owner", nsec3At(apex, "", 0), apex, false, true},
		{"different salt", nsec3At(apexHash+"."+apex, "AABB", 0), apex, false, true},
		{"different iteration count", nsec3At(apexHash+"."+apex, "", 5), apex, false, true},
		{"iteration count past the bound", nsec3At(apexHash+"."+apex, "", 51), apex, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			match, hashed := nsec3OwnerMatchesApex(tctest.Context(t), tc.rr, dnsname.New(tc.apex))
			if match != tc.match || hashed != tc.hashed {
				t.Fatalf("match %t, hashed %t; want %t, %t", match, hashed, tc.match, tc.hashed)
			}
		})
	}
}

// The generalised form hashes any name, not only the apex.
func TestNSEC3OwnerMatchesName(t *testing.T) {
	ctx := tctest.Context(t)
	name := dnsname.New("a.ns.example.com")
	hashed := dnsutil.NSEC3Name(name.FQDN(), "AB", 3)
	if hashed == "" {
		t.Fatal("could not hash the name")
	}
	rr := nsec3At(hashed+".ns.example.com", "AB", 3)

	if match, _ := nsec3OwnerMatchesName(ctx, rr, name); !match {
		t.Error("the hash owner of a non-apex name did not match")
	}
	if match, _ := nsec3OwnerMatchesName(ctx, rr, dnsname.New("b.ns.example.com")); match {
		t.Error("the hash of another name matched")
	}
}

// An NSEC3 record past the iteration bound is not hashed, so its owner is not compared with the apex hash.
func TestDNSSEC10NSEC3PastBoundNotCompared(t *testing.T) {
	log := logger.New()
	ctx := logger.WithContext(tctest.Context(t), log)
	tctest.NS(t, ctx, "ns1.example", "192.0.2.203", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
		case "NSEC":
			return nsec3Packet(q.Name, nsec3For("other.example", "example", "", 51))
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{tctest.NSItem("ns1.example", "192.0.2.203")}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}
	tctest.RequireTags(t, entries, "DS10_NSEC3_MISSING_SIGNATURE")
	tctest.RequireNoTag(t, entries, "DS10_NSEC3_MISMATCHES_APEX")
	tctest.RequireNoTag(t, entries, "DS10_NSEC3_ERR_TYPE_LIST")
	tctest.RequireLimit(t, log.Entries(), "DNSSEC10", "nsec3_iterations", 50, 51)
}

// An unsupported digest type proves nothing, so it must not read as a mismatch.
func TestDSDigestMatchesDNSKEY(t *testing.T) {
	key, _ := tctest.SignedKey(t, "example.com", dns.ECDSAP256SHA256, tctest.SEP())
	other, _ := tctest.SignedKey(t, "example.com", dns.ECDSAP256SHA256, tctest.SEP())

	ds := key.ToDS(dns.SHA256)
	if ds == nil {
		t.Fatal("ToDS returned nil")
	}
	if !dsDigestMatchesDNSKEY(ds, key) {
		t.Error("the key that produced the digest did not match")
	}
	if dsDigestMatchesDNSKEY(ds, other) {
		t.Error("an unrelated key matched the digest")
	}

	unsupported := *ds
	unsupported.DigestType = 200
	if !dsDigestMatchesDNSKEY(&unsupported, other) {
		t.Error("an unsupported digest type read as a mismatch")
	}

	if dsDigestMatchesDNSKEY(nil, key) || dsDigestMatchesDNSKEY(ds, nil) {
		t.Error("a nil argument matched")
	}
}

// ds07Env is a signed child "a.ns.example" under a parent "ns.example" anchored by a DS in "example".
type ds07Env struct {
	parentKey    *dns.DNSKEY
	parentSigner crypto.Signer
	parentDS     *dns.DS
	// The zone-signing key, which the DS does not name.
	parentZSK       *dns.DNSKEY
	parentZSKSigner crypto.Signer
}

// newDS07Env wires the three zones; dsAnswer is the parent's answer to the child's DS question.
func newDS07Env(t *testing.T, ctx context.Context, dsAnswer func(*ds07Env) packet.Packet) *ds07Env {
	t.Helper()
	childKey, childSigner := tctest.SignedKey(t, "a.ns.example", dns.ECDSAP256SHA256, tctest.SEP())
	parentKey, parentSigner := tctest.SignedKey(t, "ns.example", dns.ECDSAP256SHA256, tctest.SEP())
	parentZSK, parentZSKSigner := tctest.SignedKey(t, "ns.example", dns.ECDSAP256SHA256)
	env := &ds07Env{
		parentKey: parentKey, parentSigner: parentSigner, parentDS: parentKey.ToDS(dns.SHA256),
		parentZSK: parentZSK, parentZSKSigner: parentZSKSigner,
	}

	parentZone, err := zone.New("ns.example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	grandZone, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}

	tctest.Stub(t, &zoneParent, func(_ context.Context, z *zone.Zone) (*zone.Zone, error) {
		if z != nil && z.Name.String() == "ns.example" {
			return &grandZone, nil
		}
		return &parentZone, nil
	})
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return tctest.NSItems("ns1.a.ns.example/192.0.2.50"), nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{}, nil
	})
	// The child is signed, which is the gate DNSSEC07 evaluates first.
	childSig := tctest.Sign(t, childKey, childSigner, dns.TypeDNSKEY, []dns.RR{childKey})
	tctest.NS(t, ctx, "ns1.a.ns.example", "192.0.2.50", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "SOA":
			return answerPacket(q.Name, dns.TypeSOA, soaRecord(q.Name))
		case "DNSKEY":
			return tctest.Response(tctest.Question(q.Name, dns.TypeDNSKEY), tctest.Secure(), tctest.Answers(childKey, childSig))
		}
		return packet.Packet{}
	})

	// The parent answers the child's DS question, and publishes its own keys.
	keyset := []dns.RR{parentKey, parentZSK}
	keySig := tctest.Sign(t, parentKey, parentSigner, dns.TypeDNSKEY, keyset)
	parentNS := tctest.NS(t, ctx, "ns-parent.example", "192.0.2.51", func(q tctest.Query) packet.Packet {
		switch {
		case q.Type == "DS" && q.Name == "a.ns.example":
			return dsAnswer(env)
		case q.Type == "DNSKEY" && q.Name == "ns.example":
			return tctest.Response(tctest.Question(q.Name, dns.TypeDNSKEY), tctest.Secure(),
				tctest.Answers(parentKey, parentZSK, keySig))
		}
		return packet.Packet{}
	})

	// The grandparent anchors the parent.
	dsSig := tctest.Sign(t, parentKey, parentSigner, dns.TypeDS, []dns.RR{env.parentDS})
	grandNS := tctest.NS(t, ctx, "ns-grand.example", "192.0.2.52", func(q tctest.Query) packet.Packet {
		if q.Type == "DS" && q.Name == "ns.example" {
			return tctest.Response(tctest.Question(q.Name, dns.TypeDS), tctest.Secure(), tctest.Answers(env.parentDS, dsSig))
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &parentNameservers, func(_ context.Context, z *zone.Zone) ([]nameserver.Nameserver, error) {
		if z != nil && z.Name.String() == "ns.example" {
			return []nameserver.Nameserver{grandNS}, nil
		}
		return []nameserver.Nameserver{parentNS}, nil
	})
	return env
}

// ds07DeniedBy builds a signed DS NODATA whose NSEC3 for the child carries types.
func ds07DeniedBy(t *testing.T, env *ds07Env, types ...uint16) packet.Packet {
	t.Helper()
	nsec3 := nsec3Record("a.ns.example", "ns.example", types...)
	sig := tctest.Sign(t, env.parentZSK, env.parentZSKSigner, dns.TypeNSEC3, []dns.RR{nsec3})
	return tctest.Response(tctest.Question("a.ns.example", dns.TypeDS), tctest.Secure(), tctest.Authority(nsec3, sig))
}

// runDS07 runs DNSSEC07 on the child zone.
func runDS07(t *testing.T, ctx context.Context) []*logger.Entry {
	t.Helper()
	z, err := zone.New("a.ns.example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC07(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec07: %v", err)
	}
	return entries
}

// An NSEC3 without the NS bit at an anchored parent proves the zone is not delegated.
func TestDNSSEC07ParentProvesNoDelegation(t *testing.T) {
	ctx := tctest.Context(t)
	newDS07Env(t, ctx, func(e *ds07Env) packet.Packet {
		return ds07DeniedBy(t, e, dns.TypeA, dns.TypeRRSIG)
	})

	entries := runDS07(t, ctx)
	tctest.RequireTags(t, entries, "DS07_NO_DS_FOR_SIGNED_ZONE")
	entry := tctest.RequireTag(t, entries, "DS07_PARENT_PROVES_NO_DELEGATION")
	tctest.RequireArg(t, entry, "parent", "ns.example")
	want := []string{"ns-parent.example/192.0.2.51"}
	if got := tctest.ServerEndpoints(t, entry.Args); !slices.Equal(got, want) {
		t.Errorf("servers = %v, want %v", got, want)
	}
}

// An ordinary insecure delegation carries the NS bit and is not a fault.
func TestDNSSEC07InsecureDelegationIsNotADenial(t *testing.T) {
	ctx := tctest.Context(t)
	newDS07Env(t, ctx, func(e *ds07Env) packet.Packet {
		return ds07DeniedBy(t, e, dns.TypeNS, dns.TypeRRSIG)
	})

	entries := runDS07(t, ctx)
	tctest.RequireTags(t, entries, "DS07_NO_DS_FOR_SIGNED_ZONE")
	tctest.RequireNoTag(t, entries, "DS07_PARENT_PROVES_NO_DELEGATION")
}

// An unsigned parent states nothing about the name, so no verdict is reached.
func TestDNSSEC07UnsignedParentReachesNoVerdict(t *testing.T) {
	ctx := tctest.Context(t)
	newDS07Env(t, ctx, func(_ *ds07Env) packet.Packet {
		return tctest.Response(tctest.Question("a.ns.example", dns.TypeDS), tctest.Secure())
	})

	entries := runDS07(t, ctx)
	tctest.RequireTags(t, entries, "DS07_NO_DS_FOR_SIGNED_ZONE")
	tctest.RequireNoTag(t, entries, "DS07_PARENT_PROVES_NO_DELEGATION")
}

// A bitmap carrying both NS and DS contradicts the NODATA it came with.
func TestDNSSEC07ContradictoryBitmapReachesNoVerdict(t *testing.T) {
	ctx := tctest.Context(t)
	newDS07Env(t, ctx, func(e *ds07Env) packet.Packet {
		return ds07DeniedBy(t, e, dns.TypeNS, dns.TypeDS, dns.TypeRRSIG)
	})

	entries := runDS07(t, ctx)
	tctest.RequireNoTag(t, entries, "DS07_PARENT_PROVES_NO_DELEGATION")
}

// The verdict is not reached when the parent itself is not anchored.
func TestDNSSEC07UnanchoredParentReachesNoVerdict(t *testing.T) {
	ctx := tctest.Context(t)
	newDS07Env(t, ctx, func(e *ds07Env) packet.Packet {
		return ds07DeniedBy(t, e, dns.TypeA, dns.TypeRRSIG)
	})
	// The grandparent has no DS for the parent.
	tctest.NS(t, ctx, "ns-grand.example", "192.0.2.52", func(q tctest.Query) packet.Packet {
		return tctest.Response(tctest.Question(q.Name, dns.TypeDS), tctest.Secure())
	})

	entries := runDS07(t, ctx)
	tctest.RequireTags(t, entries, "DS07_NO_DS_FOR_SIGNED_ZONE")
	tctest.RequireNoTag(t, entries, "DS07_PARENT_PROVES_NO_DELEGATION")
}

// The verdict reaches the chain document when a run collects one.
func TestDNSSEC07PublishesTheVerdictToTheChainDocument(t *testing.T) {
	ctx := dnssecchain.WithNSNames(tctest.Context(t))
	newDS07Env(t, ctx, func(e *ds07Env) packet.Packet {
		return ds07DeniedBy(t, e, dns.TypeA, dns.TypeRRSIG)
	})

	entries := runDS07(t, ctx)
	tctest.RequireTag(t, entries, "DS07_PARENT_PROVES_NO_DELEGATION")
	if got := dnssecchain.UndelegatedFromContext(ctx); got != "ns.example" {
		t.Errorf("collected parent = %q, want ns.example", got)
	}
}

// The parent's statement is read off the record already in the response.
func TestDS07ReadDenial(t *testing.T) {
	name := dnsname.New("a.ns.example")
	cases := []struct {
		label string
		types []uint16
		want  ds07Delegation
	}{
		{"no NS bit denies the delegation", []uint16{dns.TypeA, dns.TypeRRSIG}, ds07Denied},
		{"NS bit is an insecure delegation", []uint16{dns.TypeNS, dns.TypeRRSIG}, ds07Delegated},
		{"NS and DS contradict the NODATA", []uint16{dns.TypeNS, dns.TypeDS}, ds07Unproven},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			nsec3 := nsec3Record("a.ns.example", "ns.example", tc.types...)
			resp := tctest.Response(tctest.Question("a.ns.example", dns.TypeDS), tctest.Secure(), tctest.Authority(nsec3))
			got, denial := ds07ReadDenial(t.Context(), name, resp)
			if got != tc.want {
				t.Errorf("delegation = %v, want %v", got, tc.want)
			}
			if tc.want != ds07Unproven && len(denial.rrset) != 1 {
				t.Errorf("want the denial record kept, got %d", len(denial.rrset))
			}
		})
	}

	t.Run("no denial record states nothing", func(t *testing.T) {
		resp := tctest.Response(tctest.Question("a.ns.example", dns.TypeDS), tctest.Secure())
		if got, _ := ds07ReadDenial(t.Context(), name, resp); got != ds07Unproven {
			t.Errorf("delegation = %v, want unproven", got)
		}
	})
}

// scopedContext is a test context with a run scope of testcase on zoneName and a logger to read.
func scopedContext(t *testing.T, testcase string, zoneName string) (context.Context, *logger.Logger) {
	t.Helper()
	log := logger.New()
	ctx := logger.WithContext(tctest.Context(t), log)
	return withRunScope(ctx, testcase, dnsname.New(zoneName)), log
}

// countTried counts the keys each verification tries, through the seam.
func countTried(t *testing.T) func() []int {
	t.Helper()
	var mu sync.Mutex
	var tried []int
	tctest.Stub(t, &verifyCandidates, func(sig *dns.RRSIG, rrset []dns.RR, keys []*dns.DNSKEY, at time.Time) (*dns.DNSKEY, []error) {
		key, errs := dnssecutil.VerifyCandidates(sig, rrset, keys, at)
		n := len(errs)
		if key != nil {
			n++
		}
		mu.Lock()
		tried = append(tried, n)
		mu.Unlock()
		return key, errs
	})
	return func() []int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(tried)
	}
}

// corruptSig returns a copy of sig whose signature does not verify.
func corruptSig(t *testing.T, sig *dns.RRSIG) *dns.RRSIG {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil || len(raw) == 0 {
		t.Fatalf("decode signature: %v", err)
	}
	raw[0] ^= 0xff
	bad, ok := sig.Clone().(*dns.RRSIG)
	if !ok {
		t.Fatal("clone changed type")
	}
	bad.Signature = base64.StdEncoding.EncodeToString(raw)
	return bad
}

// sameTagSet is a DNSKEY RRset of the signing key placed among five keys sharing its tag.
type sameTagSet struct {
	kp     dnstest.Keypair
	decoys []*dns.DNSKEY
	now    time.Time
}

func newSameTagSet(t *testing.T, owner string) sameTagSet {
	t.Helper()
	kp := dnstest.GenKey(t, owner, dns.ED25519, false)
	return sameTagSet{kp: kp, decoys: dnstest.SameTagKeys(t, kp.Key, 5), now: time.Unix(1700000000, 0).UTC()}
}

// keys returns the RRset with the signing key at position at.
func (s sameTagSet) keys(at int) []dns.RR {
	rrs := make([]dns.RR, 0, len(s.decoys)+1)
	for _, decoy := range s.decoys {
		rrs = append(rrs, decoy)
	}
	return slices.Insert(rrs, at, dns.RR(s.kp.Key))
}

// sign signs a copy of rrset, since signing sorts it.
func (s sameTagSet) sign(t *testing.T, rrset []dns.RR) *dns.RRSIG {
	t.Helper()
	owner := rrset[0].Header().Name
	return dnstest.SignRRset(t, s.kp, slices.Clone(rrset), owner, s.kp.Key.Hdr.Name, s.now.Add(-time.Hour), s.now.Add(time.Hour))
}

func TestDNSSEC08CandidateCaps(t *testing.T) {
	set := newSameTagSet(t, "example")
	single := []dns.RR{set.kp.Key}
	var nineSigs []dns.RR
	for range dnssecutil.MaxRRSIGsPerRRset {
		nineSigs = append(nineSigs, corruptSig(t, set.sign(t, single)))
	}
	nineSigs = append(nineSigs, set.sign(t, single))

	cases := []struct {
		name    string
		answers []dns.RR
		want    string
		bound   string
		count   int
		tried   []int
	}{
		{"signing key within the key cap", slices.Concat(set.keys(1), []dns.RR{set.sign(t, set.keys(1))}), "DS08_DNSKEY_RRSIG_VALID", "keys_per_tag", 6, []int{2}},
		{"signing key past the key cap", slices.Concat(set.keys(5), []dns.RR{set.sign(t, set.keys(5))}), "DS08_RRSIG_NOT_VALID_BY_DNSKEY", "keys_per_tag", 6, []int{4}},
		{"valid RRSIG past the RRSIG cap", slices.Concat(single, nineSigs), "DS08_RRSIG_NOT_VALID_BY_DNSKEY", "rrsigs_per_rrset", 9, []int{1, 1, 1, 1, 1, 1, 1, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tried := countTried(t)
			log := logger.New()
			ctx := logger.WithContext(tctest.Context(t), log)
			ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.80", func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				pkt := answerPacket(q.Name, dns.TypeDNSKEY, tc.answers...)
				pkt.Timestamp = set.now
				return pkt
			})
			tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})
			tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return nil, nil
			})

			entries, err := DNSSEC08(ctx, &zone.Zone{Name: dnsname.New("example")})
			if err != nil {
				t.Fatalf("dnssec08: %v", err)
			}
			tctest.RequireTags(t, entries, tc.want)
			tctest.RequireLimit(t, log.Entries(), "DNSSEC08", tc.bound, map[string]int{"keys_per_tag": 4, "rrsigs_per_rrset": 8}[tc.bound], tc.count)
			if got := tried(); !slices.Equal(got, tc.tried) {
				t.Errorf("keys tried per RRSIG = %v, want %v", got, tc.tried)
			}
		})
	}
}

func TestDNSSEC08MatchesKeysByAlgorithm(t *testing.T) {
	set := newSameTagSet(t, "example")
	var foreign []dns.RR
	for _, decoy := range set.decoys {
		foreign = append(foreign, dnstest.SameTagKeyWithAlgorithm(t, decoy, dns.ECDSAP256SHA256))
	}
	behind := append(slices.Clone(foreign), set.kp.Key)

	cases := []struct {
		name    string
		answers []dns.RR
		want    string
		tried   []int
	}{
		{"signing key behind keys of another algorithm", slices.Concat(behind, []dns.RR{set.sign(t, behind)}), "DS08_DNSKEY_RRSIG_VALID", []int{1}},
		{"tag carried only by keys of another algorithm", slices.Concat(foreign, []dns.RR{set.sign(t, foreign)}), "DS08_NO_MATCHING_DNSKEY", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tried := countTried(t)
			log := logger.New()
			ctx := logger.WithContext(tctest.Context(t), log)
			ns := tctest.NS(t, ctx, "ns1.example", "192.0.2.80", func(q tctest.Query) packet.Packet {
				if q.Type != "DNSKEY" {
					return packet.Packet{}
				}
				pkt := answerPacket(q.Name, dns.TypeDNSKEY, tc.answers...)
				pkt.Timestamp = set.now
				return pkt
			})
			tctest.Stub(t, &glueNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return []nameserver.Nameserver{ns}, nil
			})
			tctest.Stub(t, &apexNameservers, func(_ context.Context, _ *zone.Zone) ([]nameserver.Nameserver, error) {
				return nil, nil
			})

			entries, err := DNSSEC08(ctx, &zone.Zone{Name: dnsname.New("example")})
			if err != nil {
				t.Fatalf("dnssec08: %v", err)
			}
			tctest.RequireTags(t, entries, tc.want)
			tctest.RequireNoTag(t, entries, "DS08_RRSIG_NOT_VALID_BY_DNSKEY")
			tctest.RequireNoTag(t, log.Entries(), "LIMIT_REACHED")
			if got := tried(); !slices.Equal(got, tc.tried) {
				t.Errorf("keys tried per RRSIG = %v, want %v", got, tc.tried)
			}
		})
	}
}

func TestDNSSEC22VerifySigsCaps(t *testing.T) {
	set := newSameTagSet(t, "example")
	past := set.keys(5)
	var keys []*dns.DNSKEY
	for _, rr := range past {
		keys = append(keys, rr.(*dns.DNSKEY))
	}
	a := tctest.ARR("ns.example", "192.0.2.53")
	valid := set.sign(t, []dns.RR{a})
	sigs := []*dns.RRSIG{}
	for range dnssecutil.MaxRRSIGsPerRRset {
		sigs = append(sigs, corruptSig(t, valid))
	}
	rrsetFor := func(*dns.RRSIG) []dns.RR { return []dns.RR{a} }

	cases := []struct {
		name  string
		sigs  []*dns.RRSIG
		keys  []*dns.DNSKEY
		bound string
		count int
	}{
		{"signing key past the key cap", []*dns.RRSIG{valid}, keys, "keys_per_tag", 6},
		{"valid RRSIG past the RRSIG cap", append(slices.Clone(sigs), valid), []*dns.DNSKEY{set.kp.Key}, "rrsigs_per_rrset", 9},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, log := scopedContext(t, "DNSSEC22", "example")
			check := dnssec22VerifySigs(ctx, tc.sigs, tc.keys, set.now, rrsetFor)
			if check.verified || !check.failed {
				t.Fatalf("verified = %v, failed = %v; want false, true", check.verified, check.failed)
			}
			limit := map[string]int{"keys_per_tag": 4, "rrsigs_per_rrset": 8}[tc.bound]
			tctest.RequireLimit(t, log.Entries(), "DNSSEC22", tc.bound, limit, tc.count)
		})
	}

	ctx, log := scopedContext(t, "DNSSEC22", "example")
	if check := dnssec22VerifySigs(ctx, []*dns.RRSIG{valid}, keys[2:], set.now, rrsetFor); !check.verified {
		t.Error("signing key fourth of four did not verify")
	}
	tctest.RequireNoTag(t, log.Entries(), "LIMIT_REACHED")
}

// nsec3For builds an NSEC3 in zoneName owned by the hash of name, with an NS bit.
func nsec3For(name string, zoneName string, salt string, iterations uint16) *dns.NSEC3 {
	owner := dnsutil.NSEC3Name(dnsutil.Fqdn(name), salt, iterations) + "." + zoneName
	return nsec3At(owner, salt, iterations, dns.TypeNS, dns.TypeRRSIG)
}

func TestDS07ReadDenialNSEC3Bound(t *testing.T) {
	cases := []struct {
		name    string
		records []dns.RR
		want    ds07Delegation
		limit   bool
	}{
		{"at the bound", []dns.RR{nsec3For("a.ns.example", "ns.example", "", 50)}, ds07Delegated, false},
		{"past the bound", []dns.RR{nsec3For("a.ns.example", "ns.example", "", 51)}, ds07Unproven, true},
		{"two parameter sets", []dns.RR{nsec3For("a.ns.example", "ns.example", "aa", 1), nsec3For("b.ns.example", "ns.example", "aa", 2)}, ds07Unproven, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, log := scopedContext(t, "DNSSEC07", "a.ns.example")
			resp := tctest.Response(tctest.Question("a.ns.example", dns.TypeDS), tctest.Secure(), tctest.Authority(tc.records...))
			if got, _ := ds07ReadDenial(ctx, dnsname.New("a.ns.example"), resp); got != tc.want {
				t.Fatalf("delegation = %v, want %v", got, tc.want)
			}
			if tc.limit {
				tctest.RequireLimit(t, log.Entries(), "DNSSEC07", "nsec3_iterations", 50, 51)
			} else {
				tctest.RequireNoTag(t, log.Entries(), "LIMIT_REACHED")
			}
		})
	}
}

func TestDNSSEC20NSEC3PastBoundHasNoBitmap(t *testing.T) {
	log := logger.New()
	ctx := logger.WithContext(tctest.Context(t), log)
	var nsec3param atomic.Int32
	tctest.NS(t, ctx, "ns1.example", "192.0.2.202", func(q tctest.Query) packet.Packet {
		switch q.Type {
		case "DNSKEY":
			return dnskeyPacket(q.Name, dnssec19P256Key(q.Name))
		case "NSEC":
			apex := nsec3For("example", "example", "", 51)
			apex.TypeBitMap = []uint16{dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeDNSKEY, dns.TypeNSEC3PARAM}
			return nsec3Packet(q.Name, apex)
		case "NSEC3PARAM":
			nsec3param.Add(1)
		}
		return packet.Packet{}
	})
	tctest.Stub(t, &delegationNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return []nsdiscovery.NSItem{tctest.NSItem("ns1.example", "192.0.2.202")}, nil
	})
	tctest.Stub(t, &zoneNameservers, func(_ context.Context, _ *zone.Zone) ([]nsdiscovery.NSItem, error) {
		return nil, nil
	})

	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC20(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec20: %v", err)
	}
	tctest.RequireTags(t, entries, "DS20_NO_BITMAP")
	tctest.RequireLimit(t, log.Entries(), "DNSSEC20", "nsec3_iterations", 50, 51)
	if n := nsec3param.Load(); n != 0 {
		t.Errorf("NSEC3PARAM queries = %d, want 0", n)
	}
}
