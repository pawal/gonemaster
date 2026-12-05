package dnssecutil_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	dns "codeberg.org/miekg/dns"
	"github.com/cloudflare/circl/sign/ed448"

	"codeberg.org/pawal/gonemaster/engine/dnssecutil"
	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
)

// fuzzAt is the validation time of every fuzz input.
var fuzzAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// fuzzZone owns every fuzz key and signs every fuzz RRset.
const fuzzZone = "example."

// sigNames are the owners of a fuzz RRset; the wildcard is signed as such and shown under sigExpansions.
var sigNames = []string{"example.", "www.example.", "w.example.", "*.w.example.", "other."}

// Indexes into sigNames, for the seeds.
const (
	nameApex byte = iota
	nameWWW
	nameW
	nameWild
	nameOther
)

// sigExpansions are the names a wildcard RRset is shown under; index 0 shows it as signed.
var sigExpansions = []string{"", "a.w.example.", "b.a.w.example."}

// sigTargets are the names in the RDATA of NS, MX and CNAME records.
var sigTargets = []string{"ns1.example.", "mail.other.", "x.w.example.", "ns2.Example."}

// sigTypes are the types of a fuzz RRset.
var sigTypes = []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeTXT, dns.TypeNS, dns.TypeMX, dns.TypeCNAME}

// Changes after signing that canonical form ignores (RFC 4034 sections 3.1.8.1, 6.2, 6.3), so the signature still verifies.
const (
	keepOwnerCase uint16 = 1 << iota
	keepTTL
	keepOrder
	keepRdataCase
	keepSignerCase
	keepSigTTL
	keepCount = iota
)

// Changes after signing that break the signature.
const (
	breakRdata uint16 = 1 << iota
	breakSigByte
	breakTypeCovered
	breakOrigTTL
	breakLabels
	breakSigner
	breakExtraRR
	breakKeyTag
	breakAlgorithm
	breakCount = iota
)

// Validity windows of the RRSIG around fuzzAt.
const (
	windowValid byte = iota
	windowExpired
	windowNotYet
	windowCount
)

// Changes to one key of the DNSKEY RRset handed to verification.
const (
	keyDecoy     byte = 0x08 // another key with the same key tag and algorithm
	keyRaw       byte = 0x10 // the public key replaced by input bytes
	keyNoZone    byte = 0x20 // the Zone Key flag cleared
	keyProtocol  byte = 0x40 // protocol 2
	keyRevoke    byte = 0x80 // the REVOKE flag set
	keyIndexMask byte = 0x07
)

// sigKey is one key of the DNSKEY RRset: a fixed key and the changes made to it.
type sigKey struct {
	kind byte
	raw  []byte
}

// sigWorld is a decoded fuzz input: an RRset, its RRSIG and the DNSKEY RRset to verify it with.
type sigWorld struct {
	key     byte
	signed  bool
	owner   byte
	rrtype  byte
	count   byte
	rdata   byte
	expand  byte
	keep    uint16
	breaks  uint16
	window  byte
	flip    byte
	keys    []sigKey
	sigData []byte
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

func (r *fuzzReader) bytes(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = r.next()
	}
	return out
}

// decodeSigWorld maps any input to a world over nkeys fixed keys.
func decodeSigWorld(data []byte, nkeys int) sigWorld {
	r := fuzzReader(data)
	b := r.next()
	w := sigWorld{key: b & 0x7f % byte(nkeys), signed: b&0x80 != 0}
	w.owner = r.next() % byte(len(sigNames))
	w.rrtype = r.next() % byte(len(sigTypes))
	w.count = 1 + r.next()%3
	w.rdata = r.next()
	w.expand = r.next() % byte(len(sigExpansions))
	if w.owner != nameWild {
		w.expand = 0
	}
	w.keep = (uint16(r.next()) | uint16(r.next())<<8) & (1<<keepCount - 1)
	w.breaks = (uint16(r.next()) | uint16(r.next())<<8) & (1<<breakCount - 1)
	w.window = r.next() % windowCount
	w.flip = r.next()
	for range 1 + r.next()%6 {
		k := sigKey{kind: r.next()}
		k.kind = k.kind&^keyIndexMask | k.kind&keyIndexMask%byte(nkeys)
		if k.kind&keyRaw != 0 {
			k.raw = r.bytes(int(r.next() % 65))
		}
		w.keys = append(w.keys, k)
	}
	w.sigData = r.bytes(int(r.next()))
	return w
}

// encode is the inverse of decodeSigWorld, for the seeds.
func (w sigWorld) encode() []byte {
	b := w.key
	if w.signed {
		b |= 0x80
	}
	out := []byte{b, w.owner, w.rrtype, w.count - 1, w.rdata, w.expand, byte(w.keep), byte(w.keep >> 8), byte(w.breaks), byte(w.breaks >> 8), w.window, w.flip, byte(len(w.keys) - 1)}
	for _, k := range w.keys {
		out = append(out, k.kind)
		if k.kind&keyRaw != 0 {
			out = append(out, byte(len(k.raw)))
			out = append(out, k.raw...)
		}
	}
	out = append(out, byte(len(w.sigData)))
	return append(out, w.sigData...)
}

// fuzzKeys are fixed keys of every verification path, the same on every run.
func fuzzKeys(tb testing.TB) []dnstest.Keypair {
	tb.Helper()
	edPriv := ed25519.NewKeyFromSeed(slices.Repeat([]byte{1}, ed25519.SeedSize))
	ed448Priv := ed448.NewKeyFromSeed(slices.Repeat([]byte{2}, ed448.SeedSize))
	ecPriv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), slices.Repeat([]byte{3}, 32))
	if err != nil {
		tb.Fatalf("ecdsa key: %v", err)
	}
	ecPub, err := ecPriv.PublicKey.Bytes()
	if err != nil {
		tb.Fatalf("ecdsa public key: %v", err)
	}
	keys := []dnstest.Keypair{
		fixedKey(dns.ED25519, edPriv.Public().(ed25519.PublicKey), edPriv),
		fixedKey(dns.ED448, ed448Priv.Public().(ed448.PublicKey), ed448Priv),
		fixedKey(dns.ECDSAP256SHA256, ecPub[1:], ecPriv),
		rsaFixedKey(tb, dns.RSASHA256, 65537, fuzzP1024, fuzzQ1024),
		rsaFixedKey(tb, dns.RSASHA1NSEC3SHA1, 65537, fuzzP1024, fuzzQ1024),
		rsaFixedKey(tb, dns.RSASHA512, 1<<32+1, fuzzP1024, fuzzQ1024),
		rsaFixedKey(tb, dns.RSASHA256, 65537, fuzzP512, fuzzQ512),
	}
	for i, kp := range keys {
		if dnssecutil.KeyTag(kp.Key) == 0 {
			tb.Fatalf("fixed key %d has key tag 0", i)
		}
	}
	return keys
}

// Primes of the fixed RSA keys: a 1024-bit modulus for the library and the large exponent, a 512-bit one below the library.
const (
	fuzzP1024 = "cd673a43eb34469b9e67e4466dc7bf1cdd8c095359c2f03bb5835bfff1430abc59cb04a46cedace1abb5441826b3339be5a01b2d7b7fc49d4b6ed98367bd9f81"
	fuzzQ1024 = "eec496ff182d6c054812bc62aee67553dc76906892e294297117ba1d060091652b38d08d406d356b53e2807bd2afc8d09b0e23cc67dd8a0811f043ee42f64d49"
	fuzzP512  = "f4a55e2c466eccf7b615782dce8013d6ca9fe321bbc165f49d6d95c4024bf19f"
	fuzzQ512  = "f85118051b6339032cfa4f4937eaeb5f67cb23259c8a1ca3f5d4c096043e2fc7"
)

func fixedKey(algo uint8, pub []byte, priv crypto.Signer) dnstest.Keypair {
	key := &dns.DNSKEY{Hdr: dns.Header{Name: fuzzZone, Class: dns.ClassINET, TTL: 3600}}
	key.Flags = dns.FlagZONE
	key.Protocol = 3
	key.Algorithm = algo
	key.PublicKey = base64.StdEncoding.EncodeToString(pub)
	return dnstest.Keypair{Key: key, Priv: priv}
}

func rsaFixedKey(tb testing.TB, algo uint8, e uint64, p, q string) dnstest.Keypair {
	tb.Helper()
	pi, _ := new(big.Int).SetString(p, 16)
	qi, _ := new(big.Int).SetString(q, 16)
	kp, ok := dnstest.RSAKeyFromPrimes(fuzzZone, new(big.Int).SetUint64(e), pi, qi, false)
	if !ok {
		tb.Fatalf("rsa key from fixed primes, e=%d", e)
	}
	kp.Key.Algorithm = algo
	return kp
}

// rr builds RR i of the world's RRset at owner; rdata picks a value the other RRs do not have.
func (w sigWorld) rr(owner string, rdata int) dns.RR {
	hdr := dns.Header{Name: owner, Class: dns.ClassINET, TTL: 300}
	switch sigTypes[w.rrtype] {
	case dns.TypeA:
		rr := &dns.A{Hdr: hdr}
		rr.Addr = netip.AddrFrom4([4]byte{192, 0, 2, byte(rdata % 250)})
		return rr
	case dns.TypeAAAA:
		rr := &dns.AAAA{Hdr: hdr}
		rr.Addr = netip.MustParseAddr(fmt.Sprintf("2001:db8::%x", rdata))
		return rr
	case dns.TypeTXT:
		rr := &dns.TXT{Hdr: hdr}
		rr.Txt = []string{fmt.Sprintf("t%d", rdata)}
		return rr
	case dns.TypeNS:
		rr := &dns.NS{Hdr: hdr}
		rr.Ns = sigTargets[rdata%len(sigTargets)]
		return rr
	case dns.TypeMX:
		rr := &dns.MX{Hdr: hdr}
		rr.Preference = uint16(rdata)
		rr.Mx = sigTargets[rdata%len(sigTargets)]
		return rr
	default:
		rr := &dns.CNAME{Hdr: hdr}
		rr.Target = sigTargets[rdata%len(sigTargets)]
		return rr
	}
}

// build returns the RRset, its RRSIG and the DNSKEY RRset of the world.
func (w sigWorld) build(t *testing.T, keys []dnstest.Keypair) ([]dns.RR, *dns.RRSIG, []*dns.DNSKEY) {
	owner := sigNames[w.owner]
	var rrset []dns.RR
	for i := range int(w.count) {
		rrset = append(rrset, w.rr(owner, int(w.rdata)+i))
	}
	inception, expiration := fuzzAt.Add(-time.Hour), fuzzAt.Add(time.Hour)
	switch w.window {
	case windowExpired:
		inception, expiration = fuzzAt.Add(-2*time.Hour), fuzzAt.Add(-time.Hour)
	case windowNotYet:
		inception, expiration = fuzzAt.Add(time.Hour), fuzzAt.Add(2*time.Hour)
	}
	kp := keys[w.key]
	var sig *dns.RRSIG
	if w.signed {
		sig = dnstest.SignRRset(t, kp, rrset, owner, fuzzZone, inception, expiration)
	} else {
		sig = &dns.RRSIG{Hdr: dns.Header{Name: owner, Class: dns.ClassINET, TTL: 300}}
		sig.TypeCovered = sigTypes[w.rrtype]
		sig.Algorithm = kp.Key.Algorithm
		sig.Labels = uint8(strings.Count(strings.TrimPrefix(owner, "*."), "."))
		sig.OrigTTL = 300
		sig.Inception, sig.Expiration = uint32(inception.Unix()), uint32(expiration.Unix())
		sig.KeyTag = dnssecutil.KeyTag(kp.Key)
		sig.SignerName = fuzzZone
		sig.Signature = base64.StdEncoding.EncodeToString(w.sigData)
	}
	if w.expand > 0 {
		for _, rr := range rrset {
			rr.Header().Name = sigExpansions[w.expand]
		}
	}
	w.mutate(rrset, sig)
	if w.breaks&breakExtraRR != 0 {
		rrset = append(rrset, w.rr(rrset[0].Header().Name, int(w.rdata)+int(w.count)))
	}
	if w.keep&keepOrder != 0 {
		slices.Reverse(rrset)
	}
	return rrset, sig, w.keySet(keys)
}

// mutate applies the keep and break changes to the RRset and its RRSIG.
func (w sigWorld) mutate(rrset []dns.RR, sig *dns.RRSIG) {
	for i, rr := range rrset {
		if w.keep&keepOwnerCase != 0 {
			rr.Header().Name = strings.ToUpper(rr.Header().Name)
		}
		if w.keep&keepTTL != 0 {
			rr.Header().TTL = sig.OrigTTL + 1
		}
		if w.keep&keepRdataCase != 0 {
			switch v := rr.(type) {
			case *dns.NS:
				v.Ns = strings.ToUpper(v.Ns)
			case *dns.MX:
				v.Mx = strings.ToUpper(v.Mx)
			case *dns.CNAME:
				v.Target = strings.ToUpper(v.Target)
			}
		}
		if i == 0 && w.breaks&breakRdata != 0 {
			changed := w.rr(rr.Header().Name, int(w.rdata)+int(w.count))
			changed.Header().TTL = rr.Header().TTL
			rrset[0] = changed
		}
	}
	if w.keep&keepSignerCase != 0 {
		sig.SignerName = strings.ToUpper(sig.SignerName)
	}
	if w.keep&keepSigTTL != 0 {
		sig.Hdr.TTL++
	}
	if w.breaks&breakSigByte != 0 {
		if raw, err := base64.StdEncoding.DecodeString(sig.Signature); err == nil && len(raw) > 0 {
			raw[int(w.flip)%len(raw)] ^= w.flip | 1
			sig.Signature = base64.StdEncoding.EncodeToString(raw)
		}
	}
	if w.breaks&breakTypeCovered != 0 {
		sig.TypeCovered = sigTypes[(int(w.rrtype)+1)%len(sigTypes)]
	}
	if w.breaks&breakOrigTTL != 0 {
		sig.OrigTTL++
	}
	if w.breaks&breakLabels != 0 {
		sig.Labels++
	}
	if w.breaks&breakSigner != 0 {
		sig.SignerName = "other."
	}
	if w.breaks&breakKeyTag != 0 {
		sig.KeyTag++
	}
	if w.breaks&breakAlgorithm != 0 {
		sig.Algorithm++
	}
}

// keySet builds the DNSKEY RRset of the world from the fixed keys.
func (w sigWorld) keySet(keys []dnstest.Keypair) []*dns.DNSKEY {
	var out []*dns.DNSKEY
	for i, k := range w.keys {
		key, ok := keys[k.kind&keyIndexMask].Key.Clone().(*dns.DNSKEY)
		if !ok {
			continue
		}
		if k.kind&keyDecoy != 0 {
			key = sameTagDecoy(key, i+1)
		}
		if k.kind&keyRaw != 0 {
			key.PublicKey = base64.StdEncoding.EncodeToString(k.raw)
		}
		if k.kind&keyNoZone != 0 {
			key.Flags &^= dns.FlagZONE
		}
		if k.kind&keyProtocol != 0 {
			key.Protocol = 2
		}
		if k.kind&keyRevoke != 0 {
			key.Flags |= dns.FlagREVOKE
		}
		out = append(out, key)
	}
	return out
}

// sameTagDecoy moves d between the first two 16-bit words of the public key, which keeps the key tag.
func sameTagDecoy(key *dns.DNSKEY, d int) *dns.DNSKEY {
	pub, err := base64.StdEncoding.DecodeString(key.PublicKey)
	if err != nil || len(pub) < 4 {
		return key
	}
	hi, lo := int(pub[0])<<8|int(pub[1])+d, int(pub[2])<<8|int(pub[3])-d
	if hi > 0xffff || lo < 0 {
		hi, lo = int(pub[0])<<8|int(pub[1])-d, int(pub[2])<<8|int(pub[3])+d
	}
	if hi < 0 || lo > 0xffff {
		return key
	}
	pub[0], pub[1], pub[2], pub[3] = byte(hi>>8), byte(hi), byte(lo>>8), byte(lo)
	key.PublicKey = base64.StdEncoding.EncodeToString(pub)
	return key
}

// wantVerified reports whether the RRSIG of w must verify with the DNSKEY RRset set.
func (w sigWorld) wantVerified(sig *dns.RRSIG, signing *dns.DNSKEY, set []*dns.DNSKEY) bool {
	if !w.signed || w.breaks != 0 || w.window != windowValid || w.owner == nameOther {
		return false
	}
	pos := 0
	for _, key := range set {
		if key.Algorithm != sig.Algorithm || dnssecutil.KeyTag(key) != sig.KeyTag {
			continue
		}
		if key.String() == signing.String() {
			return pos < dnssecutil.MaxKeysPerTag
		}
		pos++
	}
	return false
}

// snapshot is the presentation form of the inputs, to check that verification leaves them unchanged.
func snapshot(rrset []dns.RR, sig *dns.RRSIG, set []*dns.DNSKEY) []string {
	out := []string{sig.String()}
	for _, rr := range rrset {
		out = append(out, rr.String())
	}
	for _, key := range set {
		out = append(out, key.String())
	}
	return out
}

func FuzzRRSIGVerify(f *testing.F) {
	keys := fuzzKeys(f)
	for _, w := range sigSeeds {
		data := w.encode()
		if got := decodeSigWorld(data, len(keys)); !sigWorldsEqual(got, w) {
			f.Fatalf("seed does not decode to itself: %+v", w)
		}
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		runSigWorld(t, keys, decodeSigWorld(data, len(keys)))
	})
}

// sigWorldsEqual compares two worlds; nil and empty byte slices are equal.
func sigWorldsEqual(a, b sigWorld) bool {
	if len(a.keys) != len(b.keys) || !slices.Equal(a.sigData, b.sigData) {
		return false
	}
	for i := range a.keys {
		if a.keys[i].kind != b.keys[i].kind || !slices.Equal(a.keys[i].raw, b.keys[i].raw) {
			return false
		}
	}
	a.keys, b.keys, a.sigData, b.sigData = nil, nil, nil, nil
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// runSigWorld verifies the RRSIG of w and checks the result against what the world allows.
func runSigWorld(t *testing.T, keys []dnstest.Keypair, w sigWorld) {
	rrset, sig, set := w.build(t, keys)
	before := snapshot(rrset, sig, set)

	candidates, matched := dnssecutil.CandidateKeys(sig, set)
	if len(candidates) > dnssecutil.MaxKeysPerTag || matched < len(candidates) {
		t.Errorf("CandidateKeys: %d candidates of %d matched", len(candidates), matched)
	}
	for _, key := range candidates {
		if key.Algorithm != sig.Algorithm || dnssecutil.KeyTag(key) != sig.KeyTag {
			t.Errorf("candidate %s has another key tag or algorithm than %s", key, sig)
		}
	}
	got, errs := dnssecutil.VerifyCandidates(sig, rrset, candidates, fuzzAt)
	if len(errs) > len(candidates) {
		t.Errorf("%d errors for %d candidates", len(errs), len(candidates))
	}
	for _, err := range errs {
		if strings.Contains(err.Error(), "panic") {
			t.Errorf("verification recovered a panic: %v", err)
		}
	}
	if got != nil && !slices.Contains(candidates, got) {
		t.Errorf("verified with %s, not a candidate", got)
	}
	want := w.wantVerified(sig, keys[w.key].Key, set)
	if want && got == nil {
		t.Errorf("valid signature does not verify: %v\nRRSIG %s\nRRset %v", errs, sig, rrset)
	}
	if !want && got != nil {
		t.Errorf("signature verifies with %s although the world breaks it: %+v\nRRSIG %s\nRRset %v", got, w, sig, rrset)
	}
	for _, key := range set {
		dnssecutil.KeySize(key)
		dnssecutil.RSAExponentBits(key)
		dnssecutil.RSAExponentBeyondLocalVerifier(key)
	}
	if after := snapshot(rrset, sig, set); !slices.Equal(after, before) {
		t.Errorf("verification changed its inputs:\n%v\n%v", before, after)
	}
}

// sigSeeds reach every key, every change and the wildcard paths.
var sigSeeds = []sigWorld{
	{key: 0, signed: true, owner: nameWWW, count: 2, keys: []sigKey{{kind: 0}}},
	{key: 1, signed: true, owner: nameApex, rrtype: 3, count: 3, keys: []sigKey{{kind: 1}}},
	{key: 2, signed: true, owner: nameW, rrtype: 1, count: 1, keys: []sigKey{{kind: 2}}},
	{key: 3, signed: true, owner: nameWWW, rrtype: 4, count: 2, keep: 1<<keepCount - 1, keys: []sigKey{{kind: 3}}},
	{key: 4, signed: true, owner: nameWild, rrtype: 2, count: 1, expand: 2, keys: []sigKey{{kind: 4}}},
	{key: 5, signed: true, owner: nameWild, rrtype: 0, count: 2, expand: 1, keep: keepOwnerCase | keepSignerCase, keys: []sigKey{{kind: 5}}},
	{key: 6, signed: true, owner: nameWild, rrtype: 5, count: 1, keys: []sigKey{{kind: 6}}},
	// Four decoys with the key tag of the signing key before it, so the cap cuts it.
	{key: 0, signed: true, owner: nameWWW, count: 1, keys: []sigKey{{kind: keyDecoy}, {kind: keyDecoy}, {kind: keyDecoy}, {kind: keyDecoy}, {kind: 0}}},
	// Every break, one per seed.
	{key: 0, signed: true, owner: nameWWW, count: 2, breaks: breakRdata, keys: []sigKey{{kind: 0}}},
	{key: 3, signed: true, owner: nameWWW, count: 1, breaks: breakSigByte, flip: 7, keys: []sigKey{{kind: 3}}},
	{key: 1, signed: true, owner: nameWWW, count: 1, breaks: breakTypeCovered, keys: []sigKey{{kind: 1}}},
	{key: 2, signed: true, owner: nameWWW, count: 1, breaks: breakOrigTTL, keys: []sigKey{{kind: 2}}},
	{key: 5, signed: true, owner: nameWild, count: 1, expand: 1, breaks: breakLabels, keys: []sigKey{{kind: 5}}},
	// A Labels field that counts the asterisk of a wildcard owner, on the local RSA path.
	{key: 5, signed: true, owner: nameWild, count: 3, breaks: breakLabels, keys: []sigKey{{kind: 5}}},
	{key: 6, signed: true, owner: nameWWW, count: 1, breaks: breakSigner, keys: []sigKey{{kind: 6}}},
	{key: 4, signed: true, owner: nameWWW, count: 1, breaks: breakExtraRR, keys: []sigKey{{kind: 4}}},
	{key: 0, signed: true, owner: nameWWW, count: 1, breaks: breakKeyTag | breakAlgorithm, keys: []sigKey{{kind: 0}}},
	{key: 3, signed: true, owner: nameWWW, count: 1, window: windowExpired, keys: []sigKey{{kind: 3}}},
	{key: 3, signed: true, owner: nameOther, count: 1, keys: []sigKey{{kind: 3}}},
	// The signing key with its flags or protocol changed, and malformed keys.
	{key: 5, signed: true, owner: nameWWW, count: 1, keys: []sigKey{{kind: 5 | keyNoZone}, {kind: 5 | keyProtocol}, {kind: 5 | keyRevoke}}},
	{key: 3, owner: nameWWW, count: 1, keys: []sigKey{{kind: 3 | keyRaw, raw: []byte{0, 0, 1, 1}}, {kind: 5 | keyRaw, raw: []byte{5, 1, 0, 0, 0, 1, 0xff}}}, sigData: []byte{1, 2, 3}},
	{key: 6, owner: nameWWW, count: 1, keys: []sigKey{{kind: 6 | keyRaw, raw: slices.Repeat([]byte{0xff}, 64)}}, sigData: slices.Repeat([]byte{0xff}, 64)},
}
