package tctest

import (
	"reflect"
	"testing"
	"time"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/internal/tbtest"
)

func TestResponseDefaultsAndSections(t *testing.T) {
	p := Response(
		Question("example", dns.TypeSOA),
		Answers(SOARR("example")),
		Authority(NSRR("example", "ns1.example")),
		Additional(ARR("ns1.example", "192.0.2.1")),
	)

	if p.Msg == nil {
		t.Fatalf("expected a message")
	}
	if p.Msg.Rcode != dns.RcodeSuccess || !p.Msg.Authoritative {
		t.Fatalf("expected an authoritative NOERROR response, got %#v", p.Msg)
	}
	if len(p.Msg.Question) != 1 || p.Msg.Question[0].Header().Name != "example." {
		t.Fatalf("unexpected question section: %#v", p.Msg.Question)
	}
	if len(p.Msg.Answer) != 1 || len(p.Msg.Ns) != 1 || len(p.Msg.Extra) != 1 {
		t.Fatalf("unexpected sections: %#v", p.Msg)
	}
}

func TestWireMovesEDNSIntoTheHeader(t *testing.T) {
	p := Response(Answers(SOARR("example")), func(msg *dns.Msg) {
		msg.UDPSize = 1232
		msg.Flags = 3
	})

	got := Wire(t, p)
	if got.Msg.UDPSize != 1232 || got.Msg.Flags != 3 {
		t.Fatalf("EDNS header = size %d, Z %d; want 1232, 3", got.Msg.UDPSize, got.Msg.Flags)
	}
	if len(got.Msg.Answer) != 1 || len(got.Msg.Extra) != 0 {
		t.Fatalf("sections = %d answer, %d additional; want 1, 0", len(got.Msg.Answer), len(got.Msg.Extra))
	}
	if p.Msg.Data != nil {
		t.Fatalf("Wire packed the caller's message")
	}
}

func TestWireFailsOnAShapeTheWireCannotCarry(t *testing.T) {
	cases := []struct {
		name string
		p    packet.Packet
		want string
	}{
		{"bad name", Response(Question("bad..name", dns.TypeA)), "pack"},
		{"two OPTs", Response(func(msg *dns.Msg) {
			msg.UDPSize = 1232
			msg.Extra = append(msg.Extra, &dns.OPT{Hdr: dns.Header{Name: "."}})
		}), "multiple OPT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbtest.MustFail(t, tc.want, func(tb *tbtest.TB) { Wire(tb, tc.p) })
		})
	}
}

func TestResponseOptions(t *testing.T) {
	if p := Response(Rcode(dns.RcodeRefused)); p.Msg.Rcode != dns.RcodeRefused {
		t.Fatalf("expected REFUSED, got %d", p.Msg.Rcode)
	}
	if p := Response(NXDOMAIN()); p.Msg.Rcode != dns.RcodeNameError {
		t.Fatalf("expected NXDOMAIN, got %d", p.Msg.Rcode)
	}
	if p := Response(NotAuthoritative()); p.Msg.Authoritative {
		t.Fatalf("expected the AA bit to be clear")
	}
	secure := Response(Secure())
	if !secure.Msg.Response || !secure.Msg.Security || secure.Msg.UDPSize != 1232 {
		t.Fatalf("expected a DNSSEC-aware reply, got %#v", secure.Msg)
	}
}

func TestAnswersAppendInOrder(t *testing.T) {
	p := Response(Answers(NSRR("example", "ns2.example")), Answers(NSRRs("example", "ns1.example", "ns3.example")...))

	got := make([]string, 0, len(p.Msg.Answer))
	for _, rr := range p.Msg.Answer {
		got = append(got, rr.(*dns.NS).Ns)
	}
	want := []string{"ns2.example.", "ns1.example.", "ns3.example."}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
}

func TestSOARRDefaultsAndOverrides(t *testing.T) {
	soa := SOARR("example")
	if soa.Hdr.Name != "example." || soa.Hdr.TTL != 60 || soa.Hdr.Class != dns.ClassINET {
		t.Fatalf("unexpected header: %#v", soa.Hdr)
	}
	if soa.Ns != "ns1.example." || soa.Mbox != "hostmaster.example." {
		t.Fatalf("unexpected mname/rname: %s %s", soa.Ns, soa.Mbox)
	}
	if soa.Serial != 1 || soa.Refresh != 3600 || soa.Retry != 600 || soa.Expire != 86400 || soa.Minttl != 60 {
		t.Fatalf("unexpected timers: %#v", soa)
	}

	// A zero override must stick, which rules out zero-value defaulting.
	soa = SOARR(".", MName("a.root"), RName("hostmaster.root"), Serial(0),
		SOATimers(1, 2, 3, 0))
	if soa.Hdr.Name != "." || soa.Ns != "a.root." || soa.Mbox != "hostmaster.root." {
		t.Fatalf("unexpected root SOA: %#v", soa)
	}
	if soa.Serial != 0 || soa.Refresh != 1 || soa.Retry != 2 || soa.Expire != 3 || soa.Minttl != 0 {
		t.Fatalf("expected the overrides to stick, got %#v", soa)
	}
}

func TestSOARRRootDefaultNames(t *testing.T) {
	if soa := SOARR("."); soa.Ns != "ns1.root." || soa.Mbox != "hostmaster.root." {
		t.Fatalf("unexpected root defaults: %s %s", soa.Ns, soa.Mbox)
	}
}

func TestRecordBuilders(t *testing.T) {
	if rr := NSRR("example", "ns1.example"); rr.Ns != "ns1.example." {
		t.Fatalf("unexpected NS: %#v", rr)
	}
	if rr := ARR("ns1.example", "192.0.2.1"); rr.Addr.String() != "192.0.2.1" {
		t.Fatalf("unexpected A: %#v", rr)
	}
	if rr := AAAARR("ns1.example", "2001:db8::1"); rr.Addr.String() != "2001:db8::1" {
		t.Fatalf("unexpected AAAA: %#v", rr)
	}
	if _, ok := AddrRR("ns1.example", "192.0.2.1").(*dns.A); !ok {
		t.Fatalf("expected an A record for an IPv4 address")
	}
	if _, ok := AddrRR("ns1.example", "2001:db8::1").(*dns.AAAA); !ok {
		t.Fatalf("expected an AAAA record for an IPv6 address")
	}
	if rr := TXTRR("example", "v=spf1 -all"); !reflect.DeepEqual(rr.Txt, []string{"v=spf1 -all"}) {
		t.Fatalf("unexpected TXT: %#v", rr)
	}
	if rr := MXRR("example", 10, "mail.example"); rr.Preference != 10 || rr.Mx != "mail.example." {
		t.Fatalf("unexpected MX: %#v", rr)
	}
	if rr := CNAMERR("www.example", "example"); rr.Target != "example." {
		t.Fatalf("unexpected CNAME: %#v", rr)
	}
	if rr := DNAMERR("sub.example", "example"); rr.Target != "example." {
		t.Fatalf("unexpected DNAME: %#v", rr)
	}
	if rr := PTRRR("1.2.0.192.in-addr.arpa", "ns1.example"); rr.Ptr != "ns1.example." {
		t.Fatalf("unexpected PTR: %#v", rr)
	}
}

func TestTTLRewritesHeaders(t *testing.T) {
	rrs := TTL(300, NSRR("example", "ns1.example"), ARR("ns1.example", "192.0.2.1"))

	for _, rr := range rrs {
		if rr.Header().TTL != 300 {
			t.Fatalf("expected TTL 300, got %d", rr.Header().TTL)
		}
	}
}

func TestClassRewritesHeaders(t *testing.T) {
	rrs := Class(dns.ClassCHAOS, TXTRR("example", "hello"))

	if rrs[0].Header().Class != dns.ClassCHAOS {
		t.Fatalf("expected the CH class, got %d", rrs[0].Header().Class)
	}
}

func TestDNSKEYAndDS(t *testing.T) {
	key := DNSKEYRR("example", dns.RSASHA256, PublicKey("AwEAAc=="))
	if key.Flags != dns.FlagZONE || key.Protocol != 3 || key.Algorithm != dns.RSASHA256 {
		t.Fatalf("unexpected DNSKEY: %#v", key)
	}
	if key.PublicKey != "AwEAAc==" || key.Hdr.TTL != 60 {
		t.Fatalf("unexpected DNSKEY body: %#v", key)
	}

	sep := DNSKEYRR("example", dns.RSASHA256, SEP(), KeyTTL(3600))
	if sep.Flags != dns.FlagZONE|dns.FlagSEP || sep.Hdr.TTL != 3600 {
		t.Fatalf("unexpected SEP key: %#v", sep)
	}
	if flagged := DNSKEYRR("example", dns.RSASHA256, Flags(dns.FlagSEP)); flagged.Flags != dns.FlagSEP {
		t.Fatalf("expected the flags override to stick, got %d", flagged.Flags)
	}

	ds := DSRR("example", 12345, 8, 2, "DEADBEEF")
	if ds.KeyTag != 12345 || ds.Algorithm != 8 || ds.DigestType != 2 || ds.Digest != "DEADBEEF" {
		t.Fatalf("unexpected DS: %#v", ds)
	}
}

func TestRRSIGRRDefaultsAreCurrentlyValid(t *testing.T) {
	sig := RRSIGRR("example", dns.TypeSOA)

	if sig.TypeCovered != dns.TypeSOA || sig.SignerName != "example." {
		t.Fatalf("unexpected RRSIG: %#v", sig)
	}
	if !sig.ValidPeriod(time.Now()) {
		t.Fatalf("expected the default validity window to cover now")
	}

	now := time.Now().UTC()
	expired := RRSIGRR("example", dns.TypeSOA,
		Inception(now.Add(-48*time.Hour)), Expiration(now.Add(-24*time.Hour)), KeyTag(4242))
	if expired.ValidPeriod(now) {
		t.Fatalf("expected the overridden window to be expired")
	}
	if expired.KeyTag != 4242 {
		t.Fatalf("expected the key tag override, got %d", expired.KeyTag)
	}
}

func TestSignedKeyProducesVerifiableSignature(t *testing.T) {
	key, signer := SignedKey(t, "example", dns.ECDSAP256SHA256, SEP(), KeyTTL(3600))
	if key.Flags != dns.FlagZONE|dns.FlagSEP || key.PublicKey == "" {
		t.Fatalf("expected a generated SEP key, got %#v", key)
	}

	rrset := []dns.RR{key}
	sig := Sign(t, key, signer, dns.TypeDNSKEY, rrset)
	if sig.KeyTag != key.KeyTag() || sig.Algorithm != key.Algorithm {
		t.Fatalf("unexpected signature metadata: %#v", sig)
	}
	if err := sig.Verify(key, rrset, &dns.SignOption{}); err != nil {
		t.Fatalf("expected the signature to verify: %v", err)
	}
}

func TestSignRejectsEmptyRRset(t *testing.T) {
	key, signer := SignedKey(t, "example", dns.ECDSAP256SHA256)

	tbtest.MustFail(t, "empty rrset", func(tb *tbtest.TB) { Sign(tb, key, signer, dns.TypeDNSKEY, nil) })
}

func TestSignWildcardPresentsTheExpansion(t *testing.T) {
	key, signer := SignedKey(t, "example", dns.ECDSAP256SHA256)
	rrset := []dns.RR{ARR("a.b.example", "192.0.2.1")}

	sig := SignWildcard(t, key, signer, dns.TypeA, rrset, 1)
	if sig.Hdr.Name != "a.b.example." || sig.Labels != 1 || rrset[0].Header().Name != "a.b.example." {
		t.Fatalf("sig owner %q labels %d, rrset owner %q; want a.b.example. 1 a.b.example.", sig.Hdr.Name, sig.Labels, rrset[0].Header().Name)
	}
	if err := sig.Verify(key, rrset, &dns.SignOption{}); err != nil {
		t.Fatalf("expected the expansion to verify: %v", err)
	}
}

func TestSignWildcardRejectsLabelsAtTheOwner(t *testing.T) {
	key, signer := SignedKey(t, "example", dns.ECDSAP256SHA256)
	rrset := []dns.RR{ARR("a.example", "192.0.2.1")}

	tbtest.MustFail(t, "leave no wildcard", func(tb *tbtest.TB) { SignWildcard(tb, key, signer, dns.TypeA, rrset, 2) })
}

func TestNSItems(t *testing.T) {
	item := NSItem("ns1.example", "192.0.2.1")
	if item.Name.String() != "ns1.example" || !item.HasAddress || item.Address.String() != "192.0.2.1" {
		t.Fatalf("unexpected item: %#v", item)
	}
	if unresolved := NSItem("ns2.example", ""); unresolved.HasAddress || unresolved.Address.IsValid() {
		t.Fatalf("expected an unresolved item, got %#v", unresolved)
	}

	items := NSItems("ns1.example/192.0.2.1", "ns2.example")
	if len(items) != 2 {
		t.Fatalf("expected two items, got %d", len(items))
	}
	if !items[0].HasAddress || items[0].Address.String() != "192.0.2.1" {
		t.Fatalf("unexpected first item: %#v", items[0])
	}
	if items[1].Name.String() != "ns2.example" || items[1].HasAddress {
		t.Fatalf("unexpected second item: %#v", items[1])
	}
}
