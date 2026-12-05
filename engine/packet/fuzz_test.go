package packet_test

import (
	"bytes"
	"slices"
	"testing"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/packet"
)

// header returns a response header with ID 0 and the given section counts.
func header(qd, an, ns, ar byte) []byte {
	return []byte{0, 0, 0x80, 0, 0, qd, 0, an, 0, ns, 0, ar}
}

// questionA is the question "a. IN A".
var questionA = []byte{1, 'a', 0, 0, 1, 0, 1}

// rootOPT is an OPT RR with a 4096-octet payload size and no options.
var rootOPT = []byte{0, 0, 41, 0x10, 0, 0, 0, 0, 0, 0, 0}

// malformedSeeds are packets the transport receives from a broken or hostile server.
var malformedSeeds = [][]byte{
	// Question name is a compression pointer to itself.
	slices.Concat(header(1, 0, 0, 0), []byte{0xc0, 12, 0, 1, 0, 1}),
	// Two OPT RRs in the additional section.
	slices.Concat(header(1, 0, 0, 2), questionA, rootOPT, rootOPT),
	// Answer RDLENGTH 16 with 4 octets of RDATA.
	slices.Concat(header(1, 1, 0, 0), questionA, []byte{0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 16, 192, 0, 2, 1}),
	// Question name with a 64-octet label.
	slices.Concat(header(1, 0, 0, 0), []byte{64}, bytes.Repeat([]byte{'a'}, 64), []byte{0, 0, 1, 0, 1}),
	// Header announces a question that is not there.
	header(1, 0, 0, 0),
	// Header announces 255 answer RRs and no question.
	header(0, 255, 0, 0),
	// Question label ".0" with a dot octet, which unpacks but does not pack.
	slices.Concat(header(1, 0, 0, 0), []byte{2, '.', '0', 0, 0, 1, 0, 1}),
	// An OPT RR with only an EDNS version before a TSIG RR, which packs with ARCOUNT one short.
	dnstest.VersionOnlyOPT(),
}

// FuzzPacketAccessors runs every Packet accessor and the save and restore round trip on wire bytes.
func FuzzPacketAccessors(f *testing.F) {
	for _, seed := range malformedSeeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		msg := new(dns.Msg)
		msg.Data = bytes.Clone(data)
		if err := msg.Unpack(); err != nil {
			return
		}
		p := packet.New(msg)
		p.Log = logger.New()
		checkAccessors(t, p)
		checkRoundTrip(t, p, data)
		checkUniquePush(t, p)
	})
}

// checkAccessors calls every read accessor and checks that the classifiers agree with Type.
func checkAccessors(t *testing.T, p packet.Packet) {
	t.Helper()
	_ = []any{p.ID(), p.Opcode(), p.Rcode(), p.String(), p.AA(), p.RA(), p.TC(), p.Authority(), p.Additional()}
	_ = []any{p.HasEdns(), p.EdnsSize(), p.EdnsRcode(), p.EdnsVersion(), p.EdnsZ(), p.EdnsData(), p.DO(), p.AnswerFromString()}

	kind := p.Type()
	switch kind {
	case "nxdomain", "error", "nodata", "referral", "answer":
	default:
		t.Fatalf("Type() = %q", kind)
	}
	if got := p.NoSuchName(); got != (kind == "nxdomain") {
		t.Fatalf("NoSuchName() = %t for Type() %q", got, kind)
	}
	if got := p.NoSuchRecord(); got != (kind == "nodata") {
		t.Fatalf("NoSuchRecord() = %t for Type() %q", got, kind)
	}
	if got := p.IsRedirect(); got != (kind == "referral") {
		t.Fatalf("IsRedirect() = %t for Type() %q", got, kind)
	}
	if (p.Cookie() != nil || len(p.ExtendedErrors()) > 0) && !p.HasEdns() {
		t.Fatalf("EDNS option present, HasEdns() = false")
	}

	for _, rr := range p.Answer() {
		rrtype := dns.TypeToString[dns.RRToType(rr)]
		if rrtype == "" {
			continue
		}
		if len(p.GetRecords(rrtype, "answer")) == 0 {
			t.Fatalf("GetRecords(%q) misses an answer RR", rrtype)
		}
	}
	for _, q := range p.Question() {
		name := dnsname.New(q.Header().Name)
		found := p.GetRecordsForName("A", name)
		if got := p.HasRRsOfTypeForName("A", name); got != (len(found) > 0) {
			t.Fatalf("HasRRsOfTypeForName() = %t with %d records", got, len(found))
		}
	}
}

// checkRoundTrip unpacks what --save writes, as --restore does, and saves it again.
func checkRoundTrip(t *testing.T, p packet.Packet, data []byte) {
	t.Helper()
	saved, err := p.Data()
	if err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("Data() = %d octets, %v; want the %d octets received", len(saved), err, len(data))
	}
	restored := new(dns.Msg)
	restored.Data = bytes.Clone(saved)
	if err := restored.Unpack(); err != nil {
		t.Fatalf("saved message does not unpack: %v", err)
	}
	if again, err := packet.New(restored).Data(); err != nil || !bytes.Equal(again, saved) {
		t.Fatalf("second save has %d octets, first %d: %v", len(again), len(saved), err)
	}
}

// checkUniquePush pushes an answer RR that is already present.
func checkUniquePush(t *testing.T, p packet.Packet) {
	t.Helper()
	answers := p.Answer()
	if len(answers) == 0 {
		return
	}
	if p.UniquePush("answer", answers[0]) {
		t.Fatalf("UniquePush added an RR already in the answer section")
	}
}
