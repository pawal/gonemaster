package syntax

import (
	"context"
	"net"
	"strings"
	"testing"
	"testing/synctest"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/internal/testhelpers"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/recursor"
	"codeberg.org/pawal/gonemaster/engine/test/internal/tctest"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

func TestSyntax01AllowedChars(t *testing.T) {
	ctx := testContext(t)

	z := zone.Zone{Name: dnsname.New("example")}
	entries, err := Syntax01(ctx, &z)
	if err != nil {
		t.Fatalf("syntax01: %v", err)
	}
	tctest.RequireTags(t, entries, "ONLY_ALLOWED_CHARS")
}

func TestSyntax01NonAllowedChars(t *testing.T) {
	ctx := testContext(t)

	z := zone.Zone{Name: dnsname.New("bad_.example")}
	entries, err := Syntax01(ctx, &z)
	if err != nil {
		t.Fatalf("syntax01: %v", err)
	}
	tctest.RequireTags(t, entries, "NON_ALLOWED_CHARS")
}

func TestSyntax02HyphenTags(t *testing.T) {
	ctx := testContext(t)

	z := zone.Zone{Name: dnsname.New("-bad-.example")}
	entries, err := Syntax02(ctx, &z)
	if err != nil {
		t.Fatalf("syntax02: %v", err)
	}
	tctest.RequireTags(t, entries, "INITIAL_HYPHEN", "TERMINAL_HYPHEN")
}

func TestSyntax02NoEndingHyphens(t *testing.T) {
	ctx := testContext(t)

	z := zone.Zone{Name: dnsname.New("good.example")}
	entries, err := Syntax02(ctx, &z)
	if err != nil {
		t.Fatalf("syntax02: %v", err)
	}
	tctest.RequireTags(t, entries, "NO_ENDING_HYPHENS")
}

func TestSyntax03DoubleDash(t *testing.T) {
	ctx := testContext(t)

	z := zone.Zone{Name: dnsname.New("ab--cd.example")}
	entries, err := Syntax03(ctx, &z)
	if err != nil {
		t.Fatalf("syntax03: %v", err)
	}
	tctest.RequireTags(t, entries, "DISCOURAGED_DOUBLE_DASH")
}

func TestSyntax03NoDoubleDash(t *testing.T) {
	ctx := testContext(t)

	z := zone.Zone{Name: dnsname.New("good.example")}
	entries, err := Syntax03(ctx, &z)
	if err != nil {
		t.Fatalf("syntax03: %v", err)
	}
	tctest.RequireTags(t, entries, "NO_DOUBLE_DASH")
}

func TestSyntax04NameserverSyntaxOK(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "ns1.example.")
		}
		return packet.Packet{}
	})

	entries, err := Syntax04(ctx, z)
	if err != nil {
		t.Fatalf("syntax04: %v", err)
	}
	tctest.RequireTags(t, entries, "NAMESERVER_SYNTAX_OK")
}

func TestSyntax05MisusedAtSign(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "SOA") {
			return soaPacket(".", "a.root.", "user@example.")
		}
		return packet.Packet{}
	})

	entries, err := Syntax05(ctx, z)
	if err != nil {
		t.Fatalf("syntax05: %v", err)
	}
	tctest.RequireTags(t, entries, "RNAME_MISUSED_AT_SIGN")
}

func TestSyntax05NoResponseSOAQuery(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		return packet.Packet{}
	})

	entries, err := Syntax05(ctx, z)
	if err != nil {
		t.Fatalf("syntax05: %v", err)
	}
	tctest.RequireTags(t, entries, "NO_RESPONSE_SOA_QUERY")
}

func TestSyntax06ParallelMailServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		baseCtx, prof, _ := testhelpers.Context(t)
		prof.Resolver.Defaults.Parallel = 2

		r := tctest.Recursor(t, map[string]map[string][]string{
			".": {"a.root": {"192.0.2.1"}},
		})

		gate := tctest.NewGate()

		tctest.NSOn(t, baseCtx, r, "a.root", "192.0.2.1", func(q tctest.Query) packet.Packet {
			name := strings.ToLower(q.Name)
			kind := strings.ToUpper(q.Type)
			switch {
			case name == "." && kind == "NS":
				return nsPacket(".", "a.root")
			case name == "." && kind == "SOA":
				return soaPacket(".", "a.root", "hostmaster.example.com.")
			default:
				return tctest.Response(tctest.NotAuthoritative(),
					tctest.Authority(tctest.NSRR("com", "ns.com.")),
					tctest.Additional(tctest.ARR("ns.com", "192.0.2.2")))
			}
		})

		// The parallel mail lookups are observed at the delegated server.
		tctest.NSOn(t, baseCtx, r, "ns.com", "192.0.2.2", func(q tctest.Query) packet.Packet {
			name := strings.ToLower(q.Name)
			kind := strings.ToUpper(q.Type)
			switch {
			case name == "example.com" && kind == "MX":
				return mxPacketMulti("example.com", "mail1.example.com.", "mail2.example.com.")
			case name == "mail1.example.com" && kind == "A":
				gate.Arrive("mail1")
				return aPacket("mail1.example.com", net.IPv4(192, 0, 2, 10))
			case name == "mail2.example.com" && kind == "A":
				gate.Arrive("mail2")
				return aPacket("mail2.example.com", net.IPv4(192, 0, 2, 11))
			default:
				return packet.Packet{}
			}
		})

		z := tctest.Zone(t, ".", r)

		done := make(chan struct{})
		var entries []*logger.Entry
		var syntaxErr error
		go func() {
			entries, syntaxErr = Syntax06(baseCtx, z)
			close(done)
		}()

		synctest.Wait()
		gate.RequireInFlight(t, "mail1", "mail2")
		gate.Release()

		<-done
		if syntaxErr != nil {
			t.Fatalf("syntax06: %v", syntaxErr)
		}

		tctest.RequireTags(t, entries, "RNAME_RFC822_VALID")
	})
}

func TestSyntax06MailDomainInvalidUsesProfileLevel(t *testing.T) {
	ctx, prof, log := testhelpers.Context(t)
	log.SetProfile(prof)

	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		switch {
		case strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS"):
			return nsPacket(".", "a.root.")
		case strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "SOA"):
			return soaPacket(".", "a.root.", "hostmaster.example.com.")
		case strings.EqualFold(q.Name, "example.com") && strings.EqualFold(q.Type, "MX"):
			return mxPacket("example.com", "mail.example.com.")
		default:
			return packet.Packet{}
		}
	})

	entries, err := Syntax06(ctx, z)
	if err != nil {
		t.Fatalf("syntax06: %v", err)
	}

	entry := tctest.RequireTag(t, entries, "RNAME_MAIL_DOMAIN_INVALID")

	wantLevel := "NOTICE"
	if moduleLevels := prof.TestLevels["SYNTAX"]; moduleLevels != nil {
		if configured, ok := moduleLevels["RNAME_MAIL_DOMAIN_INVALID"]; ok {
			wantLevel = strings.ToUpper(configured)
		}
	}
	if entry.Level() != wantLevel {
		t.Fatalf("RNAME_MAIL_DOMAIN_INVALID level=%s, want %s", entry.Level(), wantLevel)
	}
}

func TestSyntax06RnameSingleLabelDomainInvalid(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "SOA") {
			return soaPacket(".", "a.root.", "dnsadmin.mo.")
		}
		return packet.Packet{}
	})

	entries, err := Syntax06(ctx, z)
	if err != nil {
		t.Fatalf("syntax06: %v", err)
	}
	tctest.RequireTags(t, entries, "RNAME_RFC822_INVALID")
	tctest.RequireNoTag(t, entries, "RNAME_RFC822_VALID")
}

func TestSyntax06SharedRnameReportedOnce(t *testing.T) {
	cases := []struct {
		name  string
		rname string
		tag   string
	}{
		{name: "mail domain without MX answer", rname: "hostmaster.example.com.", tag: "RNAME_MAIL_DOMAIN_INVALID"},
		{name: "invalid mailbox", rname: "dnsadmin.mo.", tag: "RNAME_RFC822_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			r := tctest.Recursor(t, map[string]map[string][]string{
				".": {"a.root": {"192.0.2.1"}, "b.root": {"192.0.2.2"}},
			})
			handler := func(q tctest.Query) packet.Packet {
				switch {
				case q.Name == "." && q.Type == "NS":
					return tctest.Response(tctest.NotAuthoritative(),
						tctest.Answers(tctest.NSRR(".", "a.root."), tctest.NSRR(".", "b.root.")))
				case q.Name == "." && q.Type == "SOA":
					return soaPacket(".", "a.root.", tc.rname)
				default:
					return tctest.Response(tctest.NXDOMAIN())
				}
			}
			tctest.NSOn(t, ctx, r, "a.root", "192.0.2.1", handler)
			tctest.NSOn(t, ctx, r, "b.root", "192.0.2.2", handler)

			entries, err := Syntax06(ctx, tctest.Zone(t, ".", r))
			if err != nil {
				t.Fatalf("syntax06: %v", err)
			}
			tctest.RequireCount(t, entries, tc.tag, 1)
		})
	}
}

func TestSyntax06NoResponseArgsSplit(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		return packet.Packet{}
	})

	entries, err := Syntax06(ctx, z)
	if err != nil {
		t.Fatalf("syntax06: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "NO_RESPONSE")
	tctest.RequireArgShape(t, entry, tctest.ArgShape{NS: "a.root", Address: "192.0.2.1"})
}

func TestSyntax06IPv4DisabledArgsSplit(t *testing.T) {
	ctx, prof, _ := testhelpers.Context(t)
	prof.Net.IPv4 = false

	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "NS") {
			return nsPacket(".", "a.root.")
		}
		return packet.Packet{}
	})

	entries, err := Syntax06(ctx, z)
	if err != nil {
		t.Fatalf("syntax06: %v", err)
	}
	entry := tctest.RequireTag(t, entries, "IPV4_DISABLED")
	tctest.RequireArgShape(t, entry, tctest.ArgShape{NS: "a.root", Address: "192.0.2.1"})
	if _, ok := entry.Args["rrtype"]; ok {
		t.Fatalf("did not expect legacy rrtype in args: %#v", entry.Args["rrtype"])
	}
	if qtype, ok := entry.Args["query_type"].(string); !ok || qtype != "SOA" {
		t.Fatalf("expected query_type=SOA, got %#v", entry.Args["query_type"])
	}
}

func TestSyntax07MNameSyntaxOK(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "SOA") {
			return soaPacket(".", "ns1.example.", "hostmaster.example.")
		}
		return packet.Packet{}
	})

	entries, err := Syntax07(ctx, z)
	if err != nil {
		t.Fatalf("syntax07: %v", err)
	}
	tctest.RequireTags(t, entries, "MNAME_SYNTAX_OK")
}

func TestSyntax07UsesProfileLevel(t *testing.T) {
	tests := []struct {
		name, mname, tag, level string
	}{
		{"syntax ok", "ns1.example.", "MNAME_SYNTAX_OK", "INFO"},
		{"numeric tld", "ns1.123.", "MNAME_NUMERIC_TLD", "WARNING"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, prof, log := testhelpers.Context(t)
			log.SetProfile(prof)
			z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
				if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "SOA") {
					return soaPacket(".", tt.mname, "hostmaster.example.")
				}
				return packet.Packet{}
			})

			entries, err := Syntax07(ctx, z)
			if err != nil {
				t.Fatalf("syntax07: %v", err)
			}
			if got := tctest.RequireTag(t, entries, tt.tag).Level(); got != tt.level {
				t.Fatalf("%s level=%s, want %s", tt.tag, got, tt.level)
			}
		})
	}
}

func TestSyntax08MxSyntaxOK(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		if strings.EqualFold(q.Name, ".") && strings.EqualFold(q.Type, "MX") {
			return mxPacket(".", "mail.example.")
		}
		return packet.Packet{}
	})

	entries, err := Syntax08(ctx, z)
	if err != nil {
		t.Fatalf("syntax08: %v", err)
	}
	tctest.RequireTags(t, entries, "MX_SYNTAX_OK")
}

func TestSyntax08NoResponseMXQuery(t *testing.T) {
	ctx := testContext(t)
	z := tctest.RootZone(t, ctx, func(q tctest.Query) packet.Packet {
		return packet.Packet{}
	})

	entries, err := Syntax08(ctx, z)
	if err != nil {
		t.Fatalf("syntax08: %v", err)
	}
	tctest.RequireTags(t, entries, "NO_RESPONSE_MX_QUERY")
}

func TestSyntaxLameFirstServer(t *testing.T) {
	tests := []struct {
		name   string
		run    func(context.Context, *zone.Zone) ([]*logger.Entry, error)
		answer packet.Packet
		tag    string
	}{
		{"syntax05", Syntax05, soaPacket(".", "b.root.", "hostmaster.example."), "RNAME_NO_AT_SIGN"},
		{"syntax07", Syntax07, soaPacket(".", "b.root.", "hostmaster.example."), "MNAME_SYNTAX_OK"},
		{"syntax08", Syntax08, mxPacketMulti(".", "mail.example."), "MX_SYNTAX_OK"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			z, _ := lameFirstRoot(t, ctx, func(tctest.Query) packet.Packet { return tt.answer })

			entries, err := tt.run(ctx, z)
			if err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			tctest.RequireTags(t, entries, tt.tag)
		})
	}
}

func TestAllRunsSyntax06PastLameFirstServer(t *testing.T) {
	ctx := testContext(t)
	z, r := lameFirstRoot(t, ctx, func(q tctest.Query) packet.Packet {
		if q.Name == "." && strings.EqualFold(q.Type, "SOA") {
			return soaPacket(".", "b.root.", "hostmaster.example.com.")
		}
		return comReferral()
	})
	tctest.NSOn(t, ctx, r, "ns.com", "192.0.2.3", func(q tctest.Query) packet.Packet {
		name := strings.ToLower(q.Name)
		kind := strings.ToUpper(q.Type)
		switch {
		case name == "example.com" && kind == "MX":
			return mxPacketMulti("example.com", "mail.example.com.")
		case name == "mail.example.com" && kind == "A":
			return aPacket("mail.example.com", net.IPv4(192, 0, 2, 10))
		default:
			return packet.Packet{}
		}
	})

	entries, err := All(ctx, z)
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	tctest.RequireTags(t, entries, "RNAME_NO_AT_SIGN", "RNAME_RFC822_VALID", "MNAME_SYNTAX_OK")
}

func TestCheckNameSyntaxNumericTLD(t *testing.T) {
	entries, err := checkNameSyntax(testContext(t), "NAMESERVER", dnsname.New("ns1.123"), "Syntax04")
	if err != nil {
		t.Fatalf("check name syntax: %v", err)
	}
	tctest.RequireTags(t, entries, "NAMESERVER_NUMERIC_TLD")
}

func TestRnameToEmailEscapedDots(t *testing.T) {
	got := rnameToEmail("host\\.master.example.")
	if got != "host.master@example" {
		t.Fatalf("expected host.master@example, got %q", got)
	}

	// Only the first unescaped dot splits the local part from the mail domain.
	got = rnameToEmail(`DISA\.COLUMBUS\.NS\.MBX\.HOSTMASTER-DOD-NIC.MAIL.mil.`)
	if got != "DISA.COLUMBUS.NS.MBX.HOSTMASTER-DOD-NIC@MAIL.mil" {
		t.Fatalf("expected DISA.COLUMBUS.NS.MBX.HOSTMASTER-DOD-NIC@MAIL.mil, got %q", got)
	}
}

func TestValidEmailAddress(t *testing.T) {
	if !validEmailAddress("hostmaster@example.com") {
		t.Fatalf("expected hostmaster@example.com to be valid")
	}
	if validEmailAddress("dnsadmin@mo") {
		t.Fatalf("expected dnsadmin@mo to be invalid")
	}
}

func TestLabelNotACEHasDoubleHyphen(t *testing.T) {
	if !labelNotACEHasDoubleHyphen("ab--cd") {
		t.Fatalf("expected double hyphen to be discouraged")
	}
	if labelNotACEHasDoubleHyphen("xn--id") {
		t.Fatalf("expected ACE prefix to be ignored")
	}
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, _, _ := testhelpers.Context(t)
	return ctx
}

// The NS and single-MX answers come from a recursor, so they leave AA clear.
func nsPacket(zoneName string, nsName string) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Answers(tctest.NSRR(zoneName, nsName)))
}

func soaPacket(zoneName string, mname string, rname string) packet.Packet {
	return tctest.Response(tctest.Answers(tctest.SOARR(zoneName,
		tctest.MName(mname), tctest.RName(rname))))
}

func mxPacket(zoneName string, exchange string) packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Answers(tctest.MXRR(zoneName, 10, exchange)))
}

func mxPacketMulti(zoneName string, exchanges ...string) packet.Packet {
	rrs := make([]dns.RR, 0, len(exchanges))
	for i, exchange := range exchanges {
		rrs = append(rrs, tctest.MXRR(zoneName, uint16(10+i), exchange))
	}
	return tctest.Response(tctest.Answers(rrs...))
}

// lameFirstRoot serves the root zone from a lame a.root and from b.root through handler.
func lameFirstRoot(t *testing.T, ctx context.Context, handler tctest.Handler) (*zone.Zone, *recursor.Recursor) {
	t.Helper()
	r := tctest.Recursor(t, map[string]map[string][]string{
		".": {"a.root": {"192.0.2.1"}, "b.root": {"192.0.2.2"}},
	})
	tctest.NSOn(t, ctx, r, "a.root", "192.0.2.1", func(q tctest.Query) packet.Packet {
		if q.Name != "." {
			return comReferral()
		}
		return tctest.Response(tctest.NotAuthoritative(),
			tctest.Authority(tctest.NSRR(".", "a.root."), tctest.NSRR(".", "b.root.")))
	})
	tctest.NSOn(t, ctx, r, "b.root", "192.0.2.2", handler)
	return tctest.Zone(t, ".", r), r
}

func comReferral() packet.Packet {
	return tctest.Response(tctest.NotAuthoritative(),
		tctest.Authority(tctest.NSRR("com", "ns.com.")),
		tctest.Additional(tctest.ARR("ns.com", "192.0.2.3")))
}

func aPacket(owner string, addr net.IP) packet.Packet {
	return tctest.Response(tctest.Answers(tctest.ARR(owner, addr.String())))
}
