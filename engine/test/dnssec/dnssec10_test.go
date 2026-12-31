package dnssec

import (
	"context"
	"crypto"
	"fmt"
	"slices"
	"testing"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nsdiscovery"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/test/internal/tctest"
	"codeberg.org/pawal/gonemaster/engine/util"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

// ds10Now is the run time of the dnssec10 tests.
var ds10Now = time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)

// The type bitmaps the dnssec10 spec requires at the apex.
var (
	apexNSECTypes  = []uint16{dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeNSEC, dns.TypeDNSKEY}
	apexNSEC3Types = []uint16{dns.TypeNS, dns.TypeSOA, dns.TypeRRSIG, dns.TypeDNSKEY, dns.TypeNSEC3PARAM}
)

// runDS10 runs DNSSEC10 for the zone example at ds10Now against the servers.
func runDS10(t *testing.T, servers ...tagServer) []*logger.Entry {
	t.Helper()
	ctx := util.WithNow(tctest.Context(t), ds10Now)
	var specs []string
	for _, s := range servers {
		s.nameserver(t, ctx)
		specs = append(specs, s.name+"/"+s.ip)
	}
	tctest.Stub(t, &delegationNameservers, func(context.Context, *zone.Zone) ([]nsdiscovery.NSItem, error) { return tctest.NSItems(specs...), nil })
	tctest.Stub(t, &zoneNameservers, func(context.Context, *zone.Zone) ([]nsdiscovery.NSItem, error) { return nil, nil })
	z, err := zone.New("example")
	if err != nil {
		t.Fatalf("zone new: %v", err)
	}
	entries, err := DNSSEC10(ctx, &z)
	if err != nil {
		t.Fatalf("dnssec10: %v", err)
	}
	return entries
}

// ds10Zone builds the responses of the signed zone example.
type ds10Zone struct {
	t      *testing.T
	key    *dns.DNSKEY
	signer crypto.Signer
}

func newDS10Zone(t *testing.T) ds10Zone {
	key, signer := tctest.SignedKey(t, "example", dns.ECDSAP256SHA256)
	return ds10Zone{t, key, signer}
}

// signed returns rr followed by its RRSIG, valid around ds10Now unless opts say otherwise.
func (d ds10Zone) signed(rr dns.RR, opts ...tctest.SigOpt) []dns.RR {
	d.t.Helper()
	opts = slices.Concat([]tctest.SigOpt{tctest.Inception(ds10Now.Add(-time.Hour)), tctest.Expiration(ds10Now.Add(time.Hour))}, opts)
	return []dns.RR{rr, tctest.Sign(d.t, d.key, d.signer, dns.RRToType(rr), []dns.RR{rr}, opts...)}
}

func answer(qtype uint16, rrs ...dns.RR) packet.Packet {
	return secureResponse("example", qtype, tctest.Answers(rrs...))
}

// nodata builds a NODATA response with the SOA of example and rrs in the authority section.
func nodata(qtype uint16, rrs ...dns.RR) packet.Packet {
	return secureResponse("example", qtype, tctest.Authority(slices.Concat([]dns.RR{soaRecord("example")}, rrs)...))
}

func (d ds10Zone) nsec() *dns.NSEC { return nsecRecord("example", apexNSECTypes...) }

func (d ds10Zone) nsec3() *dns.NSEC3 { return nsec3Record("example", "example", apexNSEC3Types...) }

func nsec3param(owner string) *dns.NSEC3PARAM {
	return &dns.NSEC3PARAM{Hdr: dns.Header{Name: dnsutil.Fqdn(owner), Class: dns.ClassINET, TTL: 60}, Hash: dns.SHA1}
}

// server returns server n with the zone's key and the given responses to the NSEC and NSEC3PARAM queries.
func (d ds10Zone) server(n int, nsec packet.Packet, param packet.Packet) tagServer {
	return tagServer{fmt.Sprintf("ns%d", n), fmt.Sprintf("192.0.2.%d", n), map[string]packet.Packet{
		"DNSKEY": dnskeyPacket("example", d.key), "NSEC": nsec, "NSEC3PARAM": param}}
}

// nsecServer returns server n of a zone with NSEC.
func (d ds10Zone) nsecServer(n int) tagServer {
	return d.server(n, answer(dns.TypeNSEC, d.signed(d.nsec())...), nodata(dns.TypeNSEC3PARAM, d.signed(d.nsec())...))
}

// nsec3Server returns server n of a zone with NSEC3.
func (d ds10Zone) nsec3Server(n int) tagServer {
	return d.server(n, nodata(dns.TypeNSEC, d.signed(d.nsec3())...), answer(dns.TypeNSEC3PARAM, d.signed(nsec3param("example"))...))
}

func TestDNSSEC10Evidence(t *testing.T) {
	d := newDS10Zone(t)
	unsigned := func(n int) tagServer {
		return tagServer{fmt.Sprintf("ns%d", n), fmt.Sprintf("192.0.2.%d", n), map[string]packet.Packet{"DNSKEY": nodata(dns.TypeDNSKEY)}}
	}
	servfail := tagServer{"ns9", "192.0.2.9", map[string]packet.Packet{
		"DNSKEY": secureResponse("example", dns.TypeDNSKEY, tctest.Rcode(dns.RcodeServerFailure))}}
	nsecAnswer := answer(dns.TypeNSEC, d.signed(d.nsec())...)
	paramAnswer := answer(dns.TypeNSEC3PARAM, d.signed(nsec3param("example"))...)

	cases := []struct {
		name    string
		servers []tagServer
		want    []string
	}{
		{"NSEC", []tagServer{d.nsecServer(1), d.nsecServer(2)}, []string{"DS10_HAS_NSEC [ns1 ns2]"}},
		{"NSEC3", []tagServer{d.nsec3Server(1), d.nsec3Server(2)}, []string{"DS10_HAS_NSEC3 [ns1 ns2]"}},
		{"one server of each kind", []tagServer{d.nsecServer(1), d.nsec3Server(2)}, []string{"DS10_INCONSISTENT_NSEC_NSEC3 [ns1 ns2]"}},
		{"both kinds from one server", []tagServer{d.server(1, nsecAnswer, paramAnswer), d.nsecServer(2)}, []string{
			"DS10_MIXED_NSEC_NSEC3 [ns1]"}},
		{"NSEC for one query only", []tagServer{d.server(1, nsecAnswer, nodata(dns.TypeNSEC3PARAM)), d.nsecServer(2)}, []string{
			"DS10_INCONSISTENT_NSEC [ns1]", "DS10_HAS_NSEC [ns1 ns2]"}},
		{"NSEC for one query only, beside NSEC3", []tagServer{d.server(1, nsecAnswer, nodata(dns.TypeNSEC3PARAM)), d.nsec3Server(2)}, []string{
			"DS10_INCONSISTENT_NSEC [ns1]", "DS10_INCONSISTENT_NSEC_NSEC3 [ns1 ns2]"}},
		{"NSEC3 for one query only", []tagServer{d.server(1, nodata(dns.TypeNSEC), paramAnswer), d.nsec3Server(2)}, []string{
			"DS10_INCONSISTENT_NSEC3 [ns1]", "DS10_HAS_NSEC3 [ns1 ns2]"}},
		{"NSEC3 for one query only, beside NSEC", []tagServer{d.server(1, nodata(dns.TypeNSEC), paramAnswer), d.nsecServer(2)}, []string{
			"DS10_INCONSISTENT_NSEC3 [ns1]", "DS10_INCONSISTENT_NSEC_NSEC3 [ns1 ns2]"}},
		{"no denial records", []tagServer{d.server(1, nodata(dns.TypeNSEC), nodata(dns.TypeNSEC3PARAM)), d.nsecServer(2), servfail}, []string{
			"DS10_EXPECTED_NSEC_NSEC3_MISSING [ns1]", "DS10_HAS_NSEC [ns2]"}},
		{"unsigned zone", []tagServer{unsigned(1), unsigned(2), servfail}, []string{"DS10_ZONE_NO_DNSSEC [ns1 ns2]"}},
		{"one server without DNSKEY", []tagServer{d.nsecServer(1), unsigned(2), servfail}, []string{
			"DS10_SERVER_NO_DNSSEC [ns2]", "DS10_HAS_NSEC [ns1]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tctest.RequireFindings(t, runDS10(t, tc.servers...), "DS10_", tc.want...)
		})
	}
}

// without returns types without the given type.
func without(types []uint16, drop uint16) []uint16 {
	return slices.DeleteFunc(slices.Clone(types), func(t uint16) bool { return t == drop })
}

// with returns types and the given type, in the ascending order a bitmap needs.
func with(types []uint16, add uint16) []uint16 {
	return slices.Sorted(slices.Values(append(slices.Clone(types), add)))
}

func TestDNSSEC10Shape(t *testing.T) {
	d := newDS10Zone(t)
	txt := &dns.TXT{Hdr: dns.Header{Name: "example.", Class: dns.ClassINET, TTL: 60}, Txt: []string{"text"}}
	withSOA := func(qtype uint16, owner string, rrs []dns.RR) packet.Packet {
		return secureResponse("example", qtype, tctest.Authority(slices.Insert(rrs, 0, dns.RR(soaRecord(owner)))...))
	}
	nsecAnswer, nsecNodata := answer(dns.TypeNSEC, d.signed(d.nsec())...), nodata(dns.TypeNSEC3PARAM, d.signed(d.nsec())...)
	nsec3Nodata, paramAnswer := nodata(dns.TypeNSEC, d.signed(d.nsec3())...), answer(dns.TypeNSEC3PARAM, d.signed(nsec3param("example"))...)
	const hasNSEC, hasNSEC3 = "DS10_HAS_NSEC [ns1]", "DS10_HAS_NSEC3 [ns1]"

	type shapeCase struct {
		name  string
		nsec  packet.Packet
		param packet.Packet
		want  []string
	}
	cases := []shapeCase{
		{"two NSEC in the answer", answer(dns.TypeNSEC, append(d.signed(d.nsec()), nsecRecord("a.example", dns.TypeA))...), nsecNodata,
			[]string{"DS10_ERR_MULT_NSEC [ns1]", hasNSEC}},
		{"two NSEC in the authority section", nsecAnswer, nodata(dns.TypeNSEC3PARAM, append(d.signed(d.nsec()), nsecRecord("a.example", dns.TypeA))...),
			[]string{"DS10_ERR_MULT_NSEC [ns1]", hasNSEC}},
		{"two NSEC3", nodata(dns.TypeNSEC, append(d.signed(d.nsec3()), nsec3Record("a.example", "example", dns.TypeA))...), paramAnswer,
			[]string{"DS10_ERR_MULT_NSEC3 [ns1]", hasNSEC3}},

		{"NSEC owner off the apex in the answer", answer(dns.TypeNSEC, nsecRecord("sub.example", apexNSECTypes...)), nsecNodata,
			[]string{"DS10_NSEC_MISMATCHES_APEX [ns1]", hasNSEC}},
		{"NSEC owner off the apex in the authority section", nsecAnswer, nodata(dns.TypeNSEC3PARAM, d.signed(nsecRecord("sub.example", apexNSECTypes...))...),
			[]string{"DS10_NSEC_MISMATCHES_APEX [ns1]", hasNSEC}},
		{"NSEC owner in another case", answer(dns.TypeNSEC, nsecRecord("EXAMPLE", apexNSECTypes...)), nodata(dns.TypeNSEC3PARAM, d.signed(nsecRecord("EXAMPLE", apexNSECTypes...))...),
			[]string{hasNSEC}},
		{"NSEC3 owner off the apex", nodata(dns.TypeNSEC, d.signed(nsec3Record("sub.example", "example", apexNSEC3Types...))...), paramAnswer,
			[]string{"DS10_NSEC3_MISMATCHES_APEX [ns1]", hasNSEC3}},

		{"NSEC without SOA", nsecAnswer, secureResponse("example", dns.TypeNSEC3PARAM, tctest.Authority(d.signed(d.nsec())...)),
			[]string{"DS10_NSEC_NODATA_MISSING_SOA [ns1]", hasNSEC}},
		{"NSEC3 without SOA", secureResponse("example", dns.TypeNSEC, tctest.Authority(d.signed(d.nsec3())...)), paramAnswer,
			[]string{"DS10_NSEC3_NODATA_MISSING_SOA [ns1]", hasNSEC3}},
		{"NSEC with another SOA", nsecAnswer, withSOA(dns.TypeNSEC3PARAM, "other.example", d.signed(d.nsec())),
			[]string{"DS10_NSEC_NODATA_WRONG_SOA domain=other.example [ns1]", hasNSEC}},
		{"NSEC3 with another SOA", withSOA(dns.TypeNSEC, "other.example", d.signed(d.nsec3())), paramAnswer,
			[]string{"DS10_NSEC3_NODATA_WRONG_SOA domain=other.example [ns1]", hasNSEC3}},

		{"a different SOA in each response", withSOA(dns.TypeNSEC, "a.example", d.signed(d.nsec())), withSOA(dns.TypeNSEC3PARAM, "b.example", d.signed(d.nsec())),
			[]string{"DS10_NSEC_NODATA_WRONG_SOA domain=a.example [ns1]", "DS10_NSEC_NODATA_WRONG_SOA domain=b.example [ns1]", "DS10_NONSTANDARD_NSEC_RESPONSE [ns1]", hasNSEC}},

		{"TXT for NSEC", answer(dns.TypeNSEC, txt), paramAnswer,
			[]string{"DS10_NSEC_GIVES_ERR_ANSWER [ns1]", "DS10_INCONSISTENT_NSEC3 [ns1]", hasNSEC3}},
		{"TXT for NSEC3PARAM", nsec3Nodata, answer(dns.TypeNSEC3PARAM, txt),
			[]string{"DS10_NSEC3PARAM_GIVES_ERR_ANSWER [ns1]", "DS10_INCONSISTENT_NSEC3 [ns1]", hasNSEC3}},
		{"SERVFAIL for NSEC3PARAM", nsec3Nodata, secureResponse("example", dns.TypeNSEC3PARAM, tctest.Rcode(dns.RcodeServerFailure)),
			[]string{"DS10_NSEC3PARAM_QUERY_RESPONSE_ERR [ns1]", "DS10_INCONSISTENT_NSEC3 [ns1]", hasNSEC3}},
		{"NSEC3PARAM without AA", nsec3Nodata, secureResponse("example", dns.TypeNSEC3PARAM, tctest.NotAuthoritative(), tctest.Answers(nsec3param("example"))),
			[]string{"DS10_NSEC3PARAM_QUERY_RESPONSE_ERR [ns1]", "DS10_INCONSISTENT_NSEC3 [ns1]", hasNSEC3}},
	}
	addTypes := func(name string, nsec []uint16, nsec3 []uint16, wrong bool) {
		nsecWant, nsec3Want := []string{hasNSEC}, []string{hasNSEC3}
		if wrong {
			nsecWant, nsec3Want = append(nsecWant, "DS10_NSEC_ERR_TYPE_LIST [ns1]"), append(nsec3Want, "DS10_NSEC3_ERR_TYPE_LIST [ns1]")
		}
		cases = append(cases,
			shapeCase{"NSEC types " + name, nsecAnswer, nodata(dns.TypeNSEC3PARAM, d.signed(nsecRecord("example", nsec...))...), nsecWant},
			shapeCase{"NSEC3 types " + name, nodata(dns.TypeNSEC, d.signed(nsec3Record("example", "example", nsec3...))...), paramAnswer, nsec3Want})
	}
	addTypes("with MX", with(apexNSECTypes, dns.TypeMX), with(apexNSEC3Types, dns.TypeMX), false)
	for i := range apexNSECTypes {
		nsecType, nsec3Type := apexNSECTypes[i], apexNSEC3Types[i]
		addTypes("without "+dns.TypeToString[nsecType]+" or "+dns.TypeToString[nsec3Type], without(apexNSECTypes, nsecType), without(apexNSEC3Types, nsec3Type), true)
	}
	addTypes("with NSEC3", with(apexNSECTypes, dns.TypeNSEC3), with(apexNSEC3Types, dns.TypeNSEC3), true)
	addTypes("of the other kind added", with(apexNSECTypes, dns.TypeNSEC3PARAM), with(apexNSEC3Types, dns.TypeNSEC), true)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tctest.RequireFindings(t, runDS10(t, d.server(1, tc.nsec, tc.param)), "DS10_", tc.want...)
		})
	}
	t.Run("no response to NSEC3PARAM", func(t *testing.T) {
		s := d.server(1, nsec3Nodata, paramAnswer)
		delete(s.responses, "NSEC3PARAM")
		tctest.RequireFindings(t, runDS10(t, s), "DS10_", "DS10_NSEC3PARAM_QUERY_RESPONSE_ERR [ns1]", "DS10_INCONSISTENT_NSEC3 [ns1]", hasNSEC3)
	})
}

func TestDNSSEC10Signatures(t *testing.T) {
	d := newDS10Zone(t)
	keytag := keyTag(d.key)
	otherAlgo := func(sig *dns.RRSIG) *dns.RRSIG { sig.Algorithm = dns.ECDSAP384SHA384; return sig }
	kinds := []struct {
		kind   string
		rr     dns.RR
		server func(authority ...dns.RR) tagServer
	}{
		{"NSEC", d.nsec(), func(rrs ...dns.RR) tagServer {
			return d.server(1, answer(dns.TypeNSEC, d.signed(d.nsec())...), nodata(dns.TypeNSEC3PARAM, rrs...))
		}},
		{"NSEC3", d.nsec3(), func(rrs ...dns.RR) tagServer {
			return d.server(1, nodata(dns.TypeNSEC, rrs...), answer(dns.TypeNSEC3PARAM, d.signed(nsec3param("example"))...))
		}},
	}
	for _, k := range kinds {
		sign := func(opts ...tctest.SigOpt) *dns.RRSIG { return d.signed(k.rr, opts...)[1].(*dns.RRSIG) }
		expired := sign(tctest.Expiration(ds10Now.Add(-time.Second)))
		cases := []struct {
			name string
			sigs []dns.RR
			want []string
		}{
			{"expires now", []dns.RR{sign(tctest.Expiration(ds10Now))}, nil},
			{"expired a second ago", []dns.RR{expired}, []string{
				fmt.Sprintf("DS10_%s_RRSIG_EXPIRED keytag=%d [ns1]", k.kind, keytag), "DS10_" + k.kind + "_NO_VERIFIED_SIGNATURE [ns1]"}},
			{"starts now", []dns.RR{sign(tctest.Inception(ds10Now))}, nil},
			{"starts in a second", []dns.RR{sign(tctest.Inception(ds10Now.Add(time.Second)))}, []string{
				fmt.Sprintf("DS10_%s_RRSIG_NOT_YET_VALID keytag=%d [ns1]", k.kind, keytag), "DS10_" + k.kind + "_NO_VERIFIED_SIGNATURE [ns1]"}},
			{"key tag of no key", []dns.RR{sign(tctest.KeyTag(keytag + 1))}, []string{
				fmt.Sprintf("DS10_%s_RRSIG_NO_DNSKEY keytag=%d [ns1]", k.kind, keytag+1), "DS10_" + k.kind + "_NO_VERIFIED_SIGNATURE [ns1]"}},
			{"algorithm of no key", []dns.RR{otherAlgo(sign())}, []string{
				fmt.Sprintf("DS10_%s_RRSIG_NO_DNSKEY keytag=%d [ns1]", k.kind, keytag), "DS10_" + k.kind + "_NO_VERIFIED_SIGNATURE [ns1]"}},
			{"expired beside a valid one", []dns.RR{expired, sign()}, []string{
				fmt.Sprintf("DS10_%s_RRSIG_EXPIRED keytag=%d [ns1]", k.kind, keytag)}},
		}
		for _, tc := range cases {
			t.Run(k.kind+" "+tc.name, func(t *testing.T) {
				want := slices.Concat([]string{"DS10_HAS_" + k.kind + " [ns1]"}, tc.want)
				tctest.RequireFindings(t, runDS10(t, k.server(slices.Insert(tc.sigs, 0, k.rr)...)), "DS10_", want...)
			})
		}
	}
}

func TestDNSSEC10UnsupportedAlgorithm(t *testing.T) {
	d := newDS10Zone(t)
	d.key = tctest.DNSKEYRR("example", 12, tctest.PublicKey("AwEAAc=="))
	sig := func(covered uint16, owner string) *dns.RRSIG {
		return tctest.RRSIGRR(owner, covered, tctest.SigAlgo(12), tctest.KeyTag(keyTag(d.key)), tctest.Signer("example"),
			tctest.Inception(ds10Now.Add(-time.Hour)), tctest.Expiration(ds10Now.Add(time.Hour)))
	}
	unsupported := fmt.Sprintf("DS10_ALGO_NOT_SUPPORTED_BY_ZM addresses=[192.0.2.1] algo_mnemo=ECC-GOST algo_num=12 keytag=%d", keyTag(d.key))
	nsec, nsec3 := d.nsec(), d.nsec3()
	tctest.RequireFindings(t, runDS10(t, d.server(1, answer(dns.TypeNSEC, nsec), nodata(dns.TypeNSEC3PARAM, nsec, sig(dns.TypeNSEC, "example")))),
		"DS10_", unsupported, "DS10_HAS_NSEC [ns1]")
	tctest.RequireFindings(t, runDS10(t, d.server(1, nodata(dns.TypeNSEC, nsec3, sig(dns.TypeNSEC3, nsec3.Hdr.Name)), answer(dns.TypeNSEC3PARAM, nsec3param("example")))),
		"DS10_", unsupported, "DS10_HAS_NSEC3 [ns1]")
}

// Each testcase logs the queries it skips for a disabled address family and tests the other one.
func TestDisabledAddressFamily(t *testing.T) {
	d := newDS10Zone(t)
	v4, v6 := d.nsecServer(1), d.nsecServer(2)
	v6.ip = "2001:db8::2"
	testcases := []struct {
		name  string
		run   func(t *testing.T) []*logger.Entry
		types []string
		found string
	}{
		{"DNSSEC01", func(t *testing.T) []*logger.Entry { return runDS01(t, "example", false, v4, v6) }, []string{"DS"}, "DS01_NO_RESPONSE"},
		{"DNSSEC03", func(t *testing.T) []*logger.Entry { return runDS03(t, "example", v4, v6) }, []string{"DNSKEY", "NSEC"}, "DS03_NO_NSEC3"},
		{"DNSSEC10", func(t *testing.T) []*logger.Entry { return runDS10(t, v4, v6) }, []string{"DNSKEY", "NSEC", "NSEC3PARAM"}, "DS10_HAS_NSEC"},
	}
	for _, tc := range testcases {
		for _, off := range []string{"IPV4", "IPV6"} {
			t.Run(tc.name+" "+off, func(t *testing.T) {
				t.Cleanup(profile.ResetEffective)
				skipped, tested := v4, v6
				if off == "IPV4" {
					profile.Effective().Net.IPv4 = false
				} else {
					profile.Effective().Net.IPv6 = false
					skipped, tested = v6, v4
				}
				entries := tc.run(t)
				var want []string
				for _, qtype := range tc.types {
					want = append(want, fmt.Sprintf("%s_DISABLED address=%s ns=%s query_class=IN query_type=%s", off, skipped.ip, skipped.name, qtype))
				}
				tctest.RequireFindings(t, entries, "IPV", want...)
				tctest.RequireFindings(t, entries, tc.found, fmt.Sprintf("%s [%s]", tc.found, tested.name))
				tctest.RequireFindings(t, entries, "TEST_CASE_", "TEST_CASE_START testcase="+tc.name, "TEST_CASE_END testcase="+tc.name)
			})
		}
	}
}
