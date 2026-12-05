package dnssec

import (
	"slices"
	"strings"
	"testing"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"

	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/dnssecutil"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/test/internal/tctest"
)

// proofNames are the zones, query names and NSEC owners of a fuzz denial.
var proofNames = [...]string{".", "example.", "a.example.", "b.a.example.", "c.b.a.example.", "*.a.example.", "other.", "Example."}

// Indexes into proofNames, for the seeds.
const (
	pRoot byte = iota
	pExample
	pA
	pBA
	pCBA
	pWild
	pOther
	pUpper
)

// proofHashes are NSEC3 owner and next labels that hash no name; they follow proofNames in an owner index.
var proofHashes = [...]string{"00000000000000000000000000000000", "vvvvvvvvvvvvvvvvvvvvvvvvvvvvvvvv", "0", "zzzz"}

// Indexes of proofHashes in an NSEC3 owner or next index, for the seeds.
const (
	hLow = byte(len(proofNames)) + iota
	hHigh
)

// proofSalts and proofIterations are the NSEC3 parameters; 51 and 65535 are past the bound.
var (
	proofSalts      = []string{"", "aabb", "AABB", "ff"}
	proofIterations = []uint16{0, 1, 50, 51, 65535}
)

// proofTypes are the types a bitmap bit stands for.
var proofTypes = []uint16{dns.TypeA, dns.TypeNS, dns.TypeCNAME, dns.TypeSOA, dns.TypeDS, dns.TypeRRSIG, dns.TypeNSEC, dns.TypeDNSKEY}

// Bits of proofRR.params.
const (
	paramSaltMask   byte = 0x03
	paramIterShift       = 2
	paramIterMask   byte = 0x07
	paramOptOut     byte = 0x20
	paramOtherHash  byte = 0x40
	paramSigned     byte = 0x80
	proofOwnerCount      = byte(len(proofNames) + len(proofHashes))
)

// proofRR is one NSEC or NSEC3 record of the authority section.
type proofRR struct {
	nsec3  bool
	owner  byte
	next   byte
	zone   byte
	types  byte
	params byte
}

// proofWorld is a decoded fuzz input: a zone, a query name, the denial records and the answer RRSIGs at the query name.
type proofWorld struct {
	zone  byte
	qname byte
	rrs   []proofRR
	sigs  []byte
}

// decodeProofWorld maps any input to a world.
func decodeProofWorld(data []byte) proofWorld {
	r := proofReader(data)
	w := proofWorld{zone: r.next() % byte(len(proofNames)), qname: r.next() % byte(len(proofNames))}
	counts := r.next()
	for range counts & 0x0f % 9 {
		b := r.next()
		w.rrs = append(w.rrs, proofRR{
			nsec3:  b&0x80 != 0,
			owner:  b & 0x7f % proofOwnerCount,
			next:   r.next() % proofOwnerCount,
			zone:   r.next() % byte(len(proofNames)),
			types:  r.next(),
			params: r.next(),
		})
	}
	for range counts >> 4 % 4 {
		w.sigs = append(w.sigs, r.next()%3)
	}
	return w
}

// encode is the inverse of decodeProofWorld, for the seeds.
func (w proofWorld) encode() []byte {
	out := []byte{w.zone, w.qname, byte(len(w.rrs) | len(w.sigs)<<4)}
	for _, rr := range w.rrs {
		b := rr.owner
		if rr.nsec3 {
			b |= 0x80
		}
		out = append(out, b, rr.next, rr.zone, rr.types, rr.params)
	}
	return append(out, w.sigs...)
}

// proofReader returns the input one byte at a time, then zeros.
type proofReader []byte

func (r *proofReader) next() byte {
	if len(*r) == 0 {
		return 0
	}
	b := (*r)[0]
	*r = (*r)[1:]
	return b
}

// salt and iterations are the NSEC3 parameters of rr.
func (rr proofRR) salt() string { return proofSalts[rr.params&paramSaltMask] }

func (rr proofRR) iterations() uint16 {
	return proofIterations[int(rr.params>>paramIterShift&paramIterMask)%len(proofIterations)]
}

// hashLabel is the NSEC3 label of index i: the hash of a name, or a fixed label.
func (rr proofRR) hashLabel(i byte) string {
	if int(i) >= len(proofNames) {
		return proofHashes[int(i)-len(proofNames)]
	}
	iterations := rr.iterations()
	if iterations > dnssecutil.NSEC3MaxIterations {
		iterations = 0 // the label is never compared past the bound
	}
	return strings.ToLower(dnsutil.NSEC3Name(proofNames[i], rr.salt(), iterations))
}

// record builds the NSEC or NSEC3 record.
func (rr proofRR) record() dns.RR {
	var types []uint16
	for bit, t := range proofTypes {
		if rr.types&(1<<bit) != 0 {
			types = append(types, t)
		}
	}
	slices.Sort(types)
	if !rr.nsec3 {
		nsec := &dns.NSEC{Hdr: dns.Header{Name: proofNames[int(rr.owner)%len(proofNames)], Class: dns.ClassINET, TTL: 60}}
		nsec.NextDomain = proofNames[int(rr.next)%len(proofNames)]
		nsec.TypeBitMap = types
		return nsec
	}
	nsec3 := &dns.NSEC3{Hdr: dns.Header{Name: dnsutil.Join(rr.hashLabel(rr.owner), proofNames[rr.zone]), Class: dns.ClassINET, TTL: 60}}
	nsec3.Hash = dns.SHA1
	if rr.params&paramOtherHash != 0 {
		nsec3.Hash = 2
	}
	if rr.params&paramOptOut != 0 {
		nsec3.Flags = nsec3FlagOptOut
	}
	nsec3.Iterations = rr.iterations()
	nsec3.Salt = rr.salt()
	nsec3.SaltLength = uint8(len(nsec3.Salt) / 2)
	next := rr.next
	if int(next) >= len(proofNames) {
		next = hLow + (next-hLow)%2 // the next hash is base32hex in any response that unpacks
	}
	nsec3.NextDomain = strings.ToUpper(rr.hashLabel(next))
	nsec3.HashLength = uint8(len(nsec3.NextDomain) * 5 / 8)
	nsec3.TypeBitMap = types
	return nsec3
}

// response builds the DS response of the world as a client receives it.
func (w proofWorld) response(t *testing.T) (dnsname.Name, dnsname.Name, []dns.RR, packet.Packet) {
	zone, qname := dnsname.New(proofNames[w.zone]), dnsname.New(proofNames[w.qname])
	var authority []dns.RR
	for _, rr := range w.rrs {
		record := rr.record()
		authority = append(authority, record)
		if rr.params&paramSigned != 0 {
			authority = append(authority, proofSig(record.Header().Name, dns.RRToType(record), zone, 0))
		}
	}
	var answer []dns.RR
	for _, delta := range w.sigs {
		answer = append(answer, proofSig(qname.FQDN(), dns.TypeA, zone, int(delta)))
	}
	resp := tctest.Wire(t, tctest.Response(tctest.Question(qname.FQDN(), dns.TypeDS), tctest.Secure(), tctest.Answers(answer...), tctest.Authority(authority...)))
	return zone, qname, authority, resp
}

// proofSig is an RRSIG at owner over rrtype whose Labels field is delta below the labels of owner.
func proofSig(owner string, rrtype uint16, signer dnsname.Name, delta int) *dns.RRSIG {
	sig := &dns.RRSIG{Hdr: dns.Header{Name: owner, Class: dns.ClassINET, TTL: 60}}
	sig.TypeCovered = rrtype
	sig.Algorithm = dns.ED25519
	sig.Labels = uint8(max(dnsutil.Labels(strings.TrimPrefix(owner, "*."))-delta, 0))
	sig.SignerName = signer.FQDN()
	sig.KeyTag = 1
	sig.Signature = "AAAA"
	return sig
}

func FuzzDNSSECProof(f *testing.F) {
	for _, w := range proofSeeds {
		data := w.encode()
		if got := decodeProofWorld(data); !proofWorldsEqual(got, w) {
			f.Fatalf("seed does not decode to itself: %+v", w)
		}
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		runProofWorld(t, decodeProofWorld(data))
	})
}

func proofWorldsEqual(a, b proofWorld) bool {
	return a.zone == b.zone && a.qname == b.qname && slices.Equal(a.rrs, b.rrs) && slices.Equal(a.sigs, b.sigs)
}

// runProofWorld reads the denial of the world as DNSSEC07, DNSSEC22 and DNSSEC23 do and checks each reading.
func runProofWorld(t *testing.T, w proofWorld) {
	zone, qname, authority, resp := w.response(t)

	ctx, log := scopedContext(t, "DNSSEC07", zone.String())
	delegation, denial := ds07ReadDenial(ctx, qname, resp)
	if delegation != ds07Unproven {
		if len(denial.rrset) == 0 {
			t.Errorf("DNSSEC07 statement %v without a denial RRset", delegation)
		}
		for _, rr := range denial.rrset {
			if !strings.EqualFold(rr.Header().Name, denial.rrset[0].Header().Name) {
				t.Errorf("DNSSEC07 denial RRset has owners %s and %s", denial.rrset[0].Header().Name, rr.Header().Name)
			}
		}
	}
	nsec3s := nsec3Records(resp, "authority")
	usable, sameParams := dnssecutil.NSEC3Usable(nsec3s)
	pastBound := sameParams && len(usable) > 0 && usable[0].Iterations > dnssecutil.NSEC3MaxIterations
	if pastBound && !nsecOwnedBy(authority, qname) {
		if delegation != ds07Unproven {
			t.Errorf("DNSSEC07 statement %v from NSEC3 records past the iteration bound", delegation)
		}
		if !tctest.Has(log.Entries(), "LIMIT_REACHED") {
			t.Error("DNSSEC07 hashed past the iteration bound without LIMIT_REACHED")
		}
	}
	if tctest.Has(log.Entries(), "LIMIT_REACHED") && !pastBound {
		t.Error("DNSSEC07 logged LIMIT_REACHED with no NSEC3 records past the bound")
	}

	if sameParams && len(usable) > 0 {
		ctx22, _ := scopedContext(t, "DNSSEC22", zone.String())
		proof, ok := dnssec22OptOutProof(ctx22, qname, usable)
		if !ok && !pastBound {
			t.Error("DNSSEC22 Opt-Out proof failed below the iteration bound")
		}
		if proof != nil {
			checkOptOutProof(t, qname, proof)
		}
	}

	intervals := dnssec23NSEC3Intervals(dnssec23NSEC3Records(resp, zone))
	_, reported := dnssec23DuplicateNext(intervals)
	dnssec23Overlaps("DS23_NSEC3_RANGES_OVERLAP", intervals, strings.Compare, reported)
	dnssec23Overlaps("DS23_NSEC_RANGES_OVERLAP", dnssec23NSECIntervals(dnssec23NSECRecords(resp, zone)), dns.CompareName, nil)

	want, sigs := true, 0
	for _, rr := range resp.Answer() {
		if sig, ok := rr.(*dns.RRSIG); ok && strings.EqualFold(sig.Hdr.Name, qname.FQDN()) {
			sigs++
			want = want && int(sig.Labels) == len(qname.Labels())
		}
	}
	if got := dnssec23ExactMatch(resp, qname); got != (want && sigs > 0) {
		t.Errorf("DNSSEC23 exact match = %v with %d RRSIGs at %s", got, sigs, qname)
	}
}

// nsecOwnedBy reports whether an NSEC record in rrs has owner name.
func nsecOwnedBy(rrs []dns.RR, name dnsname.Name) bool {
	for _, rr := range rrs {
		if _, ok := rr.(*dns.NSEC); ok && strings.EqualFold(dnsname.New(rr.Header().Name).String(), name.String()) {
			return true
		}
	}
	return false
}

// checkOptOutProof recomputes the hashes of an Opt-Out proof over canonical names (RFC 5155 sections 5 and 8.6).
func checkOptOutProof(t *testing.T, qname dnsname.Name, proof []dns.RR) {
	t.Helper()
	if len(proof) != 2 {
		t.Fatalf("Opt-Out proof has %d records", len(proof))
	}
	match, ok1 := proof[0].(*dns.NSEC3)
	optOut, ok2 := proof[1].(*dns.NSEC3)
	if !ok1 || !ok2 {
		t.Fatalf("Opt-Out proof is not two NSEC3 records: %v", proof)
	}
	if optOut.Flags&nsec3FlagOptOut == 0 {
		t.Errorf("Opt-Out proof record %s has no Opt-Out flag", optOut)
	}
	label := func(rr *dns.NSEC3) string {
		return strings.ToLower(strings.SplitN(rr.Hdr.Name, ".", 2)[0])
	}
	next := qname
	for encloser, more := qname.NextHigher(); more; encloser, more = encloser.NextHigher() {
		hash := strings.ToLower(dnsutil.NSEC3Name(dnsutil.Canonical(encloser.FQDN()), match.Salt, match.Iterations))
		if hash != label(match) {
			next = encloser
			continue
		}
		h := strings.ToLower(dnsutil.NSEC3Name(dnsutil.Canonical(next.FQDN()), optOut.Salt, optOut.Iterations))
		from, to := label(optOut), strings.ToLower(optOut.NextDomain)
		covers := from < h && h < to
		if to <= from {
			covers = h > from || h < to
		}
		if !covers {
			t.Errorf("Opt-Out record %s does not cover %s, the hash of next closer name %s", optOut, h, next)
		}
		return
	}
	t.Errorf("closest encloser record %s matches no ancestor of %s", match, qname)
}

// proofSeeds reach a matching NSEC and NSEC3, the iteration bound, an Opt-Out proof and the DNSSEC23 checks.
var proofSeeds = []proofWorld{
	// An NSEC3 for a.example. with the NS bit: an insecure delegation.
	{zone: pExample, qname: pA, rrs: []proofRR{{nsec3: true, owner: pA, next: hHigh, zone: pExample, types: 0x02 | 0x20, params: paramSigned}}},
	// The same at 51 iterations, past the bound.
	{zone: pExample, qname: pA, rrs: []proofRR{{nsec3: true, owner: pA, next: hHigh, zone: pExample, types: 0x02, params: 3 << paramIterShift}}},
	// The closest encloser example. and an Opt-Out record covering every hash.
	{zone: pExample, qname: pBA, rrs: []proofRR{
		{nsec3: true, owner: pExample, next: hHigh, zone: pExample, types: 0x02 | 0x08 | 0x80, params: 1},
		{nsec3: true, owner: hLow, next: hHigh, zone: pExample, params: 1 | paramOptOut},
	}},
	// Two parameter sets, which no reading uses.
	{zone: pExample, qname: pA, rrs: []proofRR{
		{nsec3: true, owner: pA, next: hHigh, zone: pExample, params: 1},
		{nsec3: true, owner: pBA, next: hLow, zone: pExample, params: 3},
	}},
	// An NSEC for the query name with the NS and DS bits, and NSEC records that overlap.
	{zone: pExample, qname: pA, rrs: []proofRR{
		{owner: pA, next: pCBA, types: 0x02 | 0x10, params: paramSigned},
		{owner: pExample, next: pCBA},
		{owner: pBA, next: pExample},
	}},
	// NSEC3 records with one next hash and overlapping spans, and a wildcard and an upper-case owner.
	{zone: pExample, qname: pWild, rrs: []proofRR{
		{nsec3: true, owner: pA, next: hHigh, zone: pExample},
		{nsec3: true, owner: pBA, next: hHigh, zone: pExample},
		{nsec3: true, owner: hLow, next: pCBA, zone: pUpper},
		{owner: pWild, next: pRoot, types: 0xff},
	}},
	// Answer RRSIGs at the probe name, exact and from a wildcard.
	{zone: pExample, qname: pCBA, sigs: []byte{0, 0}},
	{zone: pExample, qname: pCBA, sigs: []byte{0, 1}},
	// The root zone and a query name outside the zone.
	{zone: pRoot, qname: pOther, rrs: []proofRR{{nsec3: true, owner: hLow, next: hLow, zone: pRoot, params: 4 << paramIterShift}}, sigs: []byte{2}},
}
