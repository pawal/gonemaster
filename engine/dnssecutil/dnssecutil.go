// Package dnssecutil holds DNSSEC primitives shared by the DNSSEC testcases
// and the per-run chain extractor: algorithm support checks, RSA key sizing,
// RRSIG verification, the IANA algorithm and digest recommendations (RFC 9904), the fixed
// key and signature lengths, and the IANA root trust anchors.
package dnssecutil

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"
)

// MTLMLDSA44 is DNSSEC algorithm 19 (draft-kaizer-dnsop-ml-dsa-mtl-dnssec); the DNS library has no constant for it.
const MTLMLDSA44 uint8 = 19

// AlgorithmSupported reports whether the signing algorithm can be verified.
func AlgorithmSupported(algo uint8) bool {
	switch algo {
	case dns.RSASHA1, dns.RSASHA1NSEC3SHA1, dns.RSASHA256, dns.RSASHA512, dns.ECDSAP256SHA256, dns.ECDSAP384SHA384, dns.ED25519, dns.ED448, dns.MLDSA44:
		return true
	default:
		return false
	}
}

// KeyTag returns the key tag without memoizing it into the caller's record,
// which may be a cached record shared between concurrent runs.
func KeyTag(key *dns.DNSKEY) uint16 {
	if key == nil {
		return 0
	}
	if key.Algorithm == dns.RSAMD5 {
		// The upper two of the last three modulus octets (RFC 4034 Appendix B.1).
		pub, err := base64.StdEncoding.DecodeString(key.PublicKey)
		if err != nil || len(pub) < 3 {
			return 0
		}
		return binary.BigEndian.Uint16(pub[len(pub)-3:])
	}
	local := *key
	return local.KeyTag()
}

// ToDS returns the DS record of key with the key tag of KeyTag, without writing to key.
func ToDS(key *dns.DNSKEY, digest uint8) *dns.DS {
	if key == nil {
		return nil
	}
	local := *key
	local.Tag = KeyTag(key)
	return local.ToDS(digest)
}

// DigestSupported reports whether DNSKEY.ToDS can recompute the digest type.
// GOST (3, 5) and SM3 (6) have no implementation.
func DigestSupported(digest uint8) bool {
	switch digest {
	case dns.SHA1, dns.SHA256, dns.SHA384:
		return true
	default:
		return false
	}
}

// parseRSAExponentLen decodes the RFC 3110 exponent-length prefix of an RSA
// DNSKEY public key, returning the exponent length in bytes and the offset at
// which the exponent begins.
func parseRSAExponentLen(keybuf []byte) (explen, off int, ok bool) {
	if len(keybuf) < 1 {
		return 0, 0, false
	}
	explen = int(keybuf[0])
	off = 1
	if explen == 0 {
		if len(keybuf) < 3 {
			return 0, 0, false
		}
		explen = int(keybuf[1])<<8 | int(keybuf[2])
		off = 3
	}
	return explen, off, true
}

// KeySize returns the key size in bits for the key's algorithm, or 0 when not derivable.
func KeySize(key *dns.DNSKEY) int {
	if key == nil {
		return 0
	}
	switch key.Algorithm {
	case dns.RSAMD5, dns.RSASHA1, dns.RSASHA1NSEC3SHA1, dns.RSASHA256, dns.RSASHA512:
		return rsaModulusBits(key)
	case dns.ECDSAP256SHA256:
		return 256
	case dns.ECDSAP384SHA384:
		return 384
	case dns.ED25519:
		return 256
	case dns.ED448:
		return 456
	case dns.MLDSA44, MTLMLDSA44:
		return 10496 // the 1312-byte public key itself
	case dns.ECCGOST, dns.ECCGOST12, dns.SM2SM3:
		return 256 // curve size, as for ECDSA
	default:
		return 0
	}
}

// Fixed rdata lengths in bits (RFC 5933, 6605, 8080, draft-westerbaan-dnssec-mldsa, draft-kaizer-dnsop-ml-dsa-mtl-dnssec).
// Encoded lengths, not the curve size KeySize reports: a P-256 key is two
// 256-bit coordinates.
var (
	expectedKeyBits = map[uint8]int{
		dns.ECCGOST: 512, dns.ECDSAP256SHA256: 512, dns.ECDSAP384SHA384: 768,
		dns.ED25519: 256, dns.ED448: 456, dns.MLDSA44: 10496, MTLMLDSA44: 10496,
	}
	expectedSignatureBits = map[uint8]int{
		dns.ECCGOST: 512, dns.ECDSAP256SHA256: 512, dns.ECDSAP384SHA384: 768,
		dns.ED25519: 512, dns.ED448: 912, dns.MLDSA44: 19360,
	}
)

// ExpectedKeyBits returns the DNSKEY public key length the algorithm fixes, or
// 0 where it fixes none, as RSA does not.
func ExpectedKeyBits(algorithm uint8) int { return expectedKeyBits[algorithm] }

// ExpectedSignatureBits returns the RRSIG signature length the algorithm
// fixes, or 0 where it fixes none.
func ExpectedSignatureBits(algorithm uint8) int { return expectedSignatureBits[algorithm] }

// rsaModulusBits returns the RSA modulus size in bits, or 0 when not derivable.
func rsaModulusBits(key *dns.DNSKEY) int {
	_, n, ok := rsaPublicKey(key)
	if !ok {
		return 0
	}
	return n.BitLen()
}

// rsaModulusBelowLibrary reports a 512 to 1023-bit modulus, which RFC 3110 §3 permits and crypto/rsa refuses.
func rsaModulusBelowLibrary(key *dns.DNSKEY) bool {
	switch key.Algorithm {
	case dns.RSASHA1, dns.RSASHA1NSEC3SHA1, dns.RSASHA256, dns.RSASHA512:
	default:
		return false
	}
	bits := rsaModulusBits(key)
	return bits >= 512 && bits < 1024
}

// rsaMaxLibraryExponent is crypto/rsa's exponent cap, mirrored from the library.
const rsaMaxLibraryExponent = 1<<31 - 1

// RSAExponentBeyondLocalVerifier reports whether the library refuses this RSA key
// although RFC 3110 permits it (exponent past crypto/rsa, or leading zero bytes).
func RSAExponentBeyondLocalVerifier(key *dns.DNSKEY) bool {
	if key == nil {
		return false
	}
	switch key.Algorithm {
	case dns.RSASHA1, dns.RSASHA1NSEC3SHA1, dns.RSASHA256, dns.RSASHA512:
	default:
		return false
	}
	keybuf, err := base64.StdEncoding.DecodeString(key.PublicKey)
	if err != nil {
		return false
	}
	explen, off, ok := parseRSAExponentLen(keybuf)
	modlen := len(keybuf) - off - explen
	if !ok || explen == 0 || modlen < 64 || modlen > 512 {
		return false // malformed or outside RFC 3110, the zone's problem
	}
	if explen > 4 || keybuf[off] == 0 || keybuf[off+explen] == 0 {
		return true
	}
	var expo uint64
	for _, b := range keybuf[off : off+explen] {
		expo = expo<<8 | uint64(b)
	}
	return expo > rsaMaxLibraryExponent
}

// VerifyRRSIG checks the signature against the RRset and key at the given time.
func VerifyRRSIG(sig *dns.RRSIG, rrset []dns.RR, key *dns.DNSKEY, at time.Time) error {
	if key == nil {
		return errMissing
	}
	if _, errs := VerifyCandidates(sig, rrset, []*dns.DNSKEY{key}, at); len(errs) > 0 {
		return errs[0]
	}
	return nil
}

var (
	errMissing    = errors.New("missing rrsig or key")
	errOutOfRange = errors.New("rrsig not valid at time")
)

// cloneRRset copies rrset; verification canonicalizes in place.
func cloneRRset(rrset []dns.RR) (copies []dns.RR, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("dns library panic during RRSIG verification: %v", r)
		}
	}()
	copies = make([]dns.RR, 0, len(rrset))
	for _, rr := range rrset {
		if rr == nil {
			continue
		}
		copies = append(copies, rr.Clone())
	}
	return copies, nil
}

// verifyCopy verifies sig over copies, already cloned, with key.
func verifyCopy(sig *dns.RRSIG, copies []dns.RR, key *dns.DNSKEY) (err error) {
	if key == nil {
		return errMissing
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("dns library panic during RRSIG verification: %v", r)
		}
	}()
	local := *sig
	// The signed data has the Signer's Name in canonical form (RFC 4034 section 3.1.8.1); the library packs it as given.
	local.SignerName = dnsutil.Canonical(sig.SignerName)
	keyCopy, ok := key.Clone().(*dns.DNSKEY)
	if !ok {
		return errors.New("dnskey copy changed type")
	}
	keyCopy.Tag = KeyTag(key) // the library has no RSAMD5 key tag rule
	if RSAExponentBeyondLocalVerifier(key) || rsaModulusBelowLibrary(key) {
		// This path rewrites owner names without restoring them.
		fresh, err := cloneRRset(copies)
		if err != nil {
			return err
		}
		return verifyLargeExponentRSA(&local, fresh, keyCopy)
	}
	// The hook shares the library's default branch with every unverifiable
	// algorithm, so attaching it for those would turn ErrAlg into ErrSig.
	opts := &dns.SignOption{}
	if sig.Algorithm == dns.ED448 {
		opts.VerifyFunc = ed448Verify
	}
	return local.Verify(keyCopy, copies, opts)
}
