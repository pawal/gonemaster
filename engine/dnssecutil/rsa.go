package dnssecutil

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"strings"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"
	tssrsa "github.com/cloudflare/circl/tss/rsa"
)

// ErrRSAExponentUnsupported marks an RSA public exponent no local path verifies.
var ErrRSAExponentUnsupported = errors.New("rsa public exponent unsupported")

// rsaMaxExponentBits is OpenSSL's ceiling; wider exponents are declined.
const rsaMaxExponentBits = 64

// rsaPublicKey parses the RFC 3110 exponent and modulus.
func rsaPublicKey(key *dns.DNSKEY) (e, n *big.Int, ok bool) {
	if key.PublicKey == "" {
		return nil, nil, false
	}
	keybuf, err := base64.StdEncoding.DecodeString(key.PublicKey)
	if err != nil {
		return nil, nil, false
	}
	explen, off, ok := parseRSAExponentLen(keybuf)
	if !ok || explen == 0 || off+explen >= len(keybuf) {
		return nil, nil, false
	}
	return new(big.Int).SetBytes(keybuf[off : off+explen]), new(big.Int).SetBytes(keybuf[off+explen:]), true
}

// RSAExponentBits returns the public exponent length in bits, or 0 when not derivable.
func RSAExponentBits(key *dns.DNSKEY) int {
	if key == nil {
		return 0
	}
	switch key.Algorithm {
	case dns.RSAMD5, dns.RSASHA1, dns.RSASHA1NSEC3SHA1, dns.RSASHA256, dns.RSASHA512:
	default:
		return 0
	}
	e, _, ok := rsaPublicKey(key)
	if !ok {
		return 0
	}
	return e.BitLen()
}

// verifyLargeExponentRSA verifies in math/big what crypto/rsa refuses for its exponent or modulus size.
func verifyLargeExponentRSA(sig *dns.RRSIG, rrset []dns.RR, key *dns.DNSKEY) error {
	if sig.KeyTag != KeyTag(key) || sig.Hdr.Class != key.Hdr.Class || sig.Algorithm != key.Algorithm ||
		key.Flags&dns.FlagZONE == 0 || key.Protocol != 3 || !dns.EqualName(sig.SignerName, key.Hdr.Name) {
		return dns.ErrKey
	}
	e, n, ok := rsaPublicKey(key)
	if !ok || n.Sign() <= 0 {
		return dns.ErrKey
	}
	if e.BitLen() > rsaMaxExponentBits {
		return ErrRSAExponentUnsupported
	}
	sigbuf, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil {
		return err
	}
	size := (n.BitLen() + 7) / 8
	s := new(big.Int).SetBytes(sigbuf)
	if len(sigbuf) != size || s.Cmp(n) >= 0 {
		return dns.ErrSig
	}
	digest, err := signedDataDigest(sig, rrset)
	if err != nil {
		return err
	}
	em := make([]byte, size)
	s.Exp(s, e, n).FillBytes(em)
	// Pad reads only the modulus, so the exponent never reaches crypto/rsa.
	want, err := tssrsa.PKCS1v15Padder{}.Pad(&rsa.PublicKey{N: n}, dns.AlgorithmToHash[sig.Algorithm], digest)
	if err != nil {
		return err
	}
	if !bytes.Equal(em, want) {
		return dns.ErrSig
	}
	return nil
}

// digestCapture is the crypto.Signer handed to Sign only to receive the digest.
type digestCapture struct{ digest []byte }

func (c *digestCapture) Public() crypto.PublicKey { return nil }

func (c *digestCapture) Sign(_ io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	c.digest = append([]byte(nil), digest...)
	return []byte{0}, nil
}

// signedDataDigest takes the RFC 4034 signed-data digest from Sign via a capturing signer.
func signedDataDigest(sig *dns.RRSIG, rrset []dns.RR) ([]byte, error) {
	if len(rrset) == 0 || dns.RRToType(rrset[0]) != sig.TypeCovered {
		return nil, dns.ErrSig
	}
	for _, rr := range rrset {
		hdr := rr.Header()
		hdr.TTL = sig.OrigTTL
		skip := dnsutil.Labels(hdr.Name) - int(sig.Labels)
		if skip < 0 {
			return nil, dns.ErrSig
		}
		if skip > 0 {
			hdr.Name = wildcardOwner(hdr.Name, skip) // RFC 4035 5.3.2 wildcard expansion
		}
	}
	// Sign takes the Labels field from the owner; the signed data has the RRSIG's own (RFC 4035 section 5.3.2).
	owner := rrset[0].Header().Name
	labels := dnsutil.Labels(owner)
	if strings.HasPrefix(owner, "*.") {
		labels--
	}
	if labels != int(sig.Labels) {
		return nil, dns.ErrSig
	}
	local := *sig
	c := &digestCapture{}
	if err := local.Sign(c, rrset, &dns.SignOption{}); err != nil {
		return nil, err
	}
	if c.digest == nil {
		return nil, dns.ErrSig
	}
	return c.digest, nil
}

// wildcardOwner drops the first skip labels of name behind a "*" label.
func wildcardOwner(name string, skip int) string {
	off := 0
	for range skip {
		off, _ = dnsutil.Next(name, off)
	}
	return "*." + name[off:]
}
