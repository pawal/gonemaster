package dnssecutil

import (
	"testing"

	dns "codeberg.org/miekg/dns"
	"codeberg.org/pawal/gonemaster/engine/internal/ianatest"
)

// Every number follows the signing and validation columns of the registry snapshot (RFC 9904).
func TestAlgorithmPolicy(t *testing.T) {
	for _, row := range ianatest.Algorithms(t) {
		for n := int(row.First); n <= int(row.Last); n++ {
			algo := uint8(n)
			if got, want := AlgorithmSigningProhibited(algo), row.Signing == "MUST NOT"; got != want {
				t.Errorf("AlgorithmSigningProhibited(%d) = %v, registry signing %q", algo, got, row.Signing)
			}
			if got, want := AlgorithmValidationProhibited(algo), row.Validation == "MUST NOT"; got != want {
				t.Errorf("AlgorithmValidationProhibited(%d) = %v, registry validation %q", algo, got, row.Validation)
			}
			if got, want := AlgorithmSigningNotRecommended(algo), row.Signing == "NOT RECOMMENDED"; got != want {
				t.Errorf("AlgorithmSigningNotRecommended(%d) = %v, registry signing %q", algo, got, row.Signing)
			}
		}
	}
}

// An algorithm cannot be both MUST NOT and NOT RECOMMENDED for signing.
func TestAlgorithmPolicyDoesNotOverlap(t *testing.T) {
	for algorithm := range 256 {
		algo := uint8(algorithm)
		if AlgorithmSigningProhibited(algo) && AlgorithmSigningNotRecommended(algo) {
			t.Errorf("algorithm %d is both prohibited and not recommended for signing", algo)
		}
	}
}

// Every digest type follows the delegation and validation columns of the registry snapshot (RFC 9904).
func TestDigestPolicy(t *testing.T) {
	for _, row := range ianatest.Digests(t) {
		for n := int(row.First); n <= int(row.Last); n++ {
			digest := uint8(n)
			if got, want := DigestSigningProhibited(digest), row.Delegation == "MUST NOT"; got != want {
				t.Errorf("DigestSigningProhibited(%d) = %v, registry delegation %q", digest, got, row.Delegation)
			}
			if got, want := DigestValidationProhibited(digest), row.Validation == "MUST NOT"; got != want {
				t.Errorf("DigestValidationProhibited(%d) = %v, registry validation %q", digest, got, row.Validation)
			}
		}
	}
}

// RFC 4509 s3 names SHA-256 alone; SHA-384 is stronger without that mandate.
func TestSHA1IsSupersededBySHA256Alone(t *testing.T) {
	for _, c := range []struct {
		digest               uint8
		supersedes, stronger bool
	}{
		{dns.SHA1, false, false},
		{dns.SHA256, true, true},
		{dns.GOST94, false, false},
		{dns.SHA384, false, true},
	} {
		if got := DigestSupersedesSHA1(c.digest); got != c.supersedes {
			t.Errorf("DigestSupersedesSHA1(%d) = %v, want %v", c.digest, got, c.supersedes)
		}
		if got := DigestStrongerThanSHA1(c.digest); got != c.stronger {
			t.Errorf("DigestStrongerThanSHA1(%d) = %v, want %v", c.digest, got, c.stronger)
		}
	}
}
