package recursor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/internal/testhelpers"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
)

// fuzzNames are the owner names and targets a fuzz response can contain.
var fuzzNames = []string{".", "a.", "b.a.", "c.b.a.", "w.b.a.", "ns.a.", "ns.b.a.", "ns.c.b.a.", "x.", "ns.x."}

// Indexes into fuzzNames, for the seeds.
const (
	nameRoot byte = iota
	nameA
	nameBA
	nameCBA
	nameWBA
	nameNSA
	nameNSBA
	nameNSCBA
	nameX
	nameNSX
)

// fuzzRootName is the name of the only root server.
const fuzzRootName = "root.test."

// fuzzServers are the addresses of the servers whose responses the fuzz input describes; the first is the root server.
var fuzzServers = []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "2001:db8::1", "2001:db8::2"}

// fuzzPoison are the addresses of glue the recursor must not use; a query to one fails the target.
var fuzzPoison = []string{"198.51.100.1", "2001:db8:bad::1"}

// fuzzQtypes are the query types an operation asks for.
var fuzzQtypes = []string{"A", "AAAA", "NS", "SOA"}

// fuzzRcodes are the response codes a server returns.
var fuzzRcodes = []uint16{dns.RcodeSuccess, dns.RcodeNameError, dns.RcodeServerFailure, dns.RcodeRefused}

// Record kinds in a fuzz response; kindQtype is the queried type.
const (
	kindQtype byte = iota
	kindA
	kindAAAA
	kindNS
	kindCNAME
	kindSOA
	kindCount
)

// Operations a fuzz input runs.
const (
	opRecurse byte = iota
	opAddresses
	opParent
	opWithNameservers
	opCount
)

// fuzzRR is one record: an owner and a target name, or an address index for A and AAAA.
type fuzzRR struct {
	kind    byte
	atQname bool
	owner   byte
	target  byte
}

// fuzzServer is the response one server gives to every query, relative to the query name.
type fuzzServer struct {
	rcode    byte
	aa       bool
	ttl0     bool
	sections [3][]fuzzRR
}

// fuzzOp is one lookup.
type fuzzOp struct {
	op    byte
	name  byte
	qtype byte
}

// fuzzWorld is a decoded fuzz input: two lookups and the behaviour of every server.
type fuzzWorld struct {
	unordered bool
	ops       [2]fuzzOp
	servers   [5]fuzzServer
}

// fuzzReader returns the input one byte at a time, then zeros.
type fuzzReader []byte

func (r *fuzzReader) next() byte {
	if len(*r) == 0 {
		return 0
	}
	b := (*r)[0]
	*r = (*r)[1:]
	return b
}

// decodeWorld maps any input to a world.
func decodeWorld(data []byte) fuzzWorld {
	r := fuzzReader(data)
	var w fuzzWorld
	for i := range w.ops {
		b := r.next()
		if i == 0 {
			w.unordered = b&0x80 != 0
		}
		w.ops[i] = fuzzOp{op: b & 0x7f % opCount, name: r.next() % byte(len(fuzzNames)), qtype: r.next() % byte(len(fuzzQtypes))}
	}
	for i := range w.servers {
		flags := r.next()
		s := fuzzServer{rcode: flags & 3, aa: flags&4 != 0, ttl0: flags&8 != 0}
		counts := r.next()
		for sec := range s.sections {
			for range counts >> (2 * sec) & 3 {
				b0, b1 := r.next(), r.next()
				s.sections[sec] = append(s.sections[sec], fuzzRR{
					kind:    b0 & 0x7f % kindCount,
					atQname: b0&0x80 != 0,
					owner:   b1 & 0x0f % byte(len(fuzzNames)),
					target:  b1 >> 4 % byte(len(fuzzNames)),
				})
			}
		}
		w.servers[i] = s
	}
	return w
}

// encode is the inverse of decodeWorld, for the seeds.
func (w fuzzWorld) encode() []byte {
	var out []byte
	for i, op := range w.ops {
		b := op.op
		if i == 0 && w.unordered {
			b |= 0x80
		}
		out = append(out, b, op.name, op.qtype)
	}
	for _, s := range w.servers {
		flags := s.rcode
		if s.aa {
			flags |= 4
		}
		if s.ttl0 {
			flags |= 8
		}
		out = append(out, flags, byte(len(s.sections[0])|len(s.sections[1])<<2|len(s.sections[2])<<4))
		for _, section := range s.sections {
			for _, rr := range section {
				b0 := rr.kind
				if rr.atQname {
					b0 |= 0x80
				}
				out = append(out, b0, rr.owner|rr.target<<4)
			}
		}
	}
	return out
}

// inZone reports whether name is at or below zone.
func inZone(name string, zone string) bool {
	return zone == "." || name == zone || strings.HasSuffix(name, "."+zone)
}

// response builds the answer s gives to qname and qtype as the transport delivers it, with poison addresses the recursor must not query.
func (s fuzzServer) response(qname string, qtype string) (packet.Packet, error) {
	ownerOf := func(rr fuzzRR) string {
		if rr.atQname {
			return qname
		}
		return fuzzNames[rr.owner]
	}
	zone := ""
	for _, rr := range s.sections[1] {
		if zone == "" && (rr.kind == kindNS || rr.kind == kindQtype && qtype == "NS") {
			zone = ownerOf(rr)
		}
	}
	// nsTargets are the NS names of the referral.
	nsTargets := map[string]bool{}
	for _, rr := range s.sections[1] {
		if (rr.kind == kindNS || rr.kind == kindQtype && qtype == "NS") && ownerOf(rr) == zone {
			nsTargets[fuzzNames[rr.target]] = true
		}
	}
	ttl := uint32(60)
	if s.ttl0 {
		ttl = 0
	}
	var sections [3][]dns.RR
	for sec, section := range s.sections {
		for _, fr := range section {
			owner := ownerOf(fr)
			kind := fr.kind
			if kind == kindQtype {
				i := slices.Index(fuzzQtypes, qtype)
				if i < 0 {
					continue
				}
				kind = []byte{kindA, kindAAAA, kindNS, kindSOA}[i]
			}
			// An address in a response other than NOERROR is poison, as is glue in a referral away from the query name, or outside the referral zone for a name that is no NS name of the referral.
			poison := s.rcode != 0 || sec == 2 && zone != "" && (!inZone(qname, zone) || !inZone(owner, zone) && !nsTargets[owner])
			var rr dns.RR
			switch kind {
			case kindA:
				addr := fuzzServers[fr.target%3]
				if poison {
					addr = fuzzPoison[0]
				}
				rr = dnstest.ARR(owner, addr)
			case kindAAAA:
				addr := fuzzServers[3+fr.target%2]
				if poison {
					addr = fuzzPoison[1]
				}
				rr = dnstest.AAAARR(owner, addr)
			case kindNS:
				rr = dnstest.NSRR(owner, fuzzNames[fr.target])
			case kindCNAME:
				rr = dnstest.CNAMERR(owner, fuzzNames[fr.target])
			case kindSOA:
				rr = dnstest.SOARR(owner, dnstest.MName(fuzzNames[fr.target]))
			}
			sections[sec] = append(sections[sec], dnstest.TTL(ttl, rr)...)
		}
	}
	p := dnstest.Response(
		dnstest.Question(qname, dns.StringToType[qtype]),
		dnstest.Reply(),
		dnstest.Rcode(fuzzRcodes[s.rcode]),
		dnstest.Answers(sections[0]...),
		dnstest.Authority(sections[1]...),
		dnstest.Additional(sections[2]...),
	)
	p.Msg.Authoritative = s.aa
	if err := p.Msg.Pack(); err != nil {
		return packet.Packet{}, err
	}
	msg := new(dns.Msg)
	msg.Data = p.Msg.Data
	if err := msg.Unpack(); err != nil {
		return packet.Packet{}, err
	}
	return packet.New(msg), nil
}

// nestingWorld made 135,042 recursion steps over ten names before the query budget.
var nestingWorld = fuzzWorld{
	ops: [2]fuzzOp{{op: opRecurse, name: nameX}, {op: opRecurse, name: nameNSX}},
	servers: [5]fuzzServer{
		{sections: [3][]fuzzRR{
			nil,
			{{kind: kindNS, atQname: true, target: nameNSCBA}, {kind: kindNS, atQname: true, target: nameWBA}},
			{{kind: kindA, atQname: true, target: 4}, {kind: kindSOA, owner: nameRoot, target: nameCBA}, {kind: kindQtype, owner: nameRoot, target: nameCBA}},
		}},
		{sections: [3][]fuzzRR{
			{{kind: kindSOA, owner: nameNSBA, target: nameBA}, {kind: kindCNAME, atQname: true, target: nameBA}, {kind: kindCNAME, atQname: true, target: nameBA}},
			{{kind: kindCNAME, atQname: true, target: nameBA}, {kind: kindAAAA, owner: nameX, target: 6}},
			{{kind: kindQtype, owner: nameA, target: 4}, {kind: kindQtype, owner: nameA, target: 4}, {kind: kindQtype, owner: nameA, target: 4}},
		}},
		{sections: [3][]fuzzRR{{{kind: kindQtype, owner: nameA, target: 4}}, nil, nil}},
		{sections: [3][]fuzzRR{{{kind: kindQtype, owner: nameRoot}}, nil, nil}},
	},
}

// recursorSeeds are worlds that reach the referral, glue, CNAME and negative answer paths.
var recursorSeeds = []fuzzWorld{
	nestingWorld,
	// Root refers to a. with glue, a. to b.a. with glue, b.a. answers.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameCBA}, {op: opAddresses, name: nameNSBA}},
		servers: [5]fuzzServer{
			{sections: [3][]fuzzRR{nil, {{kind: kindNS, owner: nameA, target: nameNSA}}, {{kind: kindA, owner: nameNSA, target: 1}}}},
			{sections: [3][]fuzzRR{nil, {{kind: kindNS, owner: nameBA, target: nameNSBA}}, {{kind: kindA, owner: nameNSBA, target: 2}}}},
			{aa: true, sections: [3][]fuzzRR{{{kind: kindQtype, atQname: true, target: 1}}, nil, nil}},
		},
	},
	// Glue for ns.x. in a referral to a., which the walk must not use.
	{
		unordered: true,
		ops:       [2]fuzzOp{{op: opRecurse, name: nameCBA}, {op: opParent, name: nameCBA}},
		servers: [5]fuzzServer{
			{sections: [3][]fuzzRR{nil, {{kind: kindNS, owner: nameA, target: nameNSX}}, {{kind: kindA, owner: nameNSX}, {kind: kindAAAA, owner: nameNSX}}}},
		},
	},
	// A referral to a. with an NS RR for . and glue for . in the additional section.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameX}, {op: opRecurse, name: nameX}},
		servers: [5]fuzzServer{
			{sections: [3][]fuzzRR{nil, {{kind: kindNS, owner: nameA, target: nameCBA}}, {{kind: kindNS, owner: nameRoot, target: nameRoot}, {kind: kindA, owner: nameRoot}}}},
		},
	},
	// NODATA for ns.a. A with a CNAME for ns.a. and an address for its target in the additional section.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameX, qtype: 2}, {op: opAddresses, name: nameNSA}},
		servers: [5]fuzzServer{
			{sections: [3][]fuzzRR{nil, {{kind: kindNS, owner: nameA, target: nameNSA}}, {{kind: kindQtype, owner: nameNSA, target: 1}}}},
			{sections: [3][]fuzzRR{
				nil,
				{{kind: kindSOA, owner: nameA, target: nameNSA}, {kind: kindNS, owner: nameA, target: nameNSA}},
				{{kind: kindCNAME, atQname: true, target: nameRoot}, {kind: kindA, owner: nameRoot}},
			}},
		},
	},
	// Referrals to b.a. (NS b.a. and c.b.a.) and a CNAME to w.b.a. for every name, which cycle through nested address lookups.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameNSX}, {op: opRecurse, name: nameX}},
		servers: [5]fuzzServer{
			{sections: [3][]fuzzRR{
				nil,
				{{kind: kindNS, owner: nameBA, target: nameBA}, {kind: kindNS, atQname: true, target: nameCBA}},
				{{kind: kindA, atQname: true, target: 1}},
			}},
			{sections: [3][]fuzzRR{{{kind: kindCNAME, atQname: true, target: nameWBA}}, nil, nil}},
		},
	},
	// A referral without glue: the walk resolves ns.a. from the root, which refers to a. again.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameWBA, qtype: 1}, {op: opRecurse, name: nameNSA}},
		servers: [5]fuzzServer{
			{ttl0: true, sections: [3][]fuzzRR{nil, {{kind: kindNS, owner: nameA, target: nameNSA}}, nil}},
		},
	},
	// A CNAME loop between the query name and w.b.a.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameCBA}, {op: opAddresses, name: nameCBA}},
		servers: [5]fuzzServer{
			{aa: true, sections: [3][]fuzzRR{{{kind: kindCNAME, atQname: true, target: nameWBA}, {kind: kindCNAME, owner: nameWBA, target: nameCBA}}, nil, nil}},
		},
	},
	// A CNAME to x., outside the zone, which the walk follows from the root.
	{
		unordered: true,
		ops:       [2]fuzzOp{{op: opRecurse, name: nameCBA}, {op: opWithNameservers, name: nameX}},
		servers: [5]fuzzServer{
			{aa: true, sections: [3][]fuzzRR{{{kind: kindCNAME, atQname: true, target: nameX}}, nil, nil}},
		},
	},
	// NXDOMAIN with an address for the AAAA lookup of c.b.a., the lazy NS name of a.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameNSA}, {op: opAddresses, name: nameCBA}},
		servers: [5]fuzzServer{
			{sections: [3][]fuzzRR{nil, {{kind: kindNS, owner: nameA, target: nameCBA}}, {{kind: kindQtype, atQname: true, target: 4}}}},
			{},
			{},
			{rcode: 1, sections: [3][]fuzzRR{{{kind: kindQtype, owner: nameCBA, target: 4}}, nil, nil}},
		},
	},
	// REFUSED with an address for the lookup of ns.x., the NS name of every query name.
	{
		ops: [2]fuzzOp{{op: opRecurse, name: nameNSA}, {op: opAddresses, name: nameNSX}},
		servers: [5]fuzzServer{
			{sections: [3][]fuzzRR{nil, {{kind: kindNS, atQname: true, target: nameNSX}}, {{kind: kindQtype, atQname: true, target: 1}}}},
			{rcode: 3, sections: [3][]fuzzRR{{{kind: kindQtype, atQname: true, target: 2}}, nil, nil}},
		},
	},
	// NXDOMAIN from the root, SERVFAIL and REFUSED from the others.
	{
		ops: [2]fuzzOp{{op: opParent, name: nameCBA}, {op: opRecurse, name: nameNSX, qtype: 3}},
		servers: [5]fuzzServer{
			{rcode: 1, aa: true, sections: [3][]fuzzRR{nil, {{kind: kindSOA, owner: nameRoot, target: nameNSX}}, nil}},
			{rcode: 2},
			{rcode: 3},
		},
	},
}

// FuzzRecursorResponses runs lookups against servers whose responses come from the input.
func FuzzRecursorResponses(f *testing.F) {
	oldMax := recurseCacheMaxEntries
	recurseCacheMaxEntries = 4
	f.Cleanup(func() { recurseCacheMaxEntries = oldMax })
	for _, w := range recursorSeeds {
		data := w.encode()
		if got := decodeWorld(data); !worldsEqual(got, w) {
			f.Fatalf("seed does not decode to itself: %+v", w)
		}
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		synctest.Test(t, func(t *testing.T) {
			_ = runWorld(t, decodeWorld(data))
		})
	})
}

// worldsEqual compares two worlds; nil and empty sections are equal.
func worldsEqual(a, b fuzzWorld) bool {
	if a.unordered != b.unordered || a.ops != b.ops {
		return false
	}
	for i := range a.servers {
		x, y := a.servers[i], b.servers[i]
		if x.rcode != y.rcode || x.aa != y.aa || x.ttl0 != y.ttl0 {
			return false
		}
		for sec := range x.sections {
			if !slices.Equal(x.sections[sec], y.sections[sec]) {
				return false
			}
		}
	}
	return true
}

// runWorld runs the two lookups of w, checks the recursor after each and returns the run log.
func runWorld(t *testing.T, w fuzzWorld) *logger.Logger {
	ctx, p, log := testhelpers.Context(t)
	p.Net.AllowNonGlobalTargets = false
	p.Resolver.Defaults.Parallel = 1
	p.Resolver.Defaults.Unordered = w.unordered

	r := fakeRootRecursor(t, fuzzRootName, fuzzServers[0])
	r.SetNegativeCacheTTL(time.Duration(p.Resolver.Defaults.NegativeCacheTTL) * time.Second)

	hooks := map[string]queryHook{}
	for i, addr := range fuzzServers {
		server := w.servers[i]
		hooks[addr] = func(_ context.Context, qname string, qtype string, _ string, _ *nameserver.QueryOptions) (packet.Packet, error) {
			return server.response(dnsutil.Fqdn(strings.ToLower(qname)), qtype)
		}
	}
	for _, addr := range fuzzPoison {
		hooks[addr] = func(_ context.Context, qname string, qtype string, _ string, _ *nameserver.QueryOptions) (packet.Packet, error) {
			t.Errorf("query %s %s sent to poison address %s", qname, qtype, addr)
			return packet.Packet{}, nil
		}
	}
	var direct nameserver.Nameserver
	for _, name := range append([]string{fuzzRootName}, fuzzNames...) {
		for addr, hook := range hooks {
			ns := hookedNS(t, ctx, r, name, addr, hook)
			if name == fuzzNames[nameNSA] && addr == fuzzServers[1] {
				direct = ns
			}
		}
	}

	start := time.Now()
	for _, op := range w.ops {
		name, qtype := fuzzNames[op.name], fuzzQtypes[op.qtype]
		sent := dnstest.CountTag(log.Entries(), "QUERY")
		var err error
		switch op.op {
		case opRecurse:
			_, err = r.Recurse(ctx, name, qtype, "IN")
		case opAddresses:
			_, err = r.GetAddressesFor(ctx, name)
		case opParent:
			_, _, err = r.Parent(ctx, name)
		case opWithNameservers:
			_, err = r.RecurseWithNameservers(ctx, name, qtype, "IN", []nameserver.Nameserver{direct})
		}
		var cnameErr *CNAMEError
		if err != nil && !errors.As(err, &cnameErr) {
			t.Fatalf("lookup %d %s %s: error %v, want nil or a CNAMEError", op.op, name, qtype, err)
		}
		if sent = dnstest.CountTag(log.Entries(), "QUERY") - sent; sent > nameserver.MaxLookupQueries {
			t.Fatalf("lookup %d %s %s sent %d queries, budget is %d", op.op, name, qtype, sent, nameserver.MaxLookupQueries)
		}
		checkRecursorDrained(t, r)
	}
	if waited := time.Since(start); waited != 0 {
		t.Fatalf("lookups waited %v on a timer", waited)
	}
	for _, tag := range []string{"EXTERNAL_QUERY", "NON_GLOBAL_QUERY_BLOCKED"} {
		if n := dnstest.CountTag(log.Entries(), tag); n != 0 {
			t.Fatalf("%d %s entries: a query bypassed the hooks", n, tag)
		}
	}
	return log
}

// checkRecursorDrained checks that no lookup is left in flight and the cache count matches the cache.
func checkRecursorDrained(t *testing.T, r *Recursor) {
	t.Helper()
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if len(r.inflight) != 0 {
		t.Fatalf("%d lookups left in flight", len(r.inflight))
	}
	if len(r.referralClaims) != 0 {
		t.Fatalf("%d root referral claims left", len(r.referralClaims))
	}
	entries := 0
	for _, byType := range r.recurseCache {
		for _, byClass := range byType {
			entries += len(byClass)
		}
	}
	if entries != r.recurseCount {
		t.Fatalf("cache holds %d entries, count is %d", entries, r.recurseCount)
	}
	if entries > recurseCacheMaxEntries {
		t.Fatalf("cache holds %d entries, bound is %d", entries, recurseCacheMaxEntries)
	}
}
