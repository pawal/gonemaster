package dnssec

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	dns "codeberg.org/miekg/dns"

	"codeberg.org/pawal/gonemaster/engine/badkeys"
	"codeberg.org/pawal/gonemaster/engine/dnsname"
	"codeberg.org/pawal/gonemaster/engine/dnssecchain"
	"codeberg.org/pawal/gonemaster/engine/dnssecutil"
	"codeberg.org/pawal/gonemaster/engine/dsboot"
	"codeberg.org/pawal/gonemaster/engine/internal/parallel"
	"codeberg.org/pawal/gonemaster/engine/logargs"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/nsdiscovery"
	"codeberg.org/pawal/gonemaster/engine/packet"
	"codeberg.org/pawal/gonemaster/engine/profile"
	"codeberg.org/pawal/gonemaster/engine/recursor"
	"codeberg.org/pawal/gonemaster/engine/test/internal/runner"
	"codeberg.org/pawal/gonemaster/engine/test/internal/testcase"
	"codeberg.org/pawal/gonemaster/engine/test/internal/testlogger"
	"codeberg.org/pawal/gonemaster/engine/util"
	"codeberg.org/pawal/gonemaster/engine/zone"
)

const moduleName = "DNSSEC"

type algoProperty struct {
	description string
	mnemonic    string
}

type rsaKeySizeDetails struct {
	minSize int
	maxSize int
	recSize int
}

var (
	glueNameservers       = nsdiscovery.GlueNameservers
	apexNameservers       = nsdiscovery.ApexNameservers
	parentNameservers     = nsdiscovery.ParentNameservers
	delegationNameservers = nsdiscovery.DelegationNameservers
	zoneNameservers       = nsdiscovery.ZoneNameservers
	authoritativeNS       = func(ctx context.Context, z *zone.Zone) ([]nameserver.Nameserver, error) {
		items, err := nsdiscovery.ZoneNameservers(ctx, z)
		if err != nil {
			return nil, err
		}
		return nameserversFromNSItems(ctx, z, items), nil
	}
	zoneQueryOne          = defaultZoneQueryOne
	zoneQueryAll          = defaultZoneQueryAll
	zoneParent            = defaultZoneParent
	parentApexNameservers = defaultParentApexNameservers
	hasFakeAddresses      = defaultHasFakeAddresses
)

var algoProperties = map[uint8]algoProperty{
	0:   {description: "Delete DS", mnemonic: "DELETE"},
	1:   {description: "RSA/MD5", mnemonic: "RSAMD5"},
	2:   {description: "Diffie-Hellman", mnemonic: "DH"},
	3:   {description: "DSA/SHA1", mnemonic: "DSA"},
	4:   {description: "Reserved", mnemonic: "RESERVED"},
	5:   {description: "RSA/SHA1", mnemonic: "RSASHA1"},
	6:   {description: "DSA-NSEC3-SHA1", mnemonic: "DSA-NSEC3-SHA1"},
	7:   {description: "RSASHA1-NSEC3-SHA1", mnemonic: "RSASHA1-NSEC3-SHA1"},
	8:   {description: "RSA/SHA-256", mnemonic: "RSASHA256"},
	9:   {description: "Reserved", mnemonic: "RESERVED"},
	10:  {description: "RSA/SHA-512", mnemonic: "RSASHA512"},
	11:  {description: "Reserved", mnemonic: "RESERVED"},
	12:  {description: "GOST R 34.10-2001", mnemonic: "ECC-GOST"},
	13:  {description: "ECDSA Curve P-256 with SHA-256", mnemonic: "ECDSAP256SHA256"},
	14:  {description: "ECDSA Curve P-384 with SHA-384", mnemonic: "ECDSAP384SHA384"},
	15:  {description: "Ed25519", mnemonic: "ED25519"},
	16:  {description: "Ed448", mnemonic: "ED448"},
	17:  {description: "SM2 signing algo w SM3 hash algo", mnemonic: "SM2SM3"},
	18:  {description: "ML-DSA-44", mnemonic: "MLDSA44"},
	19:  {description: "MTL-ML-DSA-44", mnemonic: "MTLMLDSA44"},
	23:  {description: "GOST R 34.10-2012", mnemonic: "ECC-GOST12"},
	252: {description: "Reserved for Indirect Keys", mnemonic: "INDIRECT"},
	253: {description: "private algorithm", mnemonic: "PRIVATEDNS"},
	254: {description: "private algorithm OID", mnemonic: "PRIVATEOID"},
	255: {description: "Reserved", mnemonic: "RESERVED"},
}

var rsaKeySizeByAlgo = map[uint8]rsaKeySizeDetails{
	5:  {minSize: 512, maxSize: 4096, recSize: 2048},
	7:  {minSize: 512, maxSize: 4096, recSize: 2048},
	8:  {minSize: 512, maxSize: 4096, recSize: 2048},
	10: {minSize: 1024, maxSize: 4096, recSize: 2048},
}

// All runs the DNSSEC test cases in order.
func All(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	var results []*logger.Entry

	if util.ShouldRunTest(ctx, "dnssec07") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC07(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	// Runs before the DS07_NOT_SIGNED short-circuit so a DS at the parent of an
	// unsigned zone (no DNSKEY, or DNSKEY without RRSIG) is caught.
	if util.ShouldRunTest(ctx, "dnssec11") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC11(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if hasTag(results, "DS07_NOT_SIGNED") {
		return results, nil
	}

	if util.ShouldRunTest(ctx, "dnssec19") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC19(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec01") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC01(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec02") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC02(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec03") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC03(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec04") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC04(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec05") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC05(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec06") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC06(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec08") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC08(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec09") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC09(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec10") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC10(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec13") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC13(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec14") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC14(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec15") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC15(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec16") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC16(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec17") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC17(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}
	if util.ShouldRunTest(ctx, "dnssec18") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC18(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec20") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC20(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec21") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC21(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec22") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC22(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec23") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC23(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	if util.ShouldRunTest(ctx, "dnssec24") {
		entries, err := testcase.Run(ctx, func(ctx context.Context) ([]*logger.Entry, error) {
			return DNSSEC24(ctx, z)
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}
	}

	return results, nil
}

// Metadata returns the set of tags emitted by DNSSEC test cases.
func Metadata() map[string][]string {
	return map[string][]string{
		"dnssec01": {
			"DS01_DS_ALGO_2_MISSING",
			"DS01_DS_ALGO_DEPRECATED",
			"DS01_DS_ALGO_NOT_DS",
			"DS01_DS_ALGO_OK",
			"DS01_DS_ALGO_PRIVATE",
			"DS01_DS_ALGO_RESERVED",
			"DS01_DS_ALGO_UNASSIGNED",
			"DS01_KEY_ALGO_DEPRECATED",
			"DS01_KEY_ALGO_NOT_RECOMMENDED",
			"DS01_KEY_ALGO_NOT_ZONE_SIGN",
			"DS01_KEY_ALGO_OK",
			"DS01_KEY_ALGO_PRIVATE",
			"DS01_KEY_ALGO_RESERVED",
			"DS01_KEY_ALGO_UNASSIGNED",
			"DS01_NO_RESPONSE",
			"DS01_PARENT_SERVER_NO_DS",
			"DS01_PARENT_ZONE_NO_DS",
			"DS01_ROOT_N_NO_UNDEL_DS",
			"DS01_UNDEL_N_NO_UNDEL_DS",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec02": {
			"DS02_ALGO_NOT_SUPPORTED_BY_ZM",
			"DS02_DNSKEY_NOT_FOR_ZONE_SIGNING",
			"DS02_DNSKEY_NOT_SEP",
			"DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS",
			"DS02_DS_ALGO_DNSKEY_MISMATCH",
			"DS02_MATCH_DS_DNSKEY",
			"DS02_NO_DNSKEY_FOR_DS",
			"DS02_NO_MATCHING_DNSKEY_RRSIG",
			"DS02_NO_MATCH_DS_DNSKEY",
			"DS02_NO_VALID_DNSKEY_FOR_ANY_DS",
			"DS02_RRSIG_NOT_VALID_BY_DNSKEY",
			"DS02_RSA_EXPONENT_UNSUPPORTED",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec03": {
			"DS03_ERR_MULT_NSEC3",
			"DS03_ILLEGAL_HASH_ALGO",
			"DS03_ILLEGAL_ITERATION_VALUE",
			"DS03_ILLEGAL_SALT_LENGTH",
			"DS03_INCONSISTENT_HASH_ALGO",
			"DS03_INCONSISTENT_ITERATION",
			"DS03_INCONSISTENT_NSEC3_FLAGS",
			"DS03_INCONSISTENT_SALT_LENGTH",
			"DS03_LEGAL_EMPTY_SALT",
			"DS03_LEGAL_HASH_ALGO",
			"DS03_LEGAL_ITERATION_VALUE",
			"DS03_NO_RESPONSE_NSEC_QUERY",
			"DS03_ERROR_RESPONSE_NSEC_QUERY",
			"DS03_NO_DNSSEC_SUPPORT",
			"DS03_NO_NSEC3",
			"DS03_NSEC3_OPT_OUT_DISABLED",
			"DS03_NSEC3_OPT_OUT_ENABLED_NON_TLD",
			"DS03_NSEC3_OPT_OUT_ENABLED_TLD",
			"DS03_SERVER_NO_DNSSEC_SUPPORT",
			"DS03_SERVER_NO_NSEC3",
			"DS03_UNASSIGNED_FLAG_USED",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec04": {
			"RRSIG_EXPIRATION",
			"RRSIG_EXPIRED",
			"REMAINING_SHORT",
			"REMAINING_LONG",
			"DURATION_LONG",
			"DURATION_OK",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec05": {
			"DS05_ALGO_DEPRECATED",
			"DS05_ALGO_NOT_RECOMMENDED",
			"DS05_ALGO_NOT_ZONE_SIGN",
			"DS05_ALGO_OK",
			"DS05_ALGO_PRIVATE",
			"DS05_ALGO_RESERVED",
			"DS05_ALGO_UNASSIGNED",
			"DS05_NO_RESPONSE",
			"DS05_SERVER_NO_DNSSEC",
			"DS05_ZONE_NO_DNSSEC",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec06": {
			"EXTRA_PROCESSING_OK",
			"EXTRA_PROCESSING_BROKEN",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec07": {
			"DS07_DS_FOR_SIGNED_ZONE",
			"DS07_DS_ON_PARENT_SERVER",
			"DS07_INCONSISTENT_DS",
			"DS07_INCONSISTENT_SIGNED",
			"DS07_NON_AUTH_RESPONSE_DNSKEY",
			"DS07_NOT_SIGNED",
			"DS07_NOT_SIGNED_ON_SERVER",
			"DS07_NO_DS_ON_PARENT_SERVER",
			"DS07_NO_DS_FOR_SIGNED_ZONE",
			"DS07_NO_RESPONSE_DNSKEY",
			"DS07_PARENT_PROVES_NO_DELEGATION",
			"DS07_SIGNED",
			"DS07_SIGNED_ON_SERVER",
			"DS07_UNEXP_RCODE_RESP_DNSKEY",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec08": {
			"DS08_ALGO_NOT_SUPPORTED_BY_ZM",
			"DS08_DNSKEY_RRSIG_EXPIRED",
			"DS08_DNSKEY_RRSIG_NOT_YET_VALID",
			"DS08_DNSKEY_RRSIG_VALID",
			"DS08_MISSING_RRSIG_IN_RESPONSE",
			"DS08_NO_MATCHING_DNSKEY",
			"DS08_RRSIG_NOT_VALID_BY_DNSKEY",
			"DS08_RSA_EXPONENT_UNSUPPORTED",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec09": {
			"DS09_ALGO_NOT_SUPPORTED_BY_ZM",
			"DS09_MISSING_RRSIG_IN_RESPONSE",
			"DS09_NO_MATCHING_DNSKEY",
			"DS09_RRSIG_NOT_VALID_BY_DNSKEY",
			"DS09_RSA_EXPONENT_UNSUPPORTED",
			"DS09_SOA_RRSIG_EXPIRED",
			"DS09_SOA_RRSIG_NOT_YET_VALID",
			"DS09_SOA_RRSIG_VALID",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec10": {
			"DS10_ALGO_NOT_SUPPORTED_BY_ZM",
			"DS10_ERR_MULT_NSEC",
			"DS10_ERR_MULT_NSEC3",
			"DS10_EXPECTED_NSEC_NSEC3_MISSING",
			"DS10_HAS_NSEC",
			"DS10_HAS_NSEC3",
			"DS10_INCONSISTENT_NSEC",
			"DS10_INCONSISTENT_NSEC3",
			"DS10_INCONSISTENT_NSEC_NSEC3",
			"DS10_MIXED_NSEC_NSEC3",
			"DS10_NONSTANDARD_NSEC_RESPONSE",
			"DS10_NSEC3PARAM_GIVES_ERR_ANSWER",
			"DS10_NSEC3PARAM_MISMATCHES_APEX",
			"DS10_NSEC3PARAM_QUERY_RESPONSE_ERR",
			"DS10_NSEC3_ERR_TYPE_LIST",
			"DS10_NSEC3_MISMATCHES_APEX",
			"DS10_NSEC3_MISSING_SIGNATURE",
			"DS10_NSEC3_NODATA_MISSING_SOA",
			"DS10_NSEC3_NODATA_WRONG_SOA",
			"DS10_NSEC3_NO_VERIFIED_SIGNATURE",
			"DS10_NSEC3_RRSIG_EXPIRED",
			"DS10_NSEC3_RRSIG_NOT_YET_VALID",
			"DS10_NSEC3_RRSIG_NO_DNSKEY",
			"DS10_NSEC3_RRSIG_VERIFY_ERROR",
			"DS10_NSEC_ERR_TYPE_LIST",
			"DS10_NSEC_GIVES_ERR_ANSWER",
			"DS10_NSEC_MISMATCHES_APEX",
			"DS10_NSEC_MISSING_SIGNATURE",
			"DS10_NSEC_NODATA_MISSING_SOA",
			"DS10_NSEC_NODATA_WRONG_SOA",
			"DS10_NSEC_NO_VERIFIED_SIGNATURE",
			"DS10_NSEC_QUERY_RESPONSE_ERR",
			"DS10_NSEC_RRSIG_EXPIRED",
			"DS10_NSEC_RRSIG_NOT_YET_VALID",
			"DS10_NSEC_RRSIG_NO_DNSKEY",
			"DS10_NSEC_RRSIG_VERIFY_ERROR",
			"DS10_SERVER_NO_DNSSEC",
			"DS10_ZONE_NO_DNSSEC",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec11": {
			"DS11_CONSISTENT_SIGNED",
			"DS11_DS_BUT_UNSIGNED_ZONE",
			"DS11_INCONSISTENT_DS",
			"DS11_INCONSISTENT_SIGNED_ZONE",
			"DS11_NO_PARENT_DS",
			"DS11_NS_WITH_SIGNED_ZONE",
			"DS11_NS_WITH_UNSIGNED_ZONE",
			"DS11_PARENT_WITHOUT_DS",
			"DS11_PARENT_WITH_DS",
			"DS11_UNDETERMINED_DS",
			"DS11_UNDETERMINED_SIGNED_ZONE",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec13": {
			"DS13_ALL_ALGOS_SIGNED",
			"DS13_ALGO_NOT_SIGNED_DNSKEY",
			"DS13_ALGO_NOT_SIGNED_NS",
			"DS13_ALGO_NOT_SIGNED_SOA",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec14": {
			"NO_RESPONSE",
			"NO_RESPONSE_DNSKEY",
			"DNSKEY_RSA_EXPONENT_LARGE",
			"DNSKEY_SMALLER_THAN_REC",
			"DNSKEY_TOO_SMALL_FOR_ALGO",
			"DNSKEY_TOO_LARGE_FOR_ALGO",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"KEY_SIZE_OK",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec15": {
			"DS15_CDS_NON_MUST_DIGEST",
			"DS15_HAS_CDNSKEY_NO_CDS",
			"DS15_HAS_CDS_AND_CDNSKEY",
			"DS15_HAS_CDS_NO_CDNSKEY",
			"DS15_INCONSISTENT_CDNSKEY",
			"DS15_INCONSISTENT_CDS",
			"DS15_MISMATCH_CDS_CDNSKEY",
			"DS15_NO_CDS_CDNSKEY",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec16": {
			"DS16_CDS_INVALID_RRSIG",
			"DS16_CDS_MATCHES_NON_SEP_DNSKEY",
			"DS16_CDS_MATCHES_NON_ZONE_DNSKEY",
			"DS16_CDS_MATCHES_NO_DNSKEY",
			"DS16_CDS_NOT_SIGNED_BY_CDS",
			"DS16_CDS_SIGNED_BY_UNKNOWN_DNSKEY",
			"DS16_CDS_UNSIGNED",
			"DS16_CDS_WITHOUT_DNSKEY",
			"DS16_DELETE_CDS",
			"DS16_DNSKEY_NOT_SIGNED_BY_CDS",
			"DS16_MIXED_DELETE_CDS",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec17": {
			"DS17_CDNSKEY_INVALID_RRSIG",
			"DS17_CDNSKEY_IS_NON_SEP",
			"DS17_CDNSKEY_IS_NON_ZONE",
			"DS17_CDNSKEY_MATCHES_NO_DNSKEY",
			"DS17_CDNSKEY_NOT_SIGNED_BY_CDNSKEY",
			"DS17_CDNSKEY_SIGNED_BY_UNKNOWN_DNSKEY",
			"DS17_CDNSKEY_UNSIGNED",
			"DS17_CDNSKEY_WITHOUT_DNSKEY",
			"DS17_DELETE_CDNSKEY",
			"DS17_DNSKEY_NOT_SIGNED_BY_CDNSKEY",
			"DS17_MIXED_DELETE_CDNSKEY",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec18": {
			"DS18_CDS_MATCHES_DS",
			"DS18_CDS_ROLLOVER_SIGNALED",
			"DS18_CDNSKEY_MATCHES_DS",
			"DS18_CDNSKEY_ROLLOVER_SIGNALED",
			"DS18_MATCH_CDNSKEY_RRSIG_DS",
			"DS18_MATCH_CDS_RRSIG_DS",
			"DS18_NO_MATCH_CDS_RRSIG_DS",
			"DS18_NO_MATCH_CDNSKEY_RRSIG_DS",
			"DS18_NO_CDS_CDNSKEY_BUT_ROLLOVER_EVIDENCE",
			"DS18_ROLLOVER_EVIDENCE_DOUBLE_SIG",
			"DS18_ROLLOVER_EVIDENCE_DS_WITHOUT_DNSKEY",
			"DS18_ROLLOVER_EVIDENCE_DNSKEY_WITHOUT_DS",
			"DS18_ROLLOVER_EVIDENCE_MULTI_KSK",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec19": {
			"DS19_BADKEY_BLOCKLIST",
			"DS19_BADKEY_FERMAT",
			"DS19_BADKEY_PATTERN",
			"DS19_BADKEY_ROCA",
			"DS19_BADKEY_RSA_INVALID",
			"DS19_BADKEY_SMALL_D",
			"DS19_BADKEY_SMALL_FACTORS",
			"DS19_BLOCKLIST_NOT_FOUND",
			"DS19_KEY_OK",
			"DS19_NO_DNSKEY",
			"DS19_NO_RESPONSE",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec20": {
			"DS20_BITMAP_OK",
			"DS20_NO_BITMAP",
			"DS20_NO_DNSSEC",
			"DS20_NSEC3_BITMAP_MISMATCHES_RRTYPE",
			"DS20_NSEC_BITMAP_MISMATCHES_RRTYPE",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec21": {
			"DS21_ALGO_NOT_SUPPORTED",
			"DS21_DS_RRSIG_EXPIRED",
			"DS21_DS_RRSIG_NOT_VALID_BY_DNSKEY",
			"DS21_DS_RRSIG_NOT_VERIFIABLE",
			"DS21_DS_RRSIG_NOT_YET_VALID",
			"DS21_DS_RRSIG_VERIFIED",
			"DS21_NO_DNSKEY_FOR_DS_RRSIG",
			"DS21_NO_DS_RRSIG",
			"DS21_NO_PARENT_ZONE",
			"DS21_PARENT_DNSKEY_MISSING",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec22": {
			"DS22_NO_IN_DOMAIN_NS",
			"DS22_NS_ADDRESS_CHAIN_BROKEN",
			"DS22_NS_ADDRESS_INSECURE",
			"DS22_NS_ADDRESS_ORPHAN_ZONE",
			"DS22_NS_ADDRESS_REFERRED",
			"DS22_NS_ADDRESS_RRSIG_EXPIRED",
			"DS22_NS_ADDRESS_RRSIG_NOT_VALID_BY_DNSKEY",
			"DS22_NS_ADDRESS_UNSIGNED",
			"DS22_NS_ADDRESS_VALIDATES",
			"DS22_ZONE_NOT_SECURE",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec23": {
			"DS23_DENIAL_CASE_SENSITIVE",
			"DS23_DENIAL_PROOF_CONSISTENT",
			"DS23_MULTIPLE_NSEC3PARAM",
			"DS23_NO_DENIAL_PROOF",
			"DS23_NSEC3_CHAIN_NOT_PUBLISHED",
			"DS23_NSEC3_DUPLICATE_NEXT",
			"DS23_NSEC3_MIXED_PARAMETERS",
			"DS23_NSEC3_RANGES_OVERLAP",
			"DS23_NSEC_RANGES_OVERLAP",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
		"dnssec24": {
			"DS24_APEX_UNAVAILABLE",
			"DS24_BOOTSTRAP_READY",
			"DS24_DELEGATION_SECURE",
			"DS24_DELETE_REQUESTED",
			"DS24_NO_CDS_CDNSKEY",
			"DS24_NO_SIGNAL",
			"DS24_ONLY_IN_DOMAIN_NS",
			"DS24_SIGNAL_AT_ZONE_CUT",
			"DS24_SIGNAL_CHAIN_BROKEN",
			"DS24_SIGNAL_MISMATCH",
			"DS24_SIGNAL_MISSING",
			"DS24_SIGNAL_NAME_TOO_LONG",
			"DS24_SIGNAL_UNSIGNED",
			"DS24_SIGNAL_VALIDATED",
			"DS24_SIGNAL_ZONE_INSECURE",
			"DS24_SIGNAL_ZONE_UNREACHABLE",
			"IPV4_DISABLED",
			"IPV6_DISABLED",
			"TEST_CASE_END",
			"TEST_CASE_START",
		},
	}
}

// DNSSEC01 runs the DNSSEC01 test case.
func DNSSEC01(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC01"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var ignoredParentNS []string
	var respondsWithoutValidDS []string
	var respondsWithDS []string

	algo2DS := map[uint16][]string{}
	nonAlgo2DS := map[uint16][]string{}

	sets := map[string]map[uint8]map[uint16][]string{
		"DS01_DS_ALGO_DEPRECATED": {},
		"DS01_DS_ALGO_RESERVED":   {},
		"DS01_DS_ALGO_UNASSIGNED": {},
		"DS01_DS_ALGO_PRIVATE":    {},
		"DS01_DS_ALGO_NOT_DS":     {},
		"DS01_DS_ALGO_OK":         {},
	}

	// Classification of the DS algorithm field (the referenced DNSKEY algorithm).
	keyAlgoSets := map[string]map[uint8]map[uint16][]string{
		"DS01_KEY_ALGO_OK":              {},
		"DS01_KEY_ALGO_NOT_RECOMMENDED": {},
		"DS01_KEY_ALGO_DEPRECATED":      {},
		"DS01_KEY_ALGO_NOT_ZONE_SIGN":   {},
		"DS01_KEY_ALGO_PRIVATE":         {},
		"DS01_KEY_ALGO_RESERVED":        {},
		"DS01_KEY_ALGO_UNASSIGNED":      {},
	}

	parentNS, err := parentNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	var undelegatedDS []dns.RR
	if z != nil {
		parent, perr := zoneParent(ctx, z)
		if perr == nil && parent != nil {
			parentNSList, nerr := parent.NS(ctx)
			if nerr == nil {
				for _, ns := range parentNSList {
					records := ns.FakeDSRecords(z.Name.String())
					if len(records) == 0 {
						continue
					}
					undelegatedDS = records
					nsLabel := "-"
					for _, rr := range records {
						ds, ok := rr.(*dns.DS)
						if !ok {
							continue
						}
						digest := ds.DigestType
						keytag := ds.KeyTag
						tag := dnssec01TagForDigest(digest)
						if sets[tag][digest] == nil {
							sets[tag][digest] = map[uint16][]string{}
						}
						sets[tag][digest][keytag] = append(sets[tag][digest][keytag], nsLabel)
						algo := ds.Algorithm
						algoTag := dnssec01TagForKeyAlgorithm(algo)
						if keyAlgoSets[algoTag][algo] == nil {
							keyAlgoSets[algoTag][algo] = map[uint16][]string{}
						}
						keyAlgoSets[algoTag][algo][keytag] = append(keyAlgoSets[algoTag][algo][keytag], nsLabel)
						if digest == 2 {
							algo2DS[keytag] = append(algo2DS[keytag], nsLabel)
						} else {
							nonAlgo2DS[keytag] = append(nonAlgo2DS[keytag], nsLabel)
						}
					}
					respondsWithDS = append(respondsWithDS, nsLabel)
					parentNS = nil
					break
				}
			}
		}
	}

	if len(parentNS) > 0 {
		type parentOutcome struct {
			ignoredParentNS      []string
			respondsWithoutValid []string
			respondsWith         []string
			sets                 map[string]map[uint8]map[uint16][]string
			keyAlgoSets          map[string]map[uint8]map[uint16][]string
			algo2DS              map[uint16][]string
			nonAlgo2DS           map[uint16][]string
		}

		nsByIP := nameserversByIP(parentNS)
		outcomes := make([]parentOutcome, len(nsByIP))
		tasks := make([]runner.Task, len(nsByIP))
		for i, matchingNS := range nsByIP {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				if len(matchingNS) == 0 {
					return nil
				}
				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := matchingNS[0]
				outcome := parentOutcome{
					sets:        map[string]map[uint8]map[uint16][]string{},
					keyAlgoSets: map[string]map[uint8]map[uint16][]string{},
					algo2DS:     map[uint16][]string{},
					nonAlgo2DS:  map[uint16][]string{},
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DS"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				matchingStrings := nsStrings(matchingNS)

				dnssecOn := true
				resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.HasEdns() || !resp.DO() || !resp.AA() {
					outcome.ignoredParentNS = append(outcome.ignoredParentNS, matchingStrings...)
					outcomes[i] = outcome
					return nil
				}

				rrs := resp.GetRecords("DS", "answer")
				validDS := false
				for _, rr := range rrs {
					ds, ok := rr.(*dns.DS)
					if !ok {
						continue
					}
					owner := dnsname.New(ds.Hdr.Name)
					if strings.EqualFold(owner.String(), z.Name.String()) {
						validDS = true
						break
					}
				}

				if !validDS {
					outcome.respondsWithoutValid = append(outcome.respondsWithoutValid, matchingStrings...)
					outcomes[i] = outcome
					return nil
				}

				outcome.respondsWith = append(outcome.respondsWith, matchingStrings...)

				for _, rr := range rrs {
					ds, ok := rr.(*dns.DS)
					if !ok {
						continue
					}
					digest := ds.DigestType
					keytag := ds.KeyTag
					tag := dnssec01TagForDigest(digest)
					if outcome.sets[tag] == nil {
						outcome.sets[tag] = map[uint8]map[uint16][]string{}
					}
					if outcome.sets[tag][digest] == nil {
						outcome.sets[tag][digest] = map[uint16][]string{}
					}
					outcome.sets[tag][digest][keytag] = append(outcome.sets[tag][digest][keytag], matchingStrings...)
					algo := ds.Algorithm
					algoTag := dnssec01TagForKeyAlgorithm(algo)
					if outcome.keyAlgoSets[algoTag] == nil {
						outcome.keyAlgoSets[algoTag] = map[uint8]map[uint16][]string{}
					}
					if outcome.keyAlgoSets[algoTag][algo] == nil {
						outcome.keyAlgoSets[algoTag][algo] = map[uint16][]string{}
					}
					outcome.keyAlgoSets[algoTag][algo][keytag] = append(outcome.keyAlgoSets[algoTag][algo][keytag], matchingStrings...)
					if digest == 2 {
						outcome.algo2DS[keytag] = append(outcome.algo2DS[keytag], matchingStrings...)
					} else {
						outcome.nonAlgo2DS[keytag] = append(outcome.nonAlgo2DS[keytag], matchingStrings...)
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			ignoredParentNS = append(ignoredParentNS, outcome.ignoredParentNS...)
			respondsWithoutValidDS = append(respondsWithoutValidDS, outcome.respondsWithoutValid...)
			respondsWithDS = append(respondsWithDS, outcome.respondsWith...)

			for tag, digestMap := range outcome.sets {
				if sets[tag] == nil {
					sets[tag] = map[uint8]map[uint16][]string{}
				}
				for digest, keytagMap := range digestMap {
					if sets[tag][digest] == nil {
						sets[tag][digest] = map[uint16][]string{}
					}
					for keytag, nsList := range keytagMap {
						sets[tag][digest][keytag] = append(sets[tag][digest][keytag], nsList...)
					}
				}
			}
			for tag, algoMap := range outcome.keyAlgoSets {
				if keyAlgoSets[tag] == nil {
					keyAlgoSets[tag] = map[uint8]map[uint16][]string{}
				}
				for algo, keytagMap := range algoMap {
					if keyAlgoSets[tag][algo] == nil {
						keyAlgoSets[tag][algo] = map[uint16][]string{}
					}
					for keytag, nsList := range keytagMap {
						keyAlgoSets[tag][algo][keytag] = append(keyAlgoSets[tag][algo][keytag], nsList...)
					}
				}
			}
			for keytag, nsList := range outcome.algo2DS {
				algo2DS[keytag] = append(algo2DS[keytag], nsList...)
			}
			for keytag, nsList := range outcome.nonAlgo2DS {
				nonAlgo2DS[keytag] = append(nonAlgo2DS[keytag], nsList...)
			}
		}
	}

	tagKeys := slices.Sorted(maps.Keys(sets))
	for _, tag := range tagKeys {
		values := sets[tag]
		digestKeys := make([]int, 0, len(values))
		for digest := range values {
			digestKeys = append(digestKeys, int(digest))
		}
		sort.Ints(digestKeys)
		for _, digestKey := range digestKeys {
			digest := uint8(digestKey)
			keytags := values[digest]
			keytagKeys := make([]int, 0, len(keytags))
			for keytag := range keytags {
				keytagKeys = append(keytagKeys, int(keytag))
			}
			sort.Ints(keytagKeys)
			for _, keytagKey := range keytagKeys {
				keytag := uint16(keytagKey)
				args := map[string]any{
					"keytag":        keytag,
					"ds_algo_num":   digest,
					"ds_algo_descr": digestDescription(digest),
				}
				setTypedServersFromNames(args, keytags[keytag])
				if err := appendLog(ctx, &results, testcase, tag, args); err != nil {
					return results, err
				}
			}
		}
	}

	keyAlgoTagKeys := slices.Sorted(maps.Keys(keyAlgoSets))
	for _, tag := range keyAlgoTagKeys {
		values := keyAlgoSets[tag]
		algoKeys := make([]int, 0, len(values))
		for algo := range values {
			algoKeys = append(algoKeys, int(algo))
		}
		sort.Ints(algoKeys)
		for _, algoKey := range algoKeys {
			algo := uint8(algoKey)
			keytags := values[algo]
			keytagKeys := make([]int, 0, len(keytags))
			for keytag := range keytags {
				keytagKeys = append(keytagKeys, int(keytag))
			}
			sort.Ints(keytagKeys)
			for _, keytagKey := range keytagKeys {
				keytag := uint16(keytagKey)
				args := map[string]any{
					"keytag":            keytag,
					"ds_key_algo_num":   algo,
					"ds_key_algo_descr": algoPropertyFor(algo).description,
				}
				setTypedServersFromNames(args, keytags[keytag])
				if err := appendLog(ctx, &results, testcase, tag, args); err != nil {
					return results, err
				}
			}
		}
	}

	for keytag, nsList := range nonAlgo2DS {
		missing := differenceStrings(nsList, algo2DS[keytag])
		if len(missing) == 0 {
			continue
		}
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedServersFromNames(args, missing)
		if err := appendLog(ctx, &results, testcase, "DS01_DS_ALGO_2_MISSING", args); err != nil {
			return results, err
		}
	}

	if len(respondsWithoutValidDS) == 0 && len(respondsWithDS) == 0 && len(ignoredParentNS) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, ignoredParentNS)
		if err := appendLog(ctx, &results, testcase, "DS01_NO_RESPONSE", args); err != nil {
			return results, err
		}
	}

	if z != nil && z.Name.String() == "." && len(undelegatedDS) == 0 {
		if err := appendLog(ctx, &results, testcase, "DS01_ROOT_N_NO_UNDEL_DS", map[string]any{}); err != nil {
			return results, err
		}
	}

	if z != nil && z.Name.String() != "." && hasFakeAddresses(z) && len(undelegatedDS) == 0 {
		if err := appendLog(ctx, &results, testcase, "DS01_UNDEL_N_NO_UNDEL_DS", map[string]any{}); err != nil {
			return results, err
		}
	}

	if len(respondsWithoutValidDS) > 0 {
		tag := "DS01_PARENT_ZONE_NO_DS"
		if len(respondsWithDS) > 0 {
			tag = "DS01_PARENT_SERVER_NO_DS"
		}
		args := map[string]any{}
		setTypedServersFromNames(args, respondsWithoutValidDS)
		if err := appendLog(ctx, &results, testcase, tag, args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC02 runs the DNSSEC02 test case.
func DNSSEC02(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC02"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var dsRecords []*dns.DS
	noDNSKEYForDS := map[uint16][]string{}
	noMatchDSDNSKEY := map[uint16][]string{}
	dsAlgoMismatch := map[uint16]map[[2]uint8][]string{}
	dnskeyNotForZoneSigning := map[uint16][]string{}
	dnskeyNotSEP := map[uint16][]string{}
	noMatchingDNSKEYRRSIG := map[uint16][]string{}
	algoNotSupportedByZM := map[uint16]map[uint8][]string{}
	rrsigNotValidByDNSKEY := map[keytagReason][]string{}
	rsaExponentUnsupported := map[uint16][]string{}
	respondingChildNS := map[string]bool{}
	hasDNSKEYMatchDS := map[string]bool{}
	hasRRSIGMatchDS := map[string]bool{}
	rrsigMatchDS := map[uint16][]string{}
	hasRRSIGUnsupportedDS := map[string]bool{}
	hasRRSIGHardFailDS := map[string]bool{}
	var nsDNSKEY []string
	var nsRRSIG []string

	parentNS, err := parentNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	if len(parentNS) > 0 {
		type parentOutcome struct {
			dsRecords []*dns.DS
		}

		nsByIP := nameserversByIP(parentNS)
		outcomes := make([]parentOutcome, len(nsByIP))
		tasks := make([]runner.Task, len(nsByIP))
		for i, matchingNS := range nsByIP {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				if len(matchingNS) == 0 {
					return nil
				}
				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := matchingNS[0]
				outcome := parentOutcome{}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DS"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.HasEdns() || !resp.DO() || !resp.AA() {
					outcomes[i] = outcome
					return nil
				}

				tmpDSRecords := resp.GetRecordsForName("DS", z.Name, "answer")
				if len(tmpDSRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range tmpDSRecords {
					ds, ok := rr.(*dns.DS)
					if !ok {
						continue
					}
					outcome.dsRecords = append(outcome.dsRecords, ds)
				}
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			for _, ds := range outcome.dsRecords {
				if !containsDS(dsRecords, ds) {
					dsRecords = append(dsRecords, ds)
				}
			}
		}
	}

	continueWithChildTests := len(dsRecords) > 0
	if continueWithChildTests {
		nssDel, err := glueNameservers(ctx, z)
		if err != nil {
			return results, err
		}
		nssChild, err := apexNameservers(ctx, z)
		if err != nil {
			return results, err
		}

		nss := map[string]nameserver.Nameserver{}
		for _, ns := range append(nssDel, nssChild...) {
			nss[ns.String()] = ns
		}

		keys := slices.Sorted(maps.Keys(nss))

		type childOutcome struct {
			nsIP                    string
			responding              bool
			hasDNSKEYMatchDS        bool
			hasRRSIGMatchDS         bool
			rrsigMatchDS            map[uint16]bool
			noDNSKEYForDS           map[uint16]bool
			noMatchDSDNSKEY         map[uint16]bool
			dsAlgoMismatch          map[uint16]map[[2]uint8]bool
			dnskeyNotForZoneSigning map[uint16]bool
			dnskeyNotSEP            map[uint16]bool
			noMatchingDNSKEYRRSIG   map[uint16]bool
			algoNotSupportedByZM    map[uint16]map[uint8]bool
			rrsigNotValidByDNSKEY   map[keytagReason]bool
			rsaExponentUnsupported  map[uint16]bool
			hasRRSIGUnsupportedDS   bool
		}

		var ordered []nameserver.Nameserver
		ipAlreadyProcessed := map[string]bool{}
		for _, key := range keys {
			ns := nss[key]
			nsIP := ns.Address.String()
			if ipAlreadyProcessed[nsIP] {
				continue
			}
			ipAlreadyProcessed[nsIP] = true
			ordered = append(ordered, ns)
		}

		outcomes := make([]childOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := childOutcome{
					nsIP:                    ns.Address.String(),
					rrsigMatchDS:            map[uint16]bool{},
					noDNSKEYForDS:           map[uint16]bool{},
					noMatchDSDNSKEY:         map[uint16]bool{},
					dsAlgoMismatch:          map[uint16]map[[2]uint8]bool{},
					dnskeyNotForZoneSigning: map[uint16]bool{},
					dnskeyNotSEP:            map[uint16]bool{},
					noMatchingDNSKEYRRSIG:   map[uint16]bool{},
					algoNotSupportedByZM:    map[uint16]map[uint8]bool{},
					rrsigNotValidByDNSKEY:   map[keytagReason]bool{},
					rsaExponentUnsupported:  map[uint16]bool{},
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DNSKEY"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				useVC := false
				resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.HasEdns() || !resp.DO() || !resp.AA() || resp.TC() {
					outcomes[i] = outcome
					return nil
				}

				dnskeyRRs := resp.GetRecordsForName("DNSKEY", z.Name, "answer")
				if len(dnskeyRRs) == 0 {
					outcomes[i] = outcome
					return nil
				}

				var dnskeyRecords []*dns.DNSKEY
				for _, rr := range dnskeyRRs {
					if key, ok := rr.(*dns.DNSKEY); ok {
						dnskeyRecords = append(dnskeyRecords, key)
					}
				}
				if len(dnskeyRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}

				outcome.responding = true

				rrsigRRs := resp.GetRecordsForName("RRSIG", z.Name, "answer")
				var dnskeyRRSIG []*dns.RRSIG
				for _, rr := range rrsigRRs {
					if sig, ok := rr.(*dns.RRSIG); ok {
						dnskeyRRSIG = append(dnskeyRRSIG, sig)
					}
				}

				dnskeyMatchingDS := map[*dns.DNSKEY]uint16{}

				for _, ds := range dsRecords {
					var matchingDNSKEY *dns.DNSKEY
					var matchingKeytagDNSKEYs []*dns.DNSKEY
					matchDSDNSKEY := false
					hasAlgoMatchCandidate := false

					for _, key := range dnskeyRecords {
						if ds.KeyTag == keyTag(key) {
							matchingKeytagDNSKEYs = append(matchingKeytagDNSKEYs, key)
						}
					}

					for _, key := range matchingKeytagDNSKEYs {
						// RFC 4034 section 5.2: the DS algorithm field must equal
						// the DNSKEY algorithm, otherwise validators ignore the DS.
						if ds.Algorithm != key.Algorithm {
							if outcome.dsAlgoMismatch[ds.KeyTag] == nil {
								outcome.dsAlgoMismatch[ds.KeyTag] = map[[2]uint8]bool{}
							}
							outcome.dsAlgoMismatch[ds.KeyTag][[2]uint8{ds.Algorithm, key.Algorithm}] = true
							continue
						}
						hasAlgoMatchCandidate = true
						if dsDigestMatchesDNSKEY(ds, key) {
							matchingDNSKEY = key
							matchDSDNSKEY = true
							break
						}
					}

					if matchingDNSKEY == nil && len(matchingKeytagDNSKEYs) > 0 {
						matchingDNSKEY = matchingKeytagDNSKEYs[0]
					}

					if matchingDNSKEY == nil {
						outcome.noDNSKEYForDS[ds.KeyTag] = true
						continue
					}

					if !matchDSDNSKEY && hasAlgoMatchCandidate {
						outcome.noMatchDSDNSKEY[ds.KeyTag] = true
					}

					if matchingDNSKEY.Flags&dns.FlagZONE == 0 {
						outcome.dnskeyNotForZoneSigning[ds.KeyTag] = true
						continue
					}
					if matchingDNSKEY.Flags&dns.FlagSEP == 0 {
						outcome.dnskeyNotSEP[ds.KeyTag] = true
					}

					// A DS whose only keytag candidates mismatch on algorithm is
					// ignored by validators; do not count it as a match.
					if !matchDSDNSKEY && !hasAlgoMatchCandidate {
						continue
					}

					dnskeyMatchingDS[matchingDNSKEY] = keyTag(matchingDNSKEY)
					outcome.hasDNSKEYMatchDS = true
				}

				rrset := dnskeyRRset(dnskeyRecords)
				testTime := packetTime(ctx, resp)
				sigs := capRRSIGs(ctx, dnskeyRRSIG)
				perTag := map[[2]uint16]int{}
				for _, dnskey := range dnskeyRecords {
					keytag, ok := dnskeyMatchingDS[dnskey]
					if !ok {
						continue
					}
					tagAlgo := [2]uint16{keytag, uint16(dnskey.Algorithm)}
					perTag[tagAlgo]++
					if perTag[tagAlgo] > dnssecutil.MaxKeysPerTag {
						limitReached(ctx, boundKeysPerTag, dnssecutil.MaxKeysPerTag, perTag[tagAlgo])
						continue
					}

					foundMatch := false
					for _, sig := range sigs {
						if sig.KeyTag != keytag || sig.Algorithm != dnskey.Algorithm {
							continue
						}
						_, errs := verifyCandidates(sig, rrset, []*dns.DNSKEY{dnskey}, testTime)
						if len(errs) == 0 {
							foundMatch = true
							continue
						}
						if err := errs[0]; errors.Is(err, dns.ErrAlg) {
							if outcome.algoNotSupportedByZM[keytag] == nil {
								outcome.algoNotSupportedByZM[keytag] = map[uint8]bool{}
							}
							outcome.algoNotSupportedByZM[keytag][sig.Algorithm] = true
						} else if errors.Is(err, dnssecutil.ErrRSAExponentUnsupported) {
							// RSA exponent we cannot verify locally: indeterminate, not a failure.
							outcome.rsaExponentUnsupported[keytag] = true
						} else {
							outcome.rrsigNotValidByDNSKEY[keytagReason{keytag, sigFailReason(err)}] = true
						}
					}

					switch {
					case foundMatch:
						outcome.hasRRSIGMatchDS = true
						outcome.rrsigMatchDS[keytag] = true
					case outcome.rsaExponentUnsupported[keytag] && !hasKeytag(outcome.rrsigNotValidByDNSKEY, keytag) && outcome.algoNotSupportedByZM[keytag] == nil:
						// Sole reason this DS-linked key did not verify is the unsupported
						// exponent; leave it indeterminate rather than raising a failure.
						outcome.hasRRSIGUnsupportedDS = true
					default:
						outcome.noMatchingDNSKEYRRSIG[keytag] = true
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if !outcome.responding {
				continue
			}

			respondingChildNS[outcome.nsIP] = true
			if outcome.hasDNSKEYMatchDS {
				hasDNSKEYMatchDS[outcome.nsIP] = true
			}
			if outcome.hasRRSIGMatchDS {
				hasRRSIGMatchDS[outcome.nsIP] = true
			}
			if outcome.hasRRSIGUnsupportedDS {
				hasRRSIGUnsupportedDS[outcome.nsIP] = true
			}
			if len(outcome.rrsigNotValidByDNSKEY) > 0 || len(outcome.noMatchingDNSKEYRRSIG) > 0 {
				hasRRSIGHardFailDS[outcome.nsIP] = true
			}

			for keytag := range outcome.noDNSKEYForDS {
				noDNSKEYForDS[keytag] = append(noDNSKEYForDS[keytag], outcome.nsIP)
			}
			for keytag := range outcome.noMatchDSDNSKEY {
				noMatchDSDNSKEY[keytag] = append(noMatchDSDNSKEY[keytag], outcome.nsIP)
			}
			for keytag, algoPairs := range outcome.dsAlgoMismatch {
				if dsAlgoMismatch[keytag] == nil {
					dsAlgoMismatch[keytag] = map[[2]uint8][]string{}
				}
				for pair := range algoPairs {
					dsAlgoMismatch[keytag][pair] = append(dsAlgoMismatch[keytag][pair], outcome.nsIP)
				}
			}
			for keytag := range outcome.dnskeyNotForZoneSigning {
				dnskeyNotForZoneSigning[keytag] = append(dnskeyNotForZoneSigning[keytag], outcome.nsIP)
			}
			for keytag := range outcome.dnskeyNotSEP {
				dnskeyNotSEP[keytag] = append(dnskeyNotSEP[keytag], outcome.nsIP)
			}
			for keytag := range outcome.noMatchingDNSKEYRRSIG {
				noMatchingDNSKEYRRSIG[keytag] = append(noMatchingDNSKEYRRSIG[keytag], outcome.nsIP)
			}
			for keytag, algoMap := range outcome.algoNotSupportedByZM {
				if algoNotSupportedByZM[keytag] == nil {
					algoNotSupportedByZM[keytag] = map[uint8][]string{}
				}
				for algo := range algoMap {
					algoNotSupportedByZM[keytag][algo] = append(algoNotSupportedByZM[keytag][algo], outcome.nsIP)
				}
			}
			for kr := range outcome.rrsigNotValidByDNSKEY {
				rrsigNotValidByDNSKEY[kr] = append(rrsigNotValidByDNSKEY[kr], outcome.nsIP)
			}
			for keytag := range outcome.rsaExponentUnsupported {
				rsaExponentUnsupported[keytag] = append(rsaExponentUnsupported[keytag], outcome.nsIP)
			}
			for keytag := range outcome.rrsigMatchDS {
				rrsigMatchDS[keytag] = append(rrsigMatchDS[keytag], outcome.nsIP)
			}
		}
	}

	for keytag, nsList := range noDNSKEYForDS {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS02_NO_DNSKEY_FOR_DS", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range noMatchDSDNSKEY {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS02_NO_MATCH_DS_DNSKEY", args); err != nil {
			return results, err
		}
	}
	for keytag, algoPairs := range dsAlgoMismatch {
		for pair, nsList := range algoPairs {
			args := map[string]any{
				"keytag":            keytag,
				"ds_key_algo_num":   pair[0],
				"ds_key_algo_mnemo": algoPropertyFor(pair[0]).mnemonic,
				"algo_num":          pair[1],
				"algo_mnemo":        algoPropertyFor(pair[1]).mnemonic,
			}
			setTypedAddressesFromValues(args, nsList)
			if err := appendLog(ctx, &results, testcase, "DS02_DS_ALGO_DNSKEY_MISMATCH", args); err != nil {
				return results, err
			}
		}
	}
	for keytag, nsList := range dnskeyNotForZoneSigning {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS02_DNSKEY_NOT_FOR_ZONE_SIGNING", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range dnskeyNotSEP {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS02_DNSKEY_NOT_SEP", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range noMatchingDNSKEYRRSIG {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS02_NO_MATCHING_DNSKEY_RRSIG", args); err != nil {
			return results, err
		}
	}
	for keytag, algoMap := range algoNotSupportedByZM {
		for algo, nsList := range algoMap {
			prop := algoPropertyFor(algo)
			args := map[string]any{
				"keytag":     keytag,
				"algo_num":   algo,
				"algo_mnemo": prop.mnemonic,
			}
			setTypedAddressesFromValues(args, nsList)
			if err := appendLog(ctx, &results, testcase, "DS02_ALGO_NOT_SUPPORTED_BY_ZM", args); err != nil {
				return results, err
			}
		}
	}
	for _, kr := range sortedKeytagReasons(rrsigNotValidByDNSKEY) {
		args := map[string]any{
			"keytag": kr.keytag,
			"reason": kr.reason,
		}
		setTypedAddressesFromValues(args, rrsigNotValidByDNSKEY[kr])
		if err := appendLog(ctx, &results, testcase, "DS02_RRSIG_NOT_VALID_BY_DNSKEY", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range rsaExponentUnsupported {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS02_RSA_EXPONENT_UNSUPPORTED", args); err != nil {
			return results, err
		}
	}

	for nsIP := range respondingChildNS {
		if !hasDNSKEYMatchDS[nsIP] {
			nsDNSKEY = append(nsDNSKEY, nsIP)
		}
		// A DS-linked key that only failed the unsupported-exponent check is
		// indeterminate: do not claim the DNSKEY RRset is unsigned by any DS.
		if !hasRRSIGMatchDS[nsIP] && !(hasRRSIGUnsupportedDS[nsIP] && !hasRRSIGHardFailDS[nsIP]) {
			nsRRSIG = append(nsRRSIG, nsIP)
		}
	}

	if len(nsDNSKEY) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, nsDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS02_NO_VALID_DNSKEY_FOR_ANY_DS", args); err != nil {
			return results, err
		}
	} else if len(nsRRSIG) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, nsRRSIG)
		if err := appendLog(ctx, &results, testcase, "DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS", args); err != nil {
			return results, err
		}
	}

	// One entry per validating key, so a dead DS beside a good one is not read as an all-clear.
	for _, keytag := range slices.Sorted(maps.Keys(rrsigMatchDS)) {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, rrsigMatchDS[keytag])
		if err := appendLog(ctx, &results, testcase, "DS02_MATCH_DS_DNSKEY", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC03 runs the DNSSEC03 test case.
func DNSSEC03(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC03"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var respondsWithoutDNSKEY []string
	var respondsWithDNSKEY []string
	var respondsWithoutNSEC3 []string
	var respondsWithNSEC3 []string
	var multipleNSEC3 []string
	hashAlgorithm := map[uint8][]string{}
	nsec3Flags := map[uint8][]string{}
	nsec3Iterations := map[uint16][]string{}
	nsec3SaltLength := map[int][]string{}
	var noResponseNSECQuery []string
	var errorResponseNSECQuery []string

	nss, err := authoritativeNS(ctx, z)
	if err != nil {
		return results, err
	}

	type nsOutcome struct {
		ns                     string
		respondsWithoutDNSKEY  bool
		respondsWithDNSKEY     bool
		respondsWithoutNSEC3   bool
		respondsWithNSEC3      bool
		multipleNSEC3          bool
		hashAlgorithm          []uint8
		nsec3Flags             []uint8
		nsec3Iterations        []uint16
		nsec3SaltLength        []int
		noResponseNSECQuery    bool
		errorResponseNSECQuery bool
	}

	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, ns := range nss {
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	outcomes := make([]nsOutcome, len(ordered))
	tasks := make([]runner.Task, len(ordered))
	for i, ns := range ordered {
		tasks[i] = func(ctx context.Context, log *logger.Logger) error {
			buf := testlogger.Wrap(log, moduleName, testcase)
			outcome := nsOutcome{ns: ns.String()}

			if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DNSKEY", "NSEC"); err != nil {
				return err
			} else if disabled {
				outcomes[i] = outcome
				return nil
			}

			dnssecOn := true
			dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
			if dnskeyResp.Msg == nil || dnskeyResp.Rcode() != "NOERROR" || !dnskeyResp.AA() {
				outcomes[i] = outcome
				return nil
			}

			if len(dnskeyResp.GetRecordsForName("DNSKEY", z.Name, "answer")) == 0 {
				outcome.respondsWithoutDNSKEY = true
				outcomes[i] = outcome
				return nil
			}

			outcome.respondsWithDNSKEY = true

			nsecResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "NSEC", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
			if nsecResp.Msg == nil {
				outcome.noResponseNSECQuery = true
				outcomes[i] = outcome
				return nil
			}
			if nsecResp.Rcode() != "NOERROR" || !nsecResp.AA() {
				outcome.errorResponseNSECQuery = true
				outcomes[i] = outcome
				return nil
			}

			nsec3RRs := nsecResp.GetRecords("NSEC3", "authority")
			if len(nsec3RRs) == 0 {
				outcome.respondsWithoutNSEC3 = true
				outcomes[i] = outcome
				return nil
			}

			outcome.respondsWithNSEC3 = true
			if len(nsec3RRs) > 1 {
				outcome.multipleNSEC3 = true
			}

			// Every chain in the response is sampled, not just the first record.
			for _, record := range nsec3RRs {
				rr, ok := record.(*dns.NSEC3)
				if !ok {
					continue
				}
				outcome.hashAlgorithm = appendDistinct(outcome.hashAlgorithm, rr.Hash)
				outcome.nsec3Flags = appendDistinct(outcome.nsec3Flags, rr.Flags)
				outcome.nsec3Iterations = appendDistinct(outcome.nsec3Iterations, rr.Iterations)

				// RFC 5155 section 3.1.5 counts the salt in octets, and Salt is hex text.
				outcome.nsec3SaltLength = appendDistinct(outcome.nsec3SaltLength, len(rr.Salt)/2)
			}

			outcomes[i] = outcome
			return nil
		}
	}

	parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
	entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
	if err != nil {
		return results, err
	}
	results = append(results, entries...)

	for _, outcome := range outcomes {
		if outcome.respondsWithoutDNSKEY {
			respondsWithoutDNSKEY = append(respondsWithoutDNSKEY, outcome.ns)
		}
		if outcome.respondsWithDNSKEY {
			respondsWithDNSKEY = append(respondsWithDNSKEY, outcome.ns)
		}
		if outcome.respondsWithoutNSEC3 {
			respondsWithoutNSEC3 = append(respondsWithoutNSEC3, outcome.ns)
		}
		if outcome.respondsWithNSEC3 {
			respondsWithNSEC3 = append(respondsWithNSEC3, outcome.ns)
		}
		if outcome.multipleNSEC3 {
			multipleNSEC3 = append(multipleNSEC3, outcome.ns)
		}
		for _, value := range outcome.hashAlgorithm {
			hashAlgorithm[value] = append(hashAlgorithm[value], outcome.ns)
		}
		for _, value := range outcome.nsec3Flags {
			nsec3Flags[value] = append(nsec3Flags[value], outcome.ns)
		}
		for _, value := range outcome.nsec3Iterations {
			nsec3Iterations[value] = append(nsec3Iterations[value], outcome.ns)
		}
		for _, value := range outcome.nsec3SaltLength {
			nsec3SaltLength[value] = append(nsec3SaltLength[value], outcome.ns)
		}
		if outcome.noResponseNSECQuery {
			noResponseNSECQuery = append(noResponseNSECQuery, outcome.ns)
		}
		if outcome.errorResponseNSECQuery {
			errorResponseNSECQuery = append(errorResponseNSECQuery, outcome.ns)
		}
	}

	if len(respondsWithDNSKEY) == 0 && len(respondsWithoutDNSKEY) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, respondsWithoutDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS03_NO_DNSSEC_SUPPORT", args); err != nil {
			return results, err
		}
	}
	if len(respondsWithDNSKEY) > 0 && len(respondsWithoutDNSKEY) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, respondsWithoutDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS03_SERVER_NO_DNSSEC_SUPPORT", args); err != nil {
			return results, err
		}
	}

	if len(respondsWithNSEC3) == 0 && len(respondsWithoutNSEC3) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, respondsWithoutNSEC3)
		if err := appendLog(ctx, &results, testcase, "DS03_NO_NSEC3", args); err != nil {
			return results, err
		}
	}
	if len(respondsWithNSEC3) > 0 && len(respondsWithoutNSEC3) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, respondsWithoutNSEC3)
		if err := appendLog(ctx, &results, testcase, "DS03_SERVER_NO_NSEC3", args); err != nil {
			return results, err
		}
	}

	if len(multipleNSEC3) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, multipleNSEC3)
		if err := appendLog(ctx, &results, testcase, "DS03_ERR_MULT_NSEC3", args); err != nil {
			return results, err
		}
	}

	if len(hashAlgorithm) > 0 {
		if len(hashAlgorithm) > 1 {
			if err := appendLog(ctx, &results, testcase, "DS03_INCONSISTENT_HASH_ALGO", map[string]any{}); err != nil {
				return results, err
			}
		}

		hashKeys := make([]int, 0, len(hashAlgorithm))
		for algo := range hashAlgorithm {
			hashKeys = append(hashKeys, int(algo))
		}
		sort.Ints(hashKeys)
		for _, algoKey := range hashKeys {
			algo := uint8(algoKey)
			if algo == 1 {
				args := map[string]any{}
				setTypedServersFromNames(args, hashAlgorithm[algo])
				if err := appendLog(ctx, &results, testcase, "DS03_LEGAL_HASH_ALGO", args); err != nil {
					return results, err
				}
			} else {
				args := map[string]any{
					"algo_num": algo,
				}
				setTypedServersFromNames(args, hashAlgorithm[algo])
				if err := appendLog(ctx, &results, testcase, "DS03_ILLEGAL_HASH_ALGO", args); err != nil {
					return results, err
				}
			}
		}
	}

	isTLD := false
	if z != nil {
		if z.Name.String() == "." {
			isTLD = true
		} else if higher, ok := z.Name.NextHigher(); ok && higher.String() == "." {
			isTLD = true
		}
	}

	if len(nsec3Flags) > 0 {
		if len(nsec3Flags) > 1 {
			if err := appendLog(ctx, &results, testcase, "DS03_INCONSISTENT_NSEC3_FLAGS", map[string]any{}); err != nil {
				return results, err
			}
		}

		flagKeys := make([]int, 0, len(nsec3Flags))
		for flag := range nsec3Flags {
			flagKeys = append(flagKeys, int(flag))
		}
		sort.Ints(flagKeys)
		for _, flagKey := range flagKeys {
			flag := uint8(flagKey)
			nsNames := nsec3Flags[flag]

			var bitPositions []int
			for bit := range 8 {
				if flag&(1<<(7-uint(bit))) != 0 {
					bitPositions = append(bitPositions, bit)
				}
			}

			for _, bit := range bitPositions {
				if bit >= 0 && bit <= 6 {
					args := map[string]any{
						"int": bit,
					}
					setTypedServersFromNames(args, nsNames)
					if err := appendLog(ctx, &results, testcase, "DS03_UNASSIGNED_FLAG_USED", args); err != nil {
						return results, err
					}
				}
			}

			optOut := slices.Contains(bitPositions, 7)
			if optOut {
				tag := "DS03_NSEC3_OPT_OUT_ENABLED_NON_TLD"
				if isTLD {
					tag = "DS03_NSEC3_OPT_OUT_ENABLED_TLD"
				}
				args := map[string]any{}
				setTypedServersFromNames(args, nsNames)
				if err := appendLog(ctx, &results, testcase, tag, args); err != nil {
					return results, err
				}
			} else {
				args := map[string]any{}
				setTypedServersFromNames(args, nsNames)
				if err := appendLog(ctx, &results, testcase, "DS03_NSEC3_OPT_OUT_DISABLED", args); err != nil {
					return results, err
				}
			}
		}
	}

	if len(nsec3Iterations) > 0 {
		if len(nsec3Iterations) > 1 {
			if err := appendLog(ctx, &results, testcase, "DS03_INCONSISTENT_ITERATION", map[string]any{}); err != nil {
				return results, err
			}
		}

		iterKeys := make([]int, 0, len(nsec3Iterations))
		for iter := range nsec3Iterations {
			iterKeys = append(iterKeys, int(iter))
		}
		sort.Ints(iterKeys)
		for _, iterKey := range iterKeys {
			iter := uint16(iterKey)
			if iter == 0 {
				args := map[string]any{}
				setTypedServersFromNames(args, nsec3Iterations[iter])
				if err := appendLog(ctx, &results, testcase, "DS03_LEGAL_ITERATION_VALUE", args); err != nil {
					return results, err
				}
			} else {
				args := map[string]any{
					"int": iter,
				}
				setTypedServersFromNames(args, nsec3Iterations[iter])
				if err := appendLog(ctx, &results, testcase, "DS03_ILLEGAL_ITERATION_VALUE", args); err != nil {
					return results, err
				}
			}
		}
	}

	if len(nsec3SaltLength) > 0 {
		if len(nsec3SaltLength) > 1 {
			if err := appendLog(ctx, &results, testcase, "DS03_INCONSISTENT_SALT_LENGTH", map[string]any{}); err != nil {
				return results, err
			}
		}

		saltKeys := slices.Sorted(maps.Keys(nsec3SaltLength))
		for _, salt := range saltKeys {
			if salt == 0 {
				args := map[string]any{}
				setTypedServersFromNames(args, nsec3SaltLength[salt])
				if err := appendLog(ctx, &results, testcase, "DS03_LEGAL_EMPTY_SALT", args); err != nil {
					return results, err
				}
			} else {
				args := map[string]any{
					"int": salt,
				}
				setTypedServersFromNames(args, nsec3SaltLength[salt])
				if err := appendLog(ctx, &results, testcase, "DS03_ILLEGAL_SALT_LENGTH", args); err != nil {
					return results, err
				}
			}
		}
	}

	if len(noResponseNSECQuery) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, noResponseNSECQuery)
		if err := appendLog(ctx, &results, testcase, "DS03_NO_RESPONSE_NSEC_QUERY", args); err != nil {
			return results, err
		}
	}

	if len(errorResponseNSECQuery) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, errorResponseNSECQuery)
		if err := appendLog(ctx, &results, testcase, "DS03_ERROR_RESPONSE_NSEC_QUERY", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC04 runs the DNSSEC04 test case.
func DNSSEC04(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC04"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	dnssecOn := true
	parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel

	var dnskeyResp packet.Packet
	var soaResp packet.Packet

	if parallelism <= 1 {
		var err error
		dnskeyResp, err = zoneQueryOne(ctx, z, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
		if err != nil {
			return results, err
		}
		if dnskeyResp.Msg == nil {
			if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
				return results, err
			}
			return results, nil
		}

		soaResp, err = zoneQueryOne(ctx, z, z.Name.String(), "SOA", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
		if err != nil {
			return results, err
		}
		if soaResp.Msg == nil {
			if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
				return results, err
			}
			return results, nil
		}
	} else {
		// Memoizes the nameservers for the two concurrent queries.
		_, _ = z.NS(ctx)
		tasks := []parallel.Task[packet.Packet]{
			func(ctx context.Context) (packet.Packet, error) {
				return zoneQueryOne(ctx, z, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
			},
			func(ctx context.Context) (packet.Packet, error) {
				return zoneQueryOne(ctx, z, z.Name.String(), "SOA", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
			},
		}

		queryResults := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: parallelism, CancelOnError: false})
		dnskeyResp, soaResp = queryResults[0].Value, queryResults[1].Value
		dnskeyErr, soaErr := queryResults[0].Err, queryResults[1].Err

		if dnskeyErr != nil {
			return results, dnskeyErr
		}
		if dnskeyResp.Msg == nil {
			if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
				return results, err
			}
			return results, nil
		}
		if soaErr != nil {
			return results, soaErr
		}
		if soaResp.Msg == nil {
			if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
				return results, err
			}
			return results, nil
		}
	}

	keySigs := dnskeyResp.GetRecords("RRSIG", "answer")
	soaSigs := soaResp.GetRecords("RRSIG", "answer")

	now := packetTime(ctx, dnskeyResp).Unix()
	remainingShortLimit := int64(profile.FromContext(ctx).TestCasesVars.DNSSEC04.RemainingShort)
	remainingLongLimit := int64(profile.FromContext(ctx).TestCasesVars.DNSSEC04.RemainingLong)
	durationLongLimit := int64(profile.FromContext(ctx).TestCasesVars.DNSSEC04.DurationLong)

	for _, rr := range append(keySigs, soaSigs...) {
		sig, ok := rr.(*dns.RRSIG)
		if !ok {
			continue
		}

		expiration := int64(sig.Expiration)
		types := rrsigTypeString(sig.TypeCovered)
		date := time.Unix(expiration, 0).UTC().Format(time.RFC3339)

		if err := appendLog(ctx, &results, testcase, "RRSIG_EXPIRATION", map[string]any{
			"date":   date,
			"keytag": sig.KeyTag,
			"types":  types,
		}); err != nil {
			return results, err
		}

		remaining := expiration - now
		remainingLogged := false
		if remaining < 0 {
			if err := appendLog(ctx, &results, testcase, "RRSIG_EXPIRED", map[string]any{
				"expiration": expiration,
				"keytag":     sig.KeyTag,
				"types":      types,
			}); err != nil {
				return results, err
			}
			remainingLogged = true
		} else if remaining < remainingShortLimit {
			if err := appendLog(ctx, &results, testcase, "REMAINING_SHORT", map[string]any{
				"duration": remaining,
				"keytag":   sig.KeyTag,
				"types":    types,
			}); err != nil {
				return results, err
			}
			remainingLogged = true
		} else if remaining > remainingLongLimit {
			if err := appendLog(ctx, &results, testcase, "REMAINING_LONG", map[string]any{
				"duration": remaining,
				"keytag":   sig.KeyTag,
				"types":    types,
			}); err != nil {
				return results, err
			}
			remainingLogged = true
		}

		duration := expiration - int64(sig.Inception)
		durationLogged := false
		if duration > durationLongLimit {
			if err := appendLog(ctx, &results, testcase, "DURATION_LONG", map[string]any{
				"duration": duration,
				"keytag":   sig.KeyTag,
				"types":    types,
			}); err != nil {
				return results, err
			}
			durationLogged = true
		}

		if !remainingLogged && !durationLogged {
			if err := appendLog(ctx, &results, testcase, "DURATION_OK", map[string]any{
				"duration": duration,
				"keytag":   sig.KeyTag,
				"types":    types,
			}); err != nil {
				return results, err
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC05 runs the DNSSEC05 test case.
func DNSSEC05(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC05"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var ignoredNS []string
	var respondsWithoutDNSKEY []string
	var respondsWithDNSKEY []string

	sets := map[string]map[uint8]map[uint16][]string{
		"DS05_ALGO_DEPRECATED":      {},
		"DS05_ALGO_RESERVED":        {},
		"DS05_ALGO_UNASSIGNED":      {},
		"DS05_ALGO_NOT_RECOMMENDED": {},
		"DS05_ALGO_PRIVATE":         {},
		"DS05_ALGO_NOT_ZONE_SIGN":   {},
		"DS05_ALGO_OK":              {},
	}

	delItems, err := delegationNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	zoneItems, err := zoneNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := nameserversFromNSItems(ctx, z, append(delItems, zoneItems...))
	groups := nameserversByIP(nss)
	if len(groups) > 0 {
		type nsOutcome struct {
			ignoredNS             []string
			respondsWithoutDNSKEY []string
			respondsWithDNSKEY    []string
			sets                  map[string]map[uint8]map[uint16][]string
		}

		outcomes := make([]nsOutcome, len(groups))
		tasks := make([]runner.Task, len(groups))
		for i, group := range groups {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				if len(group) == 0 {
					return nil
				}
				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := group[0]
				outcome := nsOutcome{
					sets: map[string]map[uint8]map[uint16][]string{},
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DNSKEY"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				matchingStrings := nsStrings(group)

				dnssecOn := true
				resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.AA() {
					outcome.ignoredNS = append(outcome.ignoredNS, matchingStrings...)
					outcomes[i] = outcome
					return nil
				}

				dnskeyRRs := resp.GetRecordsForName("DNSKEY", z.Name, "answer")
				if len(dnskeyRRs) == 0 {
					outcome.respondsWithoutDNSKEY = append(outcome.respondsWithoutDNSKEY, matchingStrings...)
					outcomes[i] = outcome
					return nil
				}

				outcome.respondsWithDNSKEY = append(outcome.respondsWithDNSKEY, matchingStrings...)
				for _, rr := range dnskeyRRs {
					key, ok := rr.(*dns.DNSKEY)
					if !ok {
						continue
					}
					algo := key.Algorithm
					keytag := keyTag(key)
					tag := dnssec05TagForAlgorithm(algo)
					if sets[tag] == nil {
						continue
					}
					if outcome.sets[tag] == nil {
						outcome.sets[tag] = map[uint8]map[uint16][]string{}
					}
					if outcome.sets[tag][algo] == nil {
						outcome.sets[tag][algo] = map[uint16][]string{}
					}
					outcome.sets[tag][algo][keytag] = append(outcome.sets[tag][algo][keytag], matchingStrings...)
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			ignoredNS = append(ignoredNS, outcome.ignoredNS...)
			respondsWithoutDNSKEY = append(respondsWithoutDNSKEY, outcome.respondsWithoutDNSKEY...)
			respondsWithDNSKEY = append(respondsWithDNSKEY, outcome.respondsWithDNSKEY...)
			for tag, algoMap := range outcome.sets {
				if sets[tag] == nil {
					sets[tag] = map[uint8]map[uint16][]string{}
				}
				for algo, keytagMap := range algoMap {
					if sets[tag][algo] == nil {
						sets[tag][algo] = map[uint16][]string{}
					}
					for keytag, nsList := range keytagMap {
						sets[tag][algo][keytag] = append(sets[tag][algo][keytag], nsList...)
					}
				}
			}
		}
	}

	tagKeys := slices.Sorted(maps.Keys(sets))
	for _, tag := range tagKeys {
		algoMap := sets[tag]
		algoKeys := make([]int, 0, len(algoMap))
		for algo := range algoMap {
			algoKeys = append(algoKeys, int(algo))
		}
		sort.Ints(algoKeys)
		for _, algoKey := range algoKeys {
			algo := uint8(algoKey)
			keytagMap := algoMap[algo]
			keytagKeys := make([]int, 0, len(keytagMap))
			for keytag := range keytagMap {
				keytagKeys = append(keytagKeys, int(keytag))
			}
			sort.Ints(keytagKeys)
			for _, keytagKey := range keytagKeys {
				keytag := uint16(keytagKey)
				prop := algoPropertyFor(algo)
				args := map[string]any{
					"keytag":     keytag,
					"algo_num":   algo,
					"algo_descr": prop.description,
					"algo_mnemo": prop.mnemonic,
				}
				setTypedServersFromNames(args, keytagMap[keytag])
				if err := appendLog(ctx, &results, testcase, tag, args); err != nil {
					return results, err
				}
			}
		}
	}

	if len(respondsWithoutDNSKEY) == 0 && len(respondsWithDNSKEY) == 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, ignoredNS)
		if err := appendLog(ctx, &results, testcase, "DS05_NO_RESPONSE", args); err != nil {
			return results, err
		}
	}

	if len(respondsWithoutDNSKEY) > 0 {
		tag := "DS05_SERVER_NO_DNSSEC"
		if len(respondsWithDNSKEY) == 0 {
			tag = "DS05_ZONE_NO_DNSSEC"
		}
		args := map[string]any{}
		setTypedServersFromNames(args, respondsWithoutDNSKEY)
		if err := appendLog(ctx, &results, testcase, tag, args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC06 runs the DNSSEC06 test case.
func DNSSEC06(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC06"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	dnssecOn := true
	responses, err := zoneQueryAll(ctx, z, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
	if err != nil {
		return results, err
	}

	for _, resp := range responses {
		if resp.Msg == nil {
			continue
		}
		keys := resp.GetRecordsForName("DNSKEY", z.Name, "answer")
		sigs := resp.GetRecords("RRSIG", "answer")
		if len(keys) > 0 && len(sigs) > 0 {
			if err := appendLog(ctx, &results, testcase, "EXTRA_PROCESSING_OK", map[string]any{
				"address": resp.AnswerFromString(),
				"keys":    len(keys),
				"sigs":    len(sigs),
			}); err != nil {
				return results, err
			}
		} else if resp.Rcode() == "NOERROR" {
			if err := appendLog(ctx, &results, testcase, "EXTRA_PROCESSING_BROKEN", map[string]any{
				"address": resp.AnswerFromString(),
				"keys":    len(keys),
				"sigs":    len(sigs),
			}); err != nil {
				return results, err
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// dnskeyRRSIGPresent reports whether the answer carries an RRSIG covering DNSKEY.
func dnskeyRRSIGPresent(resp packet.Packet) bool {
	for _, rr := range resp.GetRecords("RRSIG", "answer") {
		if sig, ok := rr.(*dns.RRSIG); ok && sig.TypeCovered == dns.TypeDNSKEY {
			return true
		}
	}
	return false
}

// DNSSEC07 runs the DNSSEC07 test case.
func DNSSEC07(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC07"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var ignoredChildNS []string
	var noResponseDNSKEY []string
	var signedResponse []string
	var noAuthDNSKEY []string
	// What the parent says about the zone name as a delegation, read from the
	// DS responses the parent-side loop already makes.
	var sawDelegated bool
	var denials []ds07Denial
	var denialServers []logargs.Server
	errorRcodeDNSKEY := map[string][]string{}
	var notSigned []string
	var noDS []string
	var dsInResponse []string

	delItems, err := delegationNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	zoneItems, err := zoneNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	childNS := nameserversFromNSItems(ctx, z, append(delItems, zoneItems...))
	childNames := nsStrings(childNS)

	queryTypes := []string{"SOA", "DNSKEY", "DS"}
	type childOutcome struct {
		matchingStrings []string
		ignored         bool
		noResponse      bool
		noAuth          bool
		errorRcode      string
		signed          bool
		notSigned       bool
	}

	childGroups := nameserversByIP(childNS)
	if len(childGroups) > 0 {
		outcomes := make([]childOutcome, len(childGroups))
		tasks := make([]runner.Task, len(childGroups))
		for i, group := range childGroups {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				if len(group) == 0 {
					return nil
				}
				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := group[0]
				outcome := childOutcome{matchingStrings: nsStrings(group)}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				soaResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "SOA", nil)
				if soaResp.Msg == nil || soaResp.Rcode() != "NOERROR" || !soaResp.AA() || len(soaResp.GetRecords("SOA", "answer")) == 0 {
					outcome.ignored = true
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if dnskeyResp.Msg == nil {
					outcome.noResponse = true
					outcomes[i] = outcome
					return nil
				}
				if !dnskeyResp.AA() {
					outcome.noAuth = true
					outcomes[i] = outcome
					return nil
				}
				if dnskeyResp.Rcode() != "NOERROR" {
					outcome.errorRcode = dnskeyResp.Rcode()
					outcomes[i] = outcome
					return nil
				}

				if dnskeyRRSIGPresent(dnskeyResp) {
					outcome.signed = true
				} else {
					outcome.notSigned = true
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if len(outcome.matchingStrings) == 0 {
				continue
			}
			switch {
			case outcome.ignored:
				ignoredChildNS = append(ignoredChildNS, outcome.matchingStrings...)
			case outcome.noResponse:
				noResponseDNSKEY = append(noResponseDNSKEY, outcome.matchingStrings...)
			case outcome.noAuth:
				noAuthDNSKEY = append(noAuthDNSKEY, outcome.matchingStrings...)
			case outcome.errorRcode != "":
				errorRcodeDNSKEY[outcome.errorRcode] = append(errorRcodeDNSKEY[outcome.errorRcode], outcome.matchingStrings...)
			case outcome.signed:
				signedResponse = append(signedResponse, outcome.matchingStrings...)
			case outcome.notSigned:
				notSigned = append(notSigned, outcome.matchingStrings...)
			}
		}
	}

	parentNS, err := parentNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	if z != nil {
		parent, perr := zoneParent(ctx, z)
		if perr == nil && parent != nil {
			parentNSList, nerr := parent.NS(ctx)
			if nerr == nil {
				for _, ns := range parentNSList {
					records := ns.FakeDSRecords(z.Name.String())
					if len(records) == 0 {
						continue
					}
					dsInResponse = append(dsInResponse, "-")
					parentNS = nil
					break
				}
			}
		}
	}

	if len(signedResponse) == 0 {
		parentNS = nil
		dsInResponse = nil
	}

	if len(parentNS) > 0 {
		type parentOutcome struct {
			matchingStrings []string
			ignored         bool
			dsInResponse    bool
			noDS            bool
			delegation      ds07Delegation
			denial          ds07Denial
			endpoints       []logargs.Server
		}

		parentGroups := nameserversByIP(parentNS)
		outcomes := make([]parentOutcome, len(parentGroups))
		tasks := make([]runner.Task, len(parentGroups))
		for i, group := range parentGroups {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				if len(group) == 0 {
					return nil
				}
				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := group[0]
				outcome := parentOutcome{matchingStrings: nsStrings(group)}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DS"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				dsResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if dsResp.Msg == nil || dsResp.Rcode() != "NOERROR" || !dsResp.HasEdns() || !dsResp.DO() || !dsResp.AA() {
					outcome.ignored = true
					outcomes[i] = outcome
					return nil
				}

				rrsigRRs := dsResp.GetRecordsForName("RRSIG", z.Name, "answer")
				coveredDS := false
				for _, rr := range rrsigRRs {
					if sig, ok := rr.(*dns.RRSIG); ok && sig.TypeCovered == dns.TypeDS {
						coveredDS = true
						break
					}
				}

				if coveredDS {
					outcome.dsInResponse = true
				} else {
					outcome.noDS = true
					// The proof of what the parent says about the name is in
					// the response already made; no query is added to read it.
					outcome.delegation, outcome.denial = ds07ReadDenial(ctx, z.Name, dsResp)
					outcome.endpoints = dnssec22Endpoints(group)
				}
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if len(outcome.matchingStrings) == 0 {
				continue
			}
			if outcome.ignored {
				continue
			}
			if outcome.dsInResponse {
				dsInResponse = append(dsInResponse, outcome.matchingStrings...)
			}
			if outcome.noDS {
				noDS = append(noDS, outcome.matchingStrings...)
				switch outcome.delegation {
				case ds07Delegated:
					sawDelegated = true
				case ds07Denied:
					denials = append(denials, outcome.denial)
					denialServers = append(denialServers, outcome.endpoints...)
				}
			}
		}
	}

	combined := append([]string{}, ignoredChildNS...)
	combined = append(combined, noResponseDNSKEY...)
	combined = append(combined, noAuthDNSKEY...)
	for _, list := range errorRcodeDNSKEY {
		combined = append(combined, list...)
	}
	if equalStringSets(combined, childNames) {
		if err := appendLog(ctx, &results, testcase, "DS07_NOT_SIGNED", map[string]any{}); err != nil {
			return results, err
		}
	}

	if len(noResponseDNSKEY) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, noResponseDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS07_NO_RESPONSE_DNSKEY", args); err != nil {
			return results, err
		}
	}

	if len(noAuthDNSKEY) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, noAuthDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS07_NON_AUTH_RESPONSE_DNSKEY", args); err != nil {
			return results, err
		}
	}

	if len(errorRcodeDNSKEY) > 0 {
		rcodeKeys := slices.Sorted(maps.Keys(errorRcodeDNSKEY))
		for _, rcode := range rcodeKeys {
			args := map[string]any{
				"rcode": rcode,
			}
			setTypedServersFromNames(args, errorRcodeDNSKEY[rcode])
			if err := appendLog(ctx, &results, testcase, "DS07_UNEXP_RCODE_RESP_DNSKEY", args); err != nil {
				return results, err
			}
		}
	}

	if len(signedResponse) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, signedResponse)
		if err := appendLog(ctx, &results, testcase, "DS07_SIGNED_ON_SERVER", args); err != nil {
			return results, err
		}
	}

	if len(notSigned) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, notSigned)
		if err := appendLog(ctx, &results, testcase, "DS07_NOT_SIGNED_ON_SERVER", args); err != nil {
			return results, err
		}
	}

	if len(signedResponse) > 0 && len(notSigned) > 0 {
		if err := appendLog(ctx, &results, testcase, "DS07_INCONSISTENT_SIGNED", map[string]any{}); err != nil {
			return results, err
		}
	}

	if len(signedResponse) > 0 && len(notSigned) == 0 {
		if err := appendLog(ctx, &results, testcase, "DS07_SIGNED", map[string]any{}); err != nil {
			return results, err
		}
	}

	if len(signedResponse) == 0 && len(notSigned) > 0 {
		if err := appendLog(ctx, &results, testcase, "DS07_NOT_SIGNED", map[string]any{}); err != nil {
			return results, err
		}
	}

	if len(noDS) > 0 && len(dsInResponse) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, noDS)
		if err := appendLog(ctx, &results, testcase, "DS07_NO_DS_ON_PARENT_SERVER", args); err != nil {
			return results, err
		}
	}

	if len(dsInResponse) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, dsInResponse)
		if err := appendLog(ctx, &results, testcase, "DS07_DS_ON_PARENT_SERVER", args); err != nil {
			return results, err
		}
	}

	if len(noDS) > 0 && len(dsInResponse) > 0 {
		if err := appendLog(ctx, &results, testcase, "DS07_INCONSISTENT_DS", map[string]any{}); err != nil {
			return results, err
		}
	}

	if len(notSigned) == 0 && len(signedResponse) > 0 {
		if len(noDS) > 0 && len(dsInResponse) == 0 {
			if err := appendLog(ctx, &results, testcase, "DS07_NO_DS_FOR_SIGNED_ZONE", map[string]any{}); err != nil {
				return results, err
			}
			// The parent denies the delegation on every server that answered,
			// which is the only shape worth the two anchoring queries.
			if !sawDelegated && len(denials) > 0 {
				if parentName, ok := ds07ParentAnchors(ctx, z, parentNS, denials); ok {
					args := map[string]any{"parent": parentName}
					setTypedServersFromEndpoints(args, denialServers)
					if err := appendLog(ctx, &results, testcase, "DS07_PARENT_PROVES_NO_DELEGATION", args); err != nil {
						return results, err
					}
					dnssecchain.CollectUndelegated(ctx, parentName)
				}
			}
		}
		if len(noDS) == 0 && len(dsInResponse) > 0 {
			if err := appendLog(ctx, &results, testcase, "DS07_DS_FOR_SIGNED_ZONE", map[string]any{}); err != nil {
				return results, err
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC08 runs the DNSSEC08 test case.
func DNSSEC08(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC08"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	dnskeyWithoutRRSIG := []string{}
	dnskeyRRSIGNotYetValid := map[uint16][]string{}
	dnskeyRRSIGExpired := map[uint16][]string{}
	noMatchingDNSKEY := map[uint16][]string{}
	rrsigNotValidByDNSKEY := map[keytagReason][]string{}
	rsaExponentUnsupported := map[uint16][]string{}
	algoNotSupportedByZM := map[uint16]map[uint8][]string{}
	var ds08PassedIPs []string

	nssDel, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	nssChild, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range append(nssDel, nssChild...) {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))

	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			nsIP                   string
			hadRRSIGs              bool
			dnskeyWithoutRRSIG     bool
			dnskeyRRSIGNotYetValid map[uint16]bool
			dnskeyRRSIGExpired     map[uint16]bool
			noMatchingDNSKEY       map[uint16]bool
			rrsigNotValidByDNSKEY  map[keytagReason]bool
			rsaExponentUnsupported map[uint16]bool
			algoNotSupportedByZM   map[uint16]map[uint8]bool
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{
					nsIP:                   ns.Address.String(),
					dnskeyRRSIGNotYetValid: map[uint16]bool{},
					dnskeyRRSIGExpired:     map[uint16]bool{},
					noMatchingDNSKEY:       map[uint16]bool{},
					rrsigNotValidByDNSKEY:  map[keytagReason]bool{},
					rsaExponentUnsupported: map[uint16]bool{},
					algoNotSupportedByZM:   map[uint16]map[uint8]bool{},
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DNSKEY"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.AA() {
					outcomes[i] = outcome
					return nil
				}

				dnskeyRecords := apexDNSKEYs(resp, z.Name)
				if len(dnskeyRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}

				rrsigRRs := resp.GetRecords("RRSIG", "answer")
				if len(rrsigRRs) == 0 {
					outcome.dnskeyWithoutRRSIG = true
					outcomes[i] = outcome
					return nil
				}

				outcome.hadRRSIGs = true
				testTime := packetTime(ctx, resp)

				for _, rr := range capRRSIGs(ctx, rrsigRRs) {
					sig, ok := rr.(*dns.RRSIG)
					if !ok {
						continue
					}

					if int64(sig.Inception) > testTime.Unix() {
						outcome.dnskeyRRSIGNotYetValid[sig.KeyTag] = true
						continue
					}
					if int64(sig.Expiration) < testTime.Unix() {
						outcome.dnskeyRRSIGExpired[sig.KeyTag] = true
						continue
					}

					if !dnssecAlgorithmSupported(sig.Algorithm) {
						if outcome.algoNotSupportedByZM[sig.KeyTag] == nil {
							outcome.algoNotSupportedByZM[sig.KeyTag] = map[uint8]bool{}
						}
						outcome.algoNotSupportedByZM[sig.KeyTag][sig.Algorithm] = true
						continue
					}

					matchingDNSKEYs, _ := candidateKeys(ctx, sig, dnskeyRecords)
					if len(matchingDNSKEYs) == 0 {
						outcome.noMatchingDNSKEY[sig.KeyTag] = true
						continue
					}

					key, errs := verifyCandidates(sig, dnskeyRRset(dnskeyRecords), matchingDNSKEYs, testTime)
					valid := key != nil
					algoUnsupported := slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, dns.ErrAlg) })
					rsaUnsupported := slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, dnssecutil.ErrRSAExponentUnsupported) })

					if algoUnsupported {
						if outcome.algoNotSupportedByZM[sig.KeyTag] == nil {
							outcome.algoNotSupportedByZM[sig.KeyTag] = map[uint8]bool{}
						}
						outcome.algoNotSupportedByZM[sig.KeyTag][sig.Algorithm] = true
						continue
					}

					if !valid {
						if rsaUnsupported {
							// RSA exponent we cannot verify locally: indeterminate, not a failure.
							outcome.rsaExponentUnsupported[sig.KeyTag] = true
						} else {
							outcome.rrsigNotValidByDNSKEY[keytagReason{sig.KeyTag, sigFailReason(errs...)}] = true
						}
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.dnskeyWithoutRRSIG {
				dnskeyWithoutRRSIG = append(dnskeyWithoutRRSIG, outcome.nsIP)
			}
			for keytag := range outcome.dnskeyRRSIGNotYetValid {
				dnskeyRRSIGNotYetValid[keytag] = append(dnskeyRRSIGNotYetValid[keytag], outcome.nsIP)
			}
			for keytag := range outcome.dnskeyRRSIGExpired {
				dnskeyRRSIGExpired[keytag] = append(dnskeyRRSIGExpired[keytag], outcome.nsIP)
			}
			for keytag := range outcome.noMatchingDNSKEY {
				noMatchingDNSKEY[keytag] = append(noMatchingDNSKEY[keytag], outcome.nsIP)
			}
			for kr := range outcome.rrsigNotValidByDNSKEY {
				rrsigNotValidByDNSKEY[kr] = append(rrsigNotValidByDNSKEY[kr], outcome.nsIP)
			}
			for keytag := range outcome.rsaExponentUnsupported {
				rsaExponentUnsupported[keytag] = append(rsaExponentUnsupported[keytag], outcome.nsIP)
			}
			for keytag, algoMap := range outcome.algoNotSupportedByZM {
				if algoNotSupportedByZM[keytag] == nil {
					algoNotSupportedByZM[keytag] = map[uint8][]string{}
				}
				for algo := range algoMap {
					algoNotSupportedByZM[keytag][algo] = append(algoNotSupportedByZM[keytag][algo], outcome.nsIP)
				}
			}
			if outcome.hadRRSIGs &&
				!outcome.dnskeyWithoutRRSIG &&
				len(outcome.dnskeyRRSIGNotYetValid) == 0 &&
				len(outcome.dnskeyRRSIGExpired) == 0 &&
				len(outcome.noMatchingDNSKEY) == 0 &&
				len(outcome.rrsigNotValidByDNSKEY) == 0 &&
				len(outcome.rsaExponentUnsupported) == 0 &&
				len(outcome.algoNotSupportedByZM) == 0 {
				ds08PassedIPs = append(ds08PassedIPs, outcome.nsIP)
			}
		}
	}

	if len(dnskeyWithoutRRSIG) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, dnskeyWithoutRRSIG)
		if err := appendLog(ctx, &results, testcase, "DS08_MISSING_RRSIG_IN_RESPONSE", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range dnskeyRRSIGNotYetValid {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS08_DNSKEY_RRSIG_NOT_YET_VALID", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range dnskeyRRSIGExpired {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS08_DNSKEY_RRSIG_EXPIRED", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range noMatchingDNSKEY {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS08_NO_MATCHING_DNSKEY", args); err != nil {
			return results, err
		}
	}
	for _, kr := range sortedKeytagReasons(rrsigNotValidByDNSKEY) {
		args := map[string]any{
			"keytag": kr.keytag,
			"reason": kr.reason,
		}
		setTypedAddressesFromValues(args, rrsigNotValidByDNSKEY[kr])
		if err := appendLog(ctx, &results, testcase, "DS08_RRSIG_NOT_VALID_BY_DNSKEY", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range rsaExponentUnsupported {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS08_RSA_EXPONENT_UNSUPPORTED", args); err != nil {
			return results, err
		}
	}
	for keytag, algoMap := range algoNotSupportedByZM {
		for algo, nsList := range algoMap {
			prop := algoPropertyFor(algo)
			args := map[string]any{
				"keytag":     keytag,
				"algo_num":   algo,
				"algo_mnemo": prop.mnemonic,
			}
			setTypedAddressesFromValues(args, nsList)
			if err := appendLog(ctx, &results, testcase, "DS08_ALGO_NOT_SUPPORTED_BY_ZM", args); err != nil {
				return results, err
			}
		}
	}

	if len(ds08PassedIPs) > 0 {
		sort.Strings(ds08PassedIPs)
		args := map[string]any{}
		setTypedAddressesFromValues(args, ds08PassedIPs)
		if err := appendLog(ctx, &results, testcase, "DS08_DNSKEY_RRSIG_VALID", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC09 runs the DNSSEC09 test case.
func DNSSEC09(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC09"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var ds09PassedIPs []string
	soaWithoutRRSIG := []string{}
	soaRRSIGNotYetValid := map[uint16][]string{}
	soaRRSIGExpired := map[uint16][]string{}
	noMatchingDNSKEY := map[uint16][]string{}
	rrsigNotValidByDNSKEY := map[keytagReason][]string{}
	rsaExponentUnsupported := map[uint16][]string{}
	algoNotSupportedByZM := map[uint16]map[uint8][]string{}

	nssDel, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	nssChild, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range append(nssDel, nssChild...) {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))

	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			nsIP                   string
			hadRRSIGs              bool
			soaWithoutRRSIG        bool
			soaRRSIGNotYetValid    map[uint16]bool
			soaRRSIGExpired        map[uint16]bool
			noMatchingDNSKEY       map[uint16]bool
			rrsigNotValidByDNSKEY  map[keytagReason]bool
			rsaExponentUnsupported map[uint16]bool
			algoNotSupportedByZM   map[uint16]map[uint8]bool
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{
					nsIP:                   ns.Address.String(),
					soaRRSIGNotYetValid:    map[uint16]bool{},
					soaRRSIGExpired:        map[uint16]bool{},
					noMatchingDNSKEY:       map[uint16]bool{},
					rrsigNotValidByDNSKEY:  map[keytagReason]bool{},
					rsaExponentUnsupported: map[uint16]bool{},
					algoNotSupportedByZM:   map[uint16]map[uint8]bool{},
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DNSKEY"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if dnskeyResp.Msg == nil || dnskeyResp.Rcode() != "NOERROR" || !dnskeyResp.AA() {
					outcomes[i] = outcome
					return nil
				}

				dnskeyRRs := dnskeyResp.GetRecordsForName("DNSKEY", z.Name, "answer")
				if len(dnskeyRRs) == 0 {
					outcomes[i] = outcome
					return nil
				}

				var dnskeyRecords []*dns.DNSKEY
				for _, rr := range dnskeyRRs {
					if dnskey, ok := rr.(*dns.DNSKEY); ok {
						dnskeyRecords = append(dnskeyRecords, dnskey)
					}
				}
				if len(dnskeyRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}

				useVC := false
				soaResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "SOA", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if soaResp.Msg == nil || soaResp.Rcode() != "NOERROR" || !soaResp.AA() {
					outcomes[i] = outcome
					return nil
				}

				soaRRs := soaResp.GetRecordsForName("SOA", z.Name, "answer")
				if len(soaRRs) == 0 {
					outcomes[i] = outcome
					return nil
				}

				rrsigRRs := soaResp.GetRecords("RRSIG", "answer")
				if len(rrsigRRs) == 0 {
					outcome.soaWithoutRRSIG = true
					outcomes[i] = outcome
					return nil
				}

				outcome.hadRRSIGs = true
				testTime := packetTime(ctx, dnskeyResp)

				for _, rr := range capRRSIGs(ctx, rrsigRRs) {
					sig, ok := rr.(*dns.RRSIG)
					if !ok {
						continue
					}

					if int64(sig.Inception) > testTime.Unix() {
						outcome.soaRRSIGNotYetValid[sig.KeyTag] = true
						continue
					}
					if int64(sig.Expiration) < testTime.Unix() {
						outcome.soaRRSIGExpired[sig.KeyTag] = true
						continue
					}

					if !dnssecAlgorithmSupported(sig.Algorithm) {
						if outcome.algoNotSupportedByZM[sig.KeyTag] == nil {
							outcome.algoNotSupportedByZM[sig.KeyTag] = map[uint8]bool{}
						}
						outcome.algoNotSupportedByZM[sig.KeyTag][sig.Algorithm] = true
						continue
					}

					matchingDNSKEYs, _ := candidateKeys(ctx, sig, dnskeyRecords)
					if len(matchingDNSKEYs) == 0 {
						outcome.noMatchingDNSKEY[sig.KeyTag] = true
						continue
					}

					key, errs := verifyCandidates(sig, soaRRs, matchingDNSKEYs, testTime)
					valid := key != nil
					algoUnsupported := slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, dns.ErrAlg) })
					rsaUnsupported := slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, dnssecutil.ErrRSAExponentUnsupported) })

					if algoUnsupported {
						if outcome.algoNotSupportedByZM[sig.KeyTag] == nil {
							outcome.algoNotSupportedByZM[sig.KeyTag] = map[uint8]bool{}
						}
						outcome.algoNotSupportedByZM[sig.KeyTag][sig.Algorithm] = true
						continue
					}

					if !valid {
						if rsaUnsupported {
							// RSA exponent we cannot verify locally: indeterminate, not a failure.
							outcome.rsaExponentUnsupported[sig.KeyTag] = true
						} else {
							outcome.rrsigNotValidByDNSKEY[keytagReason{sig.KeyTag, sigFailReason(errs...)}] = true
						}
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.soaWithoutRRSIG {
				soaWithoutRRSIG = append(soaWithoutRRSIG, outcome.nsIP)
			}
			for keytag := range outcome.soaRRSIGNotYetValid {
				soaRRSIGNotYetValid[keytag] = append(soaRRSIGNotYetValid[keytag], outcome.nsIP)
			}
			for keytag := range outcome.soaRRSIGExpired {
				soaRRSIGExpired[keytag] = append(soaRRSIGExpired[keytag], outcome.nsIP)
			}
			for keytag := range outcome.noMatchingDNSKEY {
				noMatchingDNSKEY[keytag] = append(noMatchingDNSKEY[keytag], outcome.nsIP)
			}
			for kr := range outcome.rrsigNotValidByDNSKEY {
				rrsigNotValidByDNSKEY[kr] = append(rrsigNotValidByDNSKEY[kr], outcome.nsIP)
			}
			for keytag := range outcome.rsaExponentUnsupported {
				rsaExponentUnsupported[keytag] = append(rsaExponentUnsupported[keytag], outcome.nsIP)
			}
			for keytag, algoMap := range outcome.algoNotSupportedByZM {
				if algoNotSupportedByZM[keytag] == nil {
					algoNotSupportedByZM[keytag] = map[uint8][]string{}
				}
				for algo := range algoMap {
					algoNotSupportedByZM[keytag][algo] = append(algoNotSupportedByZM[keytag][algo], outcome.nsIP)
				}
			}
			if outcome.hadRRSIGs &&
				!outcome.soaWithoutRRSIG &&
				len(outcome.soaRRSIGNotYetValid) == 0 &&
				len(outcome.soaRRSIGExpired) == 0 &&
				len(outcome.noMatchingDNSKEY) == 0 &&
				len(outcome.rrsigNotValidByDNSKEY) == 0 &&
				len(outcome.rsaExponentUnsupported) == 0 &&
				len(outcome.algoNotSupportedByZM) == 0 {
				ds09PassedIPs = append(ds09PassedIPs, outcome.nsIP)
			}
		}
	}

	if len(soaWithoutRRSIG) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, soaWithoutRRSIG)
		if err := appendLog(ctx, &results, testcase, "DS09_MISSING_RRSIG_IN_RESPONSE", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range soaRRSIGNotYetValid {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS09_SOA_RRSIG_NOT_YET_VALID", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range soaRRSIGExpired {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS09_SOA_RRSIG_EXPIRED", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range noMatchingDNSKEY {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS09_NO_MATCHING_DNSKEY", args); err != nil {
			return results, err
		}
	}
	for _, kr := range sortedKeytagReasons(rrsigNotValidByDNSKEY) {
		args := map[string]any{
			"keytag": kr.keytag,
			"reason": kr.reason,
		}
		setTypedAddressesFromValues(args, rrsigNotValidByDNSKEY[kr])
		if err := appendLog(ctx, &results, testcase, "DS09_RRSIG_NOT_VALID_BY_DNSKEY", args); err != nil {
			return results, err
		}
	}
	for keytag, nsList := range rsaExponentUnsupported {
		args := map[string]any{
			"keytag": keytag,
		}
		setTypedAddressesFromValues(args, nsList)
		if err := appendLog(ctx, &results, testcase, "DS09_RSA_EXPONENT_UNSUPPORTED", args); err != nil {
			return results, err
		}
	}
	for keytag, algoMap := range algoNotSupportedByZM {
		for algo, nsList := range algoMap {
			prop := algoPropertyFor(algo)
			args := map[string]any{
				"keytag":     keytag,
				"algo_num":   algo,
				"algo_mnemo": prop.mnemonic,
			}
			setTypedAddressesFromValues(args, nsList)
			if err := appendLog(ctx, &results, testcase, "DS09_ALGO_NOT_SUPPORTED_BY_ZM", args); err != nil {
				return results, err
			}
		}
	}

	if len(ds09PassedIPs) > 0 {
		sort.Strings(ds09PassedIPs)
		args := map[string]any{}
		setTypedAddressesFromValues(args, ds09PassedIPs)
		if err := appendLog(ctx, &results, testcase, "DS09_SOA_RRSIG_VALID", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC10 runs the DNSSEC10 test case.
func DNSSEC10(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC10"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	typeSOA := "SOA"
	typeDNSKEY := "DNSKEY"
	typeNSEC := "NSEC"
	typeNSEC3 := "NSEC3"
	typeNSEC3PARAM := "NSEC3PARAM"
	queryTypes := []string{typeDNSKEY, typeNSEC, typeNSEC3PARAM}

	algoNotSupportedByZM := map[uint16]map[uint8][]string{}
	var erroneousMultipleNSEC []string
	var erroneousMultipleNSEC3 []string
	var nsecInAnswer []string
	var nsec3paramInAnswer []string
	var nsecIncorrectTypeList []string
	var nsec3IncorrectTypeList []string
	var nsecMismatchesApex []string
	var nsec3MismatchesApex []string
	var nsec3paramMismatchesApex []string
	var nsecMissingSignature []string
	var nsec3MissingSignature []string
	nsecNodataWrongSOA := map[string][]string{}
	nsec3NodataWrongSOA := map[string][]string{}
	var nsecNodataMissingSOA []string
	var nsec3NodataMissingSOA []string
	var nsecErroneousAnswer []string
	var nsec3paramErroneousAnswer []string
	var nsecNsec3Nodata []string
	var nsecNsecNodata []string
	var nsec3paramNsecNodata []string
	nsecRRSIGVerifyError := map[keytagReason][]string{}
	nsec3RRSIGVerifyError := map[keytagReason][]string{}
	nsecRRSIGExpired := map[uint16][]string{}
	nsec3RRSIGExpired := map[uint16][]string{}
	nsecRRSIGNotYetValid := map[uint16][]string{}
	nsec3RRSIGNotYetValid := map[uint16][]string{}
	nsecRRSIGNoDNSKEY := map[uint16][]string{}
	nsec3RRSIGNoDNSKEY := map[uint16][]string{}
	var nsecRRSIGVerified []string
	var nsec3RRSIGVerified []string
	var nsecResponseError []string
	var nsec3paramResponseError []string
	var withDNSKEY []string
	var withoutDNSKEY []string
	var ignoredNS []string

	delItems, err := delegationNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	zoneItems, err := zoneNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := nameserversFromNSItems(ctx, z, append(delItems, zoneItems...))
	allNS := uniqueStrings(nsStrings(nss))
	testingTime := util.Now(ctx)
	testingTimeUnix := testingTime.Unix()

	groups := nameserversByIP(nss)
	if len(groups) > 0 {
		type nsOutcome struct {
			groupList                 []string
			ignoredNS                 bool
			withDNSKEY                bool
			withoutDNSKEY             bool
			erroneousMultipleNSEC     bool
			erroneousMultipleNSEC3    bool
			nsecInAnswer              bool
			nsec3paramInAnswer        bool
			nsecIncorrectTypeList     bool
			nsec3IncorrectTypeList    bool
			nsecMismatchesApex        bool
			nsec3MismatchesApex       bool
			nsec3paramMismatchesApex  bool
			nsecMissingSignature      bool
			nsec3MissingSignature     bool
			nsecNodataWrongSOA        bool
			nsec3NodataWrongSOA       bool
			nsecNodataMissingSOA      bool
			nsec3NodataMissingSOA     bool
			nsecErroneousAnswer       bool
			nsec3paramErroneousAnswer bool
			nsecNsec3Nodata           bool
			nsecNsecNodata            bool
			nsec3paramNsecNodata      bool
			nsecRRSIGVerifyError      map[keytagReason]bool
			nsec3RRSIGVerifyError     map[keytagReason]bool
			nsecRRSIGExpired          map[uint16]bool
			nsec3RRSIGExpired         map[uint16]bool
			nsecRRSIGNotYetValid      map[uint16]bool
			nsec3RRSIGNotYetValid     map[uint16]bool
			nsecRRSIGNoDNSKEY         map[uint16]bool
			nsec3RRSIGNoDNSKEY        map[uint16]bool
			nsecRRSIGVerified         bool
			nsec3RRSIGVerified        bool
			nsecResponseError         bool
			nsec3paramResponseError   bool
			algoNotSupportedByZM      map[uint16]map[uint8]bool
		}

		outcomes := make([]nsOutcome, len(groups))
		tasks := make([]runner.Task, len(groups))
		for i, group := range groups {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				if len(group) == 0 {
					return nil
				}
				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := group[0]
				outcome := nsOutcome{
					groupList:             nsStrings(group),
					nsecRRSIGVerifyError:  map[keytagReason]bool{},
					nsec3RRSIGVerifyError: map[keytagReason]bool{},
					nsecRRSIGExpired:      map[uint16]bool{},
					nsec3RRSIGExpired:     map[uint16]bool{},
					nsecRRSIGNotYetValid:  map[uint16]bool{},
					nsec3RRSIGNotYetValid: map[uint16]bool{},
					nsecRRSIGNoDNSKEY:     map[uint16]bool{},
					nsec3RRSIGNoDNSKEY:    map[uint16]bool{},
					algoNotSupportedByZM:  map[uint16]map[uint8]bool{},
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
					return err
				} else if disabled {
					outcome.ignoredNS = true
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), typeDNSKEY, &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if dnskeyResp.Msg == nil || dnskeyResp.Rcode() != "NOERROR" || !dnskeyResp.AA() {
					outcome.ignoredNS = true
					outcomes[i] = outcome
					return nil
				}

				dnskeyRRs := dnskeyResp.GetRecordsForName(typeDNSKEY, z.Name, "answer")
				if len(dnskeyRRs) == 0 {
					outcome.withoutDNSKEY = true
					outcomes[i] = outcome
					return nil
				}

				var dnskeyRecords []*dns.DNSKEY
				for _, rr := range dnskeyRRs {
					if dnskey, ok := rr.(*dns.DNSKEY); ok {
						dnskeyRecords = append(dnskeyRecords, dnskey)
					}
				}
				if len(dnskeyRecords) == 0 {
					outcome.withoutDNSKEY = true
					outcomes[i] = outcome
					return nil
				}
				outcome.withDNSKEY = true

				nsecResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), typeNSEC, &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if nsecResp.Msg == nil || nsecResp.Rcode() != "NOERROR" || !nsecResp.AA() {
					outcome.nsecResponseError = true
				} else if len(nsecResp.Answer()) > 0 {
					nsecRRs := nsecResp.GetRecords(typeNSEC, "answer")
					if len(nsecRRs) > 0 {
						outcome.nsecInAnswer = true
						if len(nsecRRs) > 1 {
							outcome.erroneousMultipleNSEC = true
						} else if !rrOwnerMatchesZone(nsecRRs[0], z.Name) {
							outcome.nsecMismatchesApex = true
						}
					} else {
						outcome.nsecErroneousAnswer = true
					}
				} else if len(nsecResp.GetRecords(typeNSEC3, "authority")) > 0 {
					outcome.nsecNsec3Nodata = true

					soaRRs := nsecResp.GetRecords(typeSOA, "authority")
					if len(soaRRs) == 0 {
						outcome.nsec3NodataMissingSOA = true
					} else if !rrOwnerMatchesZone(soaRRs[0], z.Name) {
						outcome.nsec3NodataWrongSOA = true
					}

					nsec3RRsRaw := nsecResp.GetRecords(typeNSEC3, "authority")
					var nsec3RRs []*dns.NSEC3
					for _, rr := range nsec3RRsRaw {
						if nsec3, ok := rr.(*dns.NSEC3); ok {
							nsec3RRs = append(nsec3RRs, nsec3)
						}
					}

					if len(nsec3RRs) > 1 {
						outcome.erroneousMultipleNSEC3 = true
					} else if len(nsec3RRs) == 1 {
						nsec3RR := nsec3RRs[0]
						match, hashed := nsec3OwnerMatchesApex(ctx, nsec3RR, z.Name)
						if hashed && !match {
							outcome.nsec3MismatchesApex = true
						} else if hashed {
							mandatory := []string{"SOA", "NS", "DNSKEY", "NSEC3PARAM", "RRSIG"}
							forbidden := []string{"NSEC", "NSEC3"}
							if typeListIncorrect(typeMapFromBitmap(nsec3RR.TypeBitMap), mandatory, forbidden) {
								outcome.nsec3IncorrectTypeList = true
							}
						}

						rrsigRRs := filterRRSIGByType(nsecResp.GetRecordsForName("RRSIG", dnsname.New(nsec3RR.Hdr.Name)), dns.TypeNSEC3)
						if len(rrsigRRs) == 0 {
							outcome.nsec3MissingSignature = true
						} else {
							rrset := rrsetForName(nsec3RRsRaw, nsec3RR.Hdr.Name)
							for _, sig := range capRRSIGs(ctx, rrsigRRs) {
								keytag := sig.KeyTag
								matchingDNSKEYs, _ := candidateKeys(ctx, sig, dnskeyRecords)
								if len(matchingDNSKEYs) == 0 {
									outcome.nsec3RRSIGNoDNSKEY[keytag] = true
									continue
								}
								if int64(sig.Expiration) < testingTimeUnix {
									outcome.nsec3RRSIGExpired[keytag] = true
									continue
								}
								if int64(sig.Inception) > testingTimeUnix {
									outcome.nsec3RRSIGNotYetValid[keytag] = true
									continue
								}

								verified, errs := verifyCandidates(sig, rrset, matchingDNSKEYs, testingTime)
								if verified != nil {
									outcome.nsec3RRSIGVerified = true
								} else if err, dnskey := errs[len(errs)-1], matchingDNSKEYs[len(matchingDNSKEYs)-1]; errors.Is(err, dns.ErrAlg) {
									key := keyTag(dnskey)
									if outcome.algoNotSupportedByZM[key] == nil {
										outcome.algoNotSupportedByZM[key] = map[uint8]bool{}
									}
									outcome.algoNotSupportedByZM[key][dnskey.Algorithm] = true
								} else if !errors.Is(err, dnssecutil.ErrRSAExponentUnsupported) {
									// Skip an unsupported RSA exponent: indeterminate, not a verify error.
									outcome.nsec3RRSIGVerifyError[keytagReason{keytag, sigFailReason(err)}] = true
								}
							}
						}
					}
				} else if len(nsecResp.GetRecords(typeNSEC, "authority")) > 0 {
					// RFC 4470 / RFC 9824: NSEC query returns NODATA with synthesized
					// NSEC in authority. This is expected from white-lies / minimally
					// covering NSEC (RFC 4470) and compact denial of existence
					// (RFC 9824) implementations (e.g. AWS Route 53, Cloudflare).
					outcome.nsecNsecNodata = true

					soaRRs := nsecResp.GetRecords(typeSOA, "authority")
					if len(soaRRs) == 0 {
						outcome.nsecNodataMissingSOA = true
					} else if !rrOwnerMatchesZone(soaRRs[0], z.Name) {
						outcome.nsecNodataWrongSOA = true
					}

					nsecRRsRaw := nsecResp.GetRecords(typeNSEC, "authority")
					var nsecRRs []*dns.NSEC
					for _, rr := range nsecRRsRaw {
						if nsec, ok := rr.(*dns.NSEC); ok {
							nsecRRs = append(nsecRRs, nsec)
						}
					}

					if len(nsecRRs) > 1 {
						outcome.erroneousMultipleNSEC = true
					} else if len(nsecRRs) == 1 {
						nsecRR := nsecRRs[0]
						if !rrOwnerMatchesZone(nsecRR, z.Name) {
							outcome.nsecMismatchesApex = true
						}
						// Type-list validation is skipped: RFC 4470 / RFC 9824
						// synthesized NSEC bitmaps exclude the queried type (NSEC)
						// and may include normally-forbidden types (NSEC3PARAM).

						rrsigRRs := filterRRSIGByType(nsecResp.GetRecordsForName("RRSIG", dnsname.New(nsecRR.Hdr.Name)), dns.TypeNSEC)
						if len(rrsigRRs) == 0 {
							outcome.nsecMissingSignature = true
						} else {
							rrset := rrsetForName(nsecRRsRaw, nsecRR.Hdr.Name)
							for _, sig := range capRRSIGs(ctx, rrsigRRs) {
								keytag := sig.KeyTag
								matchingDNSKEYs, _ := candidateKeys(ctx, sig, dnskeyRecords)
								if len(matchingDNSKEYs) == 0 {
									outcome.nsecRRSIGNoDNSKEY[keytag] = true
									continue
								}
								if int64(sig.Expiration) < testingTimeUnix {
									outcome.nsecRRSIGExpired[keytag] = true
									continue
								}
								if int64(sig.Inception) > testingTimeUnix {
									outcome.nsecRRSIGNotYetValid[keytag] = true
									continue
								}

								verified, errs := verifyCandidates(sig, rrset, matchingDNSKEYs, testingTime)
								if verified != nil {
									outcome.nsecRRSIGVerified = true
								} else if err, dnskey := errs[len(errs)-1], matchingDNSKEYs[len(matchingDNSKEYs)-1]; errors.Is(err, dns.ErrAlg) {
									key := keyTag(dnskey)
									if outcome.algoNotSupportedByZM[key] == nil {
										outcome.algoNotSupportedByZM[key] = map[uint8]bool{}
									}
									outcome.algoNotSupportedByZM[key][dnskey.Algorithm] = true
								} else if !errors.Is(err, dnssecutil.ErrRSAExponentUnsupported) {
									// Skip an unsupported RSA exponent: indeterminate, not a verify error.
									outcome.nsecRRSIGVerifyError[keytagReason{keytag, sigFailReason(err)}] = true
								}
							}
						}
					}
				}

				nsec3paramResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), typeNSEC3PARAM, &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if nsec3paramResp.Msg == nil || nsec3paramResp.Rcode() != "NOERROR" || !nsec3paramResp.AA() {
					outcome.nsec3paramResponseError = true
				} else if len(nsec3paramResp.Answer()) > 0 {
					nsec3paramRRs := nsec3paramResp.GetRecords(typeNSEC3PARAM, "answer")
					if len(nsec3paramRRs) > 0 {
						outcome.nsec3paramInAnswer = true
						for _, rr := range nsec3paramRRs {
							if !rrOwnerMatchesZone(rr, z.Name) {
								outcome.nsec3paramMismatchesApex = true
								break
							}
						}
					} else {
						outcome.nsec3paramErroneousAnswer = true
					}
				} else if len(nsec3paramResp.GetRecords(typeNSEC, "authority")) > 0 {
					outcome.nsec3paramNsecNodata = true

					soaRRs := nsec3paramResp.GetRecords(typeSOA, "authority")
					if len(soaRRs) == 0 {
						outcome.nsecNodataMissingSOA = true
					} else if !rrOwnerMatchesZone(soaRRs[0], z.Name) {
						outcome.nsecNodataWrongSOA = true
					}

					nsecRRsRaw := nsec3paramResp.GetRecords(typeNSEC, "authority")
					var nsecRRs []*dns.NSEC
					for _, rr := range nsecRRsRaw {
						if nsec, ok := rr.(*dns.NSEC); ok {
							nsecRRs = append(nsecRRs, nsec)
						}
					}

					if len(nsecRRs) > 1 {
						outcome.erroneousMultipleNSEC = true
					} else if len(nsecRRs) == 1 {
						nsecRR := nsecRRs[0]
						if !rrOwnerMatchesZone(nsecRR, z.Name) {
							outcome.nsecMismatchesApex = true
						} else {
							mandatory := []string{"SOA", "NS", "DNSKEY", "NSEC", "RRSIG"}
							forbidden := []string{"NSEC3PARAM", "NSEC3"}
							if typeListIncorrect(typeMapFromBitmap(nsecRR.TypeBitMap), mandatory, forbidden) {
								outcome.nsecIncorrectTypeList = true
							}
						}

						rrsigRRs := filterRRSIGByType(nsec3paramResp.GetRecordsForName("RRSIG", dnsname.New(nsecRR.Hdr.Name)), dns.TypeNSEC)
						if len(rrsigRRs) == 0 {
							outcome.nsecMissingSignature = true
						} else {
							rrset := rrsetForName(nsecRRsRaw, nsecRR.Hdr.Name)
							for _, sig := range capRRSIGs(ctx, rrsigRRs) {
								keytag := sig.KeyTag
								matchingDNSKEYs, _ := candidateKeys(ctx, sig, dnskeyRecords)
								if len(matchingDNSKEYs) == 0 {
									outcome.nsecRRSIGNoDNSKEY[keytag] = true
									continue
								}
								if int64(sig.Expiration) < testingTimeUnix {
									outcome.nsecRRSIGExpired[keytag] = true
									continue
								}
								if int64(sig.Inception) > testingTimeUnix {
									outcome.nsecRRSIGNotYetValid[keytag] = true
									continue
								}

								verified, errs := verifyCandidates(sig, rrset, matchingDNSKEYs, testingTime)
								if verified != nil {
									outcome.nsecRRSIGVerified = true
								} else if err, dnskey := errs[len(errs)-1], matchingDNSKEYs[len(matchingDNSKEYs)-1]; errors.Is(err, dns.ErrAlg) {
									key := keyTag(dnskey)
									if outcome.algoNotSupportedByZM[key] == nil {
										outcome.algoNotSupportedByZM[key] = map[uint8]bool{}
									}
									outcome.algoNotSupportedByZM[key][dnskey.Algorithm] = true
								} else if !errors.Is(err, dnssecutil.ErrRSAExponentUnsupported) {
									// Skip an unsupported RSA exponent: indeterminate, not a verify error.
									outcome.nsecRRSIGVerifyError[keytagReason{keytag, sigFailReason(err)}] = true
								}
							}
						}
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if len(outcome.groupList) == 0 {
				continue
			}
			if outcome.ignoredNS {
				ignoredNS = append(ignoredNS, outcome.groupList...)
			}
			if outcome.withoutDNSKEY {
				withoutDNSKEY = append(withoutDNSKEY, outcome.groupList...)
			}
			if outcome.withDNSKEY {
				withDNSKEY = append(withDNSKEY, outcome.groupList...)
			}
			if outcome.erroneousMultipleNSEC {
				erroneousMultipleNSEC = append(erroneousMultipleNSEC, outcome.groupList...)
			}
			if outcome.erroneousMultipleNSEC3 {
				erroneousMultipleNSEC3 = append(erroneousMultipleNSEC3, outcome.groupList...)
			}
			if outcome.nsecInAnswer {
				nsecInAnswer = append(nsecInAnswer, outcome.groupList...)
			}
			if outcome.nsec3paramInAnswer {
				nsec3paramInAnswer = append(nsec3paramInAnswer, outcome.groupList...)
			}
			if outcome.nsecIncorrectTypeList {
				nsecIncorrectTypeList = append(nsecIncorrectTypeList, outcome.groupList...)
			}
			if outcome.nsec3IncorrectTypeList {
				nsec3IncorrectTypeList = append(nsec3IncorrectTypeList, outcome.groupList...)
			}
			if outcome.nsecMismatchesApex {
				nsecMismatchesApex = append(nsecMismatchesApex, outcome.groupList...)
			}
			if outcome.nsec3MismatchesApex {
				nsec3MismatchesApex = append(nsec3MismatchesApex, outcome.groupList...)
			}
			if outcome.nsec3paramMismatchesApex {
				nsec3paramMismatchesApex = append(nsec3paramMismatchesApex, outcome.groupList...)
			}
			if outcome.nsecMissingSignature {
				nsecMissingSignature = append(nsecMissingSignature, outcome.groupList...)
			}
			if outcome.nsec3MissingSignature {
				nsec3MissingSignature = append(nsec3MissingSignature, outcome.groupList...)
			}
			if outcome.nsecNodataWrongSOA {
				key := z.Name.String()
				nsecNodataWrongSOA[key] = append(nsecNodataWrongSOA[key], outcome.groupList...)
			}
			if outcome.nsec3NodataWrongSOA {
				key := z.Name.String()
				nsec3NodataWrongSOA[key] = append(nsec3NodataWrongSOA[key], outcome.groupList...)
			}
			if outcome.nsecNodataMissingSOA {
				nsecNodataMissingSOA = append(nsecNodataMissingSOA, outcome.groupList...)
			}
			if outcome.nsec3NodataMissingSOA {
				nsec3NodataMissingSOA = append(nsec3NodataMissingSOA, outcome.groupList...)
			}
			if outcome.nsecErroneousAnswer {
				nsecErroneousAnswer = append(nsecErroneousAnswer, outcome.groupList...)
			}
			if outcome.nsec3paramErroneousAnswer {
				nsec3paramErroneousAnswer = append(nsec3paramErroneousAnswer, outcome.groupList...)
			}
			if outcome.nsecNsec3Nodata {
				nsecNsec3Nodata = append(nsecNsec3Nodata, outcome.groupList...)
			}
			if outcome.nsecNsecNodata {
				nsecNsecNodata = append(nsecNsecNodata, outcome.groupList...)
			}
			if outcome.nsec3paramNsecNodata {
				nsec3paramNsecNodata = append(nsec3paramNsecNodata, outcome.groupList...)
			}
			if outcome.nsecResponseError {
				nsecResponseError = append(nsecResponseError, outcome.groupList...)
			}
			if outcome.nsec3paramResponseError {
				nsec3paramResponseError = append(nsec3paramResponseError, outcome.groupList...)
			}
			if outcome.nsecRRSIGVerified {
				nsecRRSIGVerified = append(nsecRRSIGVerified, outcome.groupList...)
			}
			if outcome.nsec3RRSIGVerified {
				nsec3RRSIGVerified = append(nsec3RRSIGVerified, outcome.groupList...)
			}
			for kr := range outcome.nsecRRSIGVerifyError {
				nsecRRSIGVerifyError[kr] = append(nsecRRSIGVerifyError[kr], outcome.groupList...)
			}
			for kr := range outcome.nsec3RRSIGVerifyError {
				nsec3RRSIGVerifyError[kr] = append(nsec3RRSIGVerifyError[kr], outcome.groupList...)
			}
			for keytag := range outcome.nsecRRSIGExpired {
				nsecRRSIGExpired[keytag] = append(nsecRRSIGExpired[keytag], outcome.groupList...)
			}
			for keytag := range outcome.nsec3RRSIGExpired {
				nsec3RRSIGExpired[keytag] = append(nsec3RRSIGExpired[keytag], outcome.groupList...)
			}
			for keytag := range outcome.nsecRRSIGNotYetValid {
				nsecRRSIGNotYetValid[keytag] = append(nsecRRSIGNotYetValid[keytag], outcome.groupList...)
			}
			for keytag := range outcome.nsec3RRSIGNotYetValid {
				nsec3RRSIGNotYetValid[keytag] = append(nsec3RRSIGNotYetValid[keytag], outcome.groupList...)
			}
			for keytag := range outcome.nsecRRSIGNoDNSKEY {
				nsecRRSIGNoDNSKEY[keytag] = append(nsecRRSIGNoDNSKEY[keytag], outcome.groupList...)
			}
			for keytag := range outcome.nsec3RRSIGNoDNSKEY {
				nsec3RRSIGNoDNSKEY[keytag] = append(nsec3RRSIGNoDNSKEY[keytag], outcome.groupList...)
			}
			for keytag, algoMap := range outcome.algoNotSupportedByZM {
				if algoNotSupportedByZM[keytag] == nil {
					algoNotSupportedByZM[keytag] = map[uint8][]string{}
				}
				for algo := range algoMap {
					algoNotSupportedByZM[keytag][algo] = append(algoNotSupportedByZM[keytag][algo], outcome.groupList...)
				}
			}
		}
	}

	if len(erroneousMultipleNSEC) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, erroneousMultipleNSEC)
		if err := appendLog(ctx, &results, testcase, "DS10_ERR_MULT_NSEC", args); err != nil {
			return results, err
		}
	}
	if len(erroneousMultipleNSEC3) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, erroneousMultipleNSEC3)
		if err := appendLog(ctx, &results, testcase, "DS10_ERR_MULT_NSEC3", args); err != nil {
			return results, err
		}
	}

	// RFC 4470 / RFC 9824: flag NSEC-in-authority on the NSEC query as
	// non-standard before folding the evidence into nsecInAnswer for
	// consistency checks.
	if len(nsecNsecNodata) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsecNsecNodata)
		if err := appendLog(ctx, &results, testcase, "DS10_NONSTANDARD_NSEC_RESPONSE", args); err != nil {
			return results, err
		}
	}
	nsecInAnswer = uniqueStrings(append(nsecInAnswer, nsecNsecNodata...))

	diff := symmetricDifferenceStrings(nsecInAnswer, nsec3paramNsecNodata)
	union := uniqueStrings(append(nsec3paramInAnswer, nsecNsec3Nodata...))
	finalDiff := symmetricDifferenceStrings(diff, union)
	if len(diff) > 0 && len(finalDiff) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, finalDiff)
		if err := appendLog(ctx, &results, testcase, "DS10_INCONSISTENT_NSEC", args); err != nil {
			return results, err
		}
	}

	diff = symmetricDifferenceStrings(nsec3paramInAnswer, nsecNsec3Nodata)
	union = uniqueStrings(append(nsecInAnswer, nsec3paramNsecNodata...))
	finalDiff = symmetricDifferenceStrings(diff, union)
	if len(diff) > 0 && len(finalDiff) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, finalDiff)
		if err := appendLog(ctx, &results, testcase, "DS10_INCONSISTENT_NSEC3", args); err != nil {
			return results, err
		}
	}

	intersection := intersectionStrings(append(nsec3paramInAnswer, nsecNsec3Nodata...), append(nsecInAnswer, nsec3paramNsecNodata...))
	if len(intersection) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, intersection)
		if err := appendLog(ctx, &results, testcase, "DS10_MIXED_NSEC_NSEC3", args); err != nil {
			return results, err
		}
	}

	if (len(nsecInAnswer) > 0 || len(nsec3paramNsecNodata) > 0) && len(nsec3paramInAnswer) == 0 && len(nsecNsec3Nodata) == 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, append(nsecInAnswer, nsec3paramNsecNodata...))
		if err := appendLog(ctx, &results, testcase, "DS10_HAS_NSEC", args); err != nil {
			return results, err
		}
	}

	if (len(nsec3paramInAnswer) > 0 || len(nsecNsec3Nodata) > 0) && len(nsecInAnswer) == 0 && len(nsec3paramNsecNodata) == 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, append(nsec3paramInAnswer, nsecNsec3Nodata...))
		if err := appendLog(ctx, &results, testcase, "DS10_HAS_NSEC3", args); err != nil {
			return results, err
		}
	}

	union = uniqueStrings(append(nsec3paramInAnswer, nsecNsec3Nodata...))
	secondUnion := uniqueStrings(append(nsecInAnswer, nsec3paramNsecNodata...))
	first := differenceStrings(union, secondUnion)
	second := differenceStrings(secondUnion, union)
	if len(first) > 0 && len(second) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, append(union, secondUnion...))
		if err := appendLog(ctx, &results, testcase, "DS10_INCONSISTENT_NSEC_NSEC3", args); err != nil {
			return results, err
		}
	}

	if len(nsecIncorrectTypeList) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsecIncorrectTypeList)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC_ERR_TYPE_LIST", args); err != nil {
			return results, err
		}
	}
	if len(nsecMismatchesApex) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsecMismatchesApex)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC_MISMATCHES_APEX", args); err != nil {
			return results, err
		}
	}
	if len(nsecNodataWrongSOA) > 0 {
		keys := slices.Sorted(maps.Keys(nsecNodataWrongSOA))
		for _, key := range keys {
			args := map[string]any{
				"domain": key,
			}
			setTypedServersFromNames(args, nsecNodataWrongSOA[key])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC_NODATA_WRONG_SOA", args); err != nil {
				return results, err
			}
		}
	}
	if len(nsecNodataMissingSOA) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsecNodataMissingSOA)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC_NODATA_MISSING_SOA", args); err != nil {
			return results, err
		}
	}
	if len(nsecErroneousAnswer) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsecErroneousAnswer)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC_GIVES_ERR_ANSWER", args); err != nil {
			return results, err
		}
	}
	if len(nsecResponseError) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsecResponseError)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC_QUERY_RESPONSE_ERR", args); err != nil {
			return results, err
		}
	}
	if len(nsec3IncorrectTypeList) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsec3IncorrectTypeList)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_ERR_TYPE_LIST", args); err != nil {
			return results, err
		}
	}
	if len(nsec3MismatchesApex) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsec3MismatchesApex)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_MISMATCHES_APEX", args); err != nil {
			return results, err
		}
	}
	if len(nsec3NodataWrongSOA) > 0 {
		keys := slices.Sorted(maps.Keys(nsec3NodataWrongSOA))
		for _, key := range keys {
			args := map[string]any{
				"domain": key,
			}
			setTypedServersFromNames(args, nsec3NodataWrongSOA[key])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_NODATA_WRONG_SOA", args); err != nil {
				return results, err
			}
		}
	}
	if len(nsec3NodataMissingSOA) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsec3NodataMissingSOA)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_NODATA_MISSING_SOA", args); err != nil {
			return results, err
		}
	}
	if len(nsec3paramErroneousAnswer) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsec3paramErroneousAnswer)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3PARAM_GIVES_ERR_ANSWER", args); err != nil {
			return results, err
		}
	}
	if len(nsec3paramMismatchesApex) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsec3paramMismatchesApex)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3PARAM_MISMATCHES_APEX", args); err != nil {
			return results, err
		}
	}
	if len(nsec3paramResponseError) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsec3paramResponseError)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3PARAM_QUERY_RESPONSE_ERR", args); err != nil {
			return results, err
		}
	}
	if len(nsecMissingSignature) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsecMissingSignature)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC_MISSING_SIGNATURE", args); err != nil {
			return results, err
		}
	}
	if len(nsec3MissingSignature) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, nsec3MissingSignature)
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_MISSING_SIGNATURE", args); err != nil {
			return results, err
		}
	}

	if len(nsecRRSIGNoDNSKEY) > 0 {
		keytags := make([]int, 0, len(nsecRRSIGNoDNSKEY))
		for keytag := range nsecRRSIGNoDNSKEY {
			keytags = append(keytags, int(keytag))
		}
		sort.Ints(keytags)
		for _, keytag := range keytags {
			kt := uint16(keytag)
			args := map[string]any{
				"keytag": kt,
			}
			setTypedServersFromNames(args, nsecRRSIGNoDNSKEY[kt])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC_RRSIG_NO_DNSKEY", args); err != nil {
				return results, err
			}
		}
	}
	if len(nsecRRSIGExpired) > 0 {
		keytags := make([]int, 0, len(nsecRRSIGExpired))
		for keytag := range nsecRRSIGExpired {
			keytags = append(keytags, int(keytag))
		}
		sort.Ints(keytags)
		for _, keytag := range keytags {
			kt := uint16(keytag)
			args := map[string]any{
				"keytag": kt,
			}
			setTypedServersFromNames(args, nsecRRSIGExpired[kt])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC_RRSIG_EXPIRED", args); err != nil {
				return results, err
			}
		}
	}
	if len(nsecRRSIGNotYetValid) > 0 {
		keytags := make([]int, 0, len(nsecRRSIGNotYetValid))
		for keytag := range nsecRRSIGNotYetValid {
			keytags = append(keytags, int(keytag))
		}
		sort.Ints(keytags)
		for _, keytag := range keytags {
			kt := uint16(keytag)
			args := map[string]any{
				"keytag": kt,
			}
			setTypedServersFromNames(args, nsecRRSIGNotYetValid[kt])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC_RRSIG_NOT_YET_VALID", args); err != nil {
				return results, err
			}
		}
	}
	for _, kr := range sortedKeytagReasons(nsecRRSIGVerifyError) {
		args := map[string]any{
			"keytag": kr.keytag,
			"reason": kr.reason,
		}
		setTypedServersFromNames(args, nsecRRSIGVerifyError[kr])
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC_RRSIG_VERIFY_ERROR", args); err != nil {
			return results, err
		}
	}

	if len(nsecRRSIGNoDNSKEY) > 0 || len(nsecRRSIGExpired) > 0 || len(nsecRRSIGNotYetValid) > 0 || len(nsecRRSIGVerifyError) > 0 {
		verifiedSet := map[string]bool{}
		for _, ns := range nsecRRSIGVerified {
			verifiedSet[ns] = true
		}
		var nsList []string
		for _, nsSlice := range nsecRRSIGNoDNSKEY {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		for _, nsSlice := range nsecRRSIGExpired {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		for _, nsSlice := range nsecRRSIGNotYetValid {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		for _, nsSlice := range nsecRRSIGVerifyError {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		if len(nsList) > 0 {
			args := map[string]any{}
			setTypedServersFromNames(args, nsList)
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC_NO_VERIFIED_SIGNATURE", args); err != nil {
				return results, err
			}
		}
	}

	if len(nsec3RRSIGNoDNSKEY) > 0 {
		keytags := make([]int, 0, len(nsec3RRSIGNoDNSKEY))
		for keytag := range nsec3RRSIGNoDNSKEY {
			keytags = append(keytags, int(keytag))
		}
		sort.Ints(keytags)
		for _, keytag := range keytags {
			kt := uint16(keytag)
			args := map[string]any{
				"keytag": kt,
			}
			setTypedServersFromNames(args, nsec3RRSIGNoDNSKEY[kt])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_RRSIG_NO_DNSKEY", args); err != nil {
				return results, err
			}
		}
	}
	if len(nsec3RRSIGExpired) > 0 {
		keytags := make([]int, 0, len(nsec3RRSIGExpired))
		for keytag := range nsec3RRSIGExpired {
			keytags = append(keytags, int(keytag))
		}
		sort.Ints(keytags)
		for _, keytag := range keytags {
			kt := uint16(keytag)
			args := map[string]any{
				"keytag": kt,
			}
			setTypedServersFromNames(args, nsec3RRSIGExpired[kt])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_RRSIG_EXPIRED", args); err != nil {
				return results, err
			}
		}
	}
	if len(nsec3RRSIGNotYetValid) > 0 {
		keytags := make([]int, 0, len(nsec3RRSIGNotYetValid))
		for keytag := range nsec3RRSIGNotYetValid {
			keytags = append(keytags, int(keytag))
		}
		sort.Ints(keytags)
		for _, keytag := range keytags {
			kt := uint16(keytag)
			args := map[string]any{
				"keytag": kt,
			}
			setTypedServersFromNames(args, nsec3RRSIGNotYetValid[kt])
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_RRSIG_NOT_YET_VALID", args); err != nil {
				return results, err
			}
		}
	}
	for _, kr := range sortedKeytagReasons(nsec3RRSIGVerifyError) {
		args := map[string]any{
			"keytag": kr.keytag,
			"reason": kr.reason,
		}
		setTypedServersFromNames(args, nsec3RRSIGVerifyError[kr])
		if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_RRSIG_VERIFY_ERROR", args); err != nil {
			return results, err
		}
	}

	if len(nsec3RRSIGNoDNSKEY) > 0 || len(nsec3RRSIGExpired) > 0 || len(nsec3RRSIGNotYetValid) > 0 || len(nsec3RRSIGVerifyError) > 0 {
		verifiedSet := map[string]bool{}
		for _, ns := range nsec3RRSIGVerified {
			verifiedSet[ns] = true
		}
		var nsList []string
		for _, nsSlice := range nsec3RRSIGNoDNSKEY {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		for _, nsSlice := range nsec3RRSIGExpired {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		for _, nsSlice := range nsec3RRSIGNotYetValid {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		for _, nsSlice := range nsec3RRSIGVerifyError {
			for _, ns := range nsSlice {
				if !verifiedSet[ns] {
					nsList = append(nsList, ns)
				}
			}
		}
		if len(nsList) > 0 {
			args := map[string]any{}
			setTypedServersFromNames(args, nsList)
			if err := appendLog(ctx, &results, testcase, "DS10_NSEC3_NO_VERIFIED_SIGNATURE", args); err != nil {
				return results, err
			}
		}
	}

	if len(algoNotSupportedByZM) > 0 {
		keytags := make([]int, 0, len(algoNotSupportedByZM))
		for keytag := range algoNotSupportedByZM {
			keytags = append(keytags, int(keytag))
		}
		sort.Ints(keytags)
		for _, keytag := range keytags {
			kt := uint16(keytag)
			algoMap := algoNotSupportedByZM[kt]
			algos := make([]int, 0, len(algoMap))
			for algo := range algoMap {
				algos = append(algos, int(algo))
			}
			sort.Ints(algos)
			for _, algoKey := range algos {
				algo := uint8(algoKey)
				prop := algoPropertyFor(algo)
				args := map[string]any{
					"keytag":     kt,
					"algo_num":   algo,
					"algo_mnemo": prop.mnemonic,
				}
				setTypedAddressesFromValues(args, algoMap[algo])
				if err := appendLog(ctx, &results, testcase, "DS10_ALGO_NOT_SUPPORTED_BY_ZM", args); err != nil {
					return results, err
				}
			}
		}
	}

	if len(withDNSKEY) == 0 && len(withoutDNSKEY) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, withoutDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS10_ZONE_NO_DNSSEC", args); err != nil {
			return results, err
		}
	}
	if len(withDNSKEY) > 0 && len(withoutDNSKEY) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, withoutDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS10_SERVER_NO_DNSSEC", args); err != nil {
			return results, err
		}
	}

	combined := uniqueStrings(append(append(append(append(append(ignoredNS, withoutDNSKEY...), nsecInAnswer...), nsec3paramNsecNodata...), nsec3paramInAnswer...), nsecNsec3Nodata...))
	missing := differenceStrings(allNS, combined)
	if len(missing) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, missing)
		if err := appendLog(ctx, &results, testcase, "DS10_EXPECTED_NSEC_NSEC3_MISSING", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC11 runs the DNSSEC11 test case.
func DNSSEC11(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC11"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var undeterminedDS []string
	var noDSRecord []string
	var hasDSRecord []string
	continueWithChildTests := true

	parentNS, err := parentApexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range parentNS {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))

	isUndelegated := hasFakeAddresses(z)
	if isUndelegated && len(keys) > 0 {
		ns := nss[keys[0]]
		if len(ns.FakeDSRecords(z.Name.String())) == 0 {
			if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
				return results, err
			}
			return results, nil
		}
	}

	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type parentOutcome struct {
			nsIP         string
			undetermined bool
			noDS         bool
			hasDS        bool
		}

		outcomes := make([]parentOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := parentOutcome{nsIP: ns.Address.String()}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DS"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				useVC := false
				dsResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if dsResp.TC() {
					useVC = true
					dsResp, _ = ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				}

				if dsResp.Msg == nil || dsResp.Rcode() != "NOERROR" || !dsResp.AA() {
					outcome.undetermined = true
					outcomes[i] = outcome
					return nil
				}

				dsRRs := dsResp.GetRecordsForName("DS", z.Name, "answer")
				if len(dsRRs) == 0 {
					outcome.noDS = true
				} else {
					outcome.hasDS = true
				}
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.undetermined {
				undeterminedDS = append(undeterminedDS, outcome.nsIP)
			}
			if outcome.noDS {
				noDSRecord = append(noDSRecord, outcome.nsIP)
			}
			if outcome.hasDS {
				hasDSRecord = append(hasDSRecord, outcome.nsIP)
			}
		}
	}

	if len(undeterminedDS) > 0 && len(noDSRecord) == 0 && len(hasDSRecord) == 0 {
		if err := appendLog(ctx, &results, testcase, "DS11_UNDETERMINED_DS", map[string]any{}); err != nil {
			return results, err
		}
		continueWithChildTests = false
	} else if len(noDSRecord) > 0 && len(hasDSRecord) == 0 {
		if err := appendLog(ctx, &results, testcase, "DS11_NO_PARENT_DS", map[string]any{}); err != nil {
			return results, err
		}
		continueWithChildTests = false
	} else if len(noDSRecord) > 0 && len(hasDSRecord) > 0 {
		if err := appendLog(ctx, &results, testcase, "DS11_INCONSISTENT_DS", map[string]any{}); err != nil {
			return results, err
		}
		args := map[string]any{}
		setTypedAddressesFromValues(args, noDSRecord)
		if err := appendLog(ctx, &results, testcase, "DS11_PARENT_WITHOUT_DS", args); err != nil {
			return results, err
		}
		args = map[string]any{}
		setTypedAddressesFromValues(args, hasDSRecord)
		if err := appendLog(ctx, &results, testcase, "DS11_PARENT_WITH_DS", args); err != nil {
			return results, err
		}
	}

	if continueWithChildTests {
		queryTypes := []string{"SOA", "DNSKEY"}
		var undeterminedDNSKEY []string
		var unsignedNS []string
		var signedNS []string

		nssDel, err := glueNameservers(ctx, z)
		if err != nil {
			return results, err
		}
		nssChild, err := apexNameservers(ctx, z)
		if err != nil {
			return results, err
		}

		childNSS := map[string]nameserver.Nameserver{}
		for _, ns := range append(nssDel, nssChild...) {
			childNSS[ns.String()] = ns
		}

		childKeys := slices.Sorted(maps.Keys(childNSS))

		var ordered []nameserver.Nameserver
		ipAlreadyProcessed = map[string]bool{}
		for _, key := range childKeys {
			ns := childNSS[key]
			nsIP := ns.Address.String()
			if ipAlreadyProcessed[nsIP] {
				continue
			}
			ipAlreadyProcessed[nsIP] = true
			ordered = append(ordered, ns)
		}

		if len(ordered) > 0 {
			type childOutcome struct {
				nsIP         string
				undetermined bool
				unsigned     bool
				signed       bool
			}

			outcomes := make([]childOutcome, len(ordered))
			tasks := make([]runner.Task, len(ordered))
			for i, ns := range ordered {
				tasks[i] = func(ctx context.Context, log *logger.Logger) error {
					buf := testlogger.Wrap(log, moduleName, testcase)
					outcome := childOutcome{nsIP: ns.Address.String()}

					if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
						return err
					} else if disabled {
						outcomes[i] = outcome
						return nil
					}

					useVC := false
					soaResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "SOA", &nameserver.QueryOptions{UseVC: &useVC})
					if soaResp.Msg == nil || soaResp.Rcode() != "NOERROR" || !soaResp.AA() {
						outcomes[i] = outcome
						return nil
					}
					if len(soaResp.GetRecordsForName("SOA", z.Name, "answer")) == 0 {
						outcomes[i] = outcome
						return nil
					}

					// DO bit set: the RRSIG over DNSKEY decides signed or unsigned.
					useVC = false
					dnssecOn := true
					dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{UseVC: &useVC, DNSSEC: &dnssecOn})
					if dnskeyResp.TC() {
						useVC = true
						dnskeyResp, _ = ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{UseVC: &useVC, DNSSEC: &dnssecOn})
					}

					if dnskeyResp.Msg == nil || dnskeyResp.Rcode() != "NOERROR" || !dnskeyResp.AA() {
						outcome.undetermined = true
						outcomes[i] = outcome
						return nil
					}

					dnskeyRRs := dnskeyResp.GetRecordsForName("DNSKEY", z.Name, "answer")
					if len(dnskeyRRs) > 0 && dnskeyRRSIGPresent(dnskeyResp) {
						outcome.signed = true
					} else {
						outcome.unsigned = true
					}
					outcomes[i] = outcome
					return nil
				}
			}

			parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
			entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
			if err != nil {
				return results, err
			}
			results = append(results, entries...)

			for _, outcome := range outcomes {
				if outcome.undetermined {
					undeterminedDNSKEY = append(undeterminedDNSKEY, outcome.nsIP)
				}
				if outcome.unsigned {
					unsignedNS = append(unsignedNS, outcome.nsIP)
				}
				if outcome.signed {
					signedNS = append(signedNS, outcome.nsIP)
				}
			}
		}

		if len(undeterminedDNSKEY) > 0 && len(unsignedNS) == 0 && len(signedNS) == 0 {
			if err := appendLog(ctx, &results, testcase, "DS11_UNDETERMINED_SIGNED_ZONE", map[string]any{}); err != nil {
				return results, err
			}
		} else if len(unsignedNS) > 0 && len(signedNS) == 0 {
			if err := appendLog(ctx, &results, testcase, "DS11_DS_BUT_UNSIGNED_ZONE", map[string]any{}); err != nil {
				return results, err
			}
		} else if len(unsignedNS) > 0 && len(signedNS) > 0 {
			if err := appendLog(ctx, &results, testcase, "DS11_INCONSISTENT_SIGNED_ZONE", map[string]any{}); err != nil {
				return results, err
			}
			args := map[string]any{}
			setTypedAddressesFromValues(args, unsignedNS)
			if err := appendLog(ctx, &results, testcase, "DS11_NS_WITH_UNSIGNED_ZONE", args); err != nil {
				return results, err
			}
			args = map[string]any{}
			setTypedAddressesFromValues(args, signedNS)
			if err := appendLog(ctx, &results, testcase, "DS11_NS_WITH_SIGNED_ZONE", args); err != nil {
				return results, err
			}
		} else if len(signedNS) > 0 && len(unsignedNS) == 0 && len(undeterminedDNSKEY) == 0 {
			if err := appendLog(ctx, &results, testcase, "DS11_CONSISTENT_SIGNED", map[string]any{}); err != nil {
				return results, err
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC13 runs the DNSSEC13 test case.
func DNSSEC13(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC13"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	queryTypes := []string{"DNSKEY", "SOA", "NS"}
	var anyDNSKEYFound bool
	algoNotSigned := map[string]map[uint8][]string{}

	nssDel, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	nssChild, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range append(nssDel, nssChild...) {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))

	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			nsIP          string
			dnskeyFound   bool
			algoNotSigned map[string]map[uint8]bool
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{
					nsIP:          ns.Address.String(),
					algoNotSigned: map[string]map[uint8]bool{},
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnskeyAlgorithms := map[uint8]bool{}
				for _, queryType := range queryTypes {
					dnssecOn := true
					useVC := false
					resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), queryType, &nameserver.QueryOptions{
						DNSSEC: &dnssecOn,
						UseVC:  &useVC,
					})
					if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.AA() {
						continue
					}

					typeRecords := resp.GetRecords(queryType, "answer")
					if len(typeRecords) == 0 {
						continue
					}

					rrsigRecords := resp.GetRecords("RRSIG", "answer")
					if len(rrsigRecords) == 0 {
						continue
					}

					if queryType == "DNSKEY" {
						for _, rr := range typeRecords {
							if dnskey, ok := rr.(*dns.DNSKEY); ok {
								dnskeyAlgorithms[dnskey.Algorithm] = true
							}
						}
						if len(dnskeyAlgorithms) > 0 {
							outcome.dnskeyFound = true
						}
					}

					if len(dnskeyAlgorithms) == 0 {
						continue
					}

					for algorithm := range dnskeyAlgorithms {
						found := false
						for _, rr := range rrsigRecords {
							sig, ok := rr.(*dns.RRSIG)
							if !ok {
								continue
							}
							if sig.Algorithm == algorithm {
								found = true
								break
							}
						}
						if found {
							continue
						}
						key := strings.ToLower(queryType)
						if outcome.algoNotSigned[key] == nil {
							outcome.algoNotSigned[key] = map[uint8]bool{}
						}
						outcome.algoNotSigned[key][algorithm] = true
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.dnskeyFound {
				anyDNSKEYFound = true
			}
			for key, algoMap := range outcome.algoNotSigned {
				if algoNotSigned[key] == nil {
					algoNotSigned[key] = map[uint8][]string{}
				}
				for algo := range algoMap {
					algoNotSigned[key][algo] = append(algoNotSigned[key][algo], outcome.nsIP)
				}
			}
		}
	}

	for _, queryType := range queryTypes {
		key := strings.ToLower(queryType)
		if len(algoNotSigned[key]) == 0 {
			continue
		}
		algos := make([]int, 0, len(algoNotSigned[key]))
		for algo := range algoNotSigned[key] {
			algos = append(algos, int(algo))
		}
		sort.Ints(algos)
		for _, algoKey := range algos {
			algo := uint8(algoKey)
			prop := algoPropertyFor(algo)
			args := map[string]any{
				"algo_num":   algo,
				"algo_mnemo": prop.mnemonic,
			}
			setTypedAddressesFromValues(args, algoNotSigned[key][algo])
			if err := appendLog(ctx, &results, testcase, "DS13_ALGO_NOT_SIGNED_"+queryType, args); err != nil {
				return results, err
			}
		}
	}

	if anyDNSKEYFound && len(algoNotSigned) == 0 {
		if err := appendLog(ctx, &results, testcase, "DS13_ALL_ALGOS_SIGNED", map[string]any{}); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC14 runs the DNSSEC14 test case.
func DNSSEC14(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC14"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var dnskeyRRs []*dns.DNSKEY

	nssDel, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	nssChild, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range append(nssDel, nssChild...) {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))
	var ordered []nameserver.Nameserver
	for _, key := range keys {
		ordered = append(ordered, nss[key])
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			dnskeyRRs []*dns.DNSKEY
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DNSKEY"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				useVC := false
				resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if resp.Msg == nil {
					if _, err := buf.Add("NO_RESPONSE", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				outcome.dnskeyRRs = apexDNSKEYs(resp, z.Name)
				if len(outcome.dnskeyRRs) == 0 {
					if _, err := buf.Add("NO_RESPONSE_DNSKEY", withNameserverArgs(ns, nil)); err != nil {
						return err
					}
					outcomes[i] = outcome
					return nil
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			dnskeyRRs = append(dnskeyRRs, outcome.dnskeyRRs...)
		}
	}

	investigatedKeys := map[string]bool{}
	flagged := false
	for _, key := range dnskeyRRs {
		algo := key.Algorithm
		details, ok := rsaKeySizeByAlgo[algo]
		if !ok {
			continue
		}

		keysize := dnskeyKeySize(key)
		keytag := keyTag(key)
		keyRef := strconv.Itoa(int(keytag)) + ":" + strconv.Itoa(keysize) + ":" + strconv.Itoa(int(algo))
		if investigatedKeys[keyRef] {
			continue
		}

		prop := algoPropertyFor(algo)
		args := map[string]any{
			"algo_num":   algo,
			"algo_descr": prop.description,
			"keytag":     keytag,
			"keysize":    keysize,
			"keysizemin": details.minSize,
			"keysizemax": details.maxSize,
			"keysizerec": details.recSize,
		}

		if keysize < details.minSize {
			if err := appendLog(ctx, &results, testcase, "DNSKEY_TOO_SMALL_FOR_ALGO", args); err != nil {
				return results, err
			}
			flagged = true
		}

		if keysize < details.recSize {
			if err := appendLog(ctx, &results, testcase, "DNSKEY_SMALLER_THAN_REC", args); err != nil {
				return results, err
			}
			flagged = true
		}

		if keysize > details.maxSize {
			if err := appendLog(ctx, &results, testcase, "DNSKEY_TOO_LARGE_FOR_ALGO", args); err != nil {
				return results, err
			}
			flagged = true
		}

		// crypto/rsa and other libraries take public exponents up to 2^31-1 only.
		if bits := dnssecutil.RSAExponentBits(key); bits > 31 {
			args := map[string]any{
				"algo_num":      algo,
				"algo_descr":    prop.description,
				"keytag":        keytag,
				"exponent_bits": bits,
			}
			if err := appendLog(ctx, &results, testcase, "DNSKEY_RSA_EXPONENT_LARGE", args); err != nil {
				return results, err
			}
			flagged = true
		}

		investigatedKeys[keyRef] = true
	}

	if len(dnskeyRRs) > 0 && !flagged {
		if err := appendLog(ctx, &results, testcase, "KEY_SIZE_OK", map[string]any{}); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC15 runs the DNSSEC15 test case.
func DNSSEC15(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC15"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	queryTypes := []string{"CDS", "CDNSKEY"}
	cdsRRsets := map[string][]dns.RR{}
	cdnskeyRRsets := map[string][]dns.RR{}
	mismatch := map[string]bool{}
	hasCDSNoCDNSKEY := map[string]bool{}
	hasCDNSKEYNoCDS := map[string]bool{}
	hasCDSAndCDNSKEY := map[string]bool{}

	nssDel, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	nssChild, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range append(nssDel, nssChild...) {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))
	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			nsIP       string
			cdsRRs     []dns.RR
			cdnskeyRRs []dns.RR
			cdsOK      bool
			cdnskeyOK  bool
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{nsIP: ns.Address.String()}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				useVC := false
				cdsResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "CDS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if cdsResp.Msg != nil && cdsResp.AA() && cdsResp.Rcode() == "NOERROR" {
					outcome.cdsOK = true
					outcome.cdsRRs = cdsResp.GetRecords("CDS", "answer")
				}

				useVC = false
				cdnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "CDNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if cdnskeyResp.Msg != nil && cdnskeyResp.AA() && cdnskeyResp.Rcode() == "NOERROR" {
					outcome.cdnskeyOK = true
					outcome.cdnskeyRRs = cdnskeyResp.GetRecords("CDNSKEY", "answer")
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.cdsOK {
				cdsRRsets[outcome.nsIP] = outcome.cdsRRs
			}
			if outcome.cdnskeyOK {
				cdnskeyRRsets[outcome.nsIP] = outcome.cdnskeyRRs
			}
		}
	}

	// RFC 9975: only MUST digest types participate in CDS consistency.
	// Track addresses that returned at least one non-MUST CDS so operators
	// see the records exist even though parents will ignore them.
	cdsForConsistency := make(map[string][]dns.RR, len(cdsRRsets))
	cdsNonMUSTDigest := map[string]bool{}
	for ip, rrs := range cdsRRsets {
		filtered := filterCDSDigestMUST(rrs)
		cdsForConsistency[ip] = filtered
		if len(filtered) < len(rrs) {
			cdsNonMUSTDigest[ip] = true
		}
	}

	noCDSCDNSKEY := true
	for _, rrset := range cdsRRsets {
		if len(rrset) > 0 {
			noCDSCDNSKEY = false
			break
		}
	}
	if noCDSCDNSKEY {
		for _, rrset := range cdnskeyRRsets {
			if len(rrset) > 0 {
				noCDSCDNSKEY = false
				break
			}
		}
	}

	if noCDSCDNSKEY {
		if err := appendLog(ctx, &results, testcase, "DS15_NO_CDS_CDNSKEY", map[string]any{}); err != nil {
			return results, err
		}
	} else {
		for nsIP, cdsRRs := range cdsRRsets {
			cdnsRRs, ok := cdnskeyRRsets[nsIP]
			if !ok {
				continue
			}

			if len(cdsRRs) > 0 && len(cdnsRRs) == 0 {
				hasCDSNoCDNSKEY[nsIP] = true
			} else if len(cdnsRRs) > 0 && len(cdsRRs) == 0 {
				hasCDNSKEYNoCDS[nsIP] = true
			} else if len(cdnsRRs) > 0 && len(cdsRRs) > 0 {
				hasCDSAndCDNSKEY[nsIP] = true
			}
		}

		for nsIP, cdsRRs := range cdsForConsistency {
			cdnsRRs, ok := cdnskeyRRsets[nsIP]
			if !ok || len(cdsRRs) == 0 || len(cdnsRRs) == 0 {
				continue
			}

			var cdsRecords []*dns.CDS
			for _, rr := range cdsRRs {
				if cds, ok := rr.(*dns.CDS); ok {
					cdsRecords = append(cdsRecords, cds)
				}
			}

			var cdnskeyRecords []*dns.CDNSKEY
			for _, rr := range cdnsRRs {
				if cdnskey, ok := rr.(*dns.CDNSKEY); ok {
					cdnskeyRecords = append(cdnskeyRecords, cdnskey)
				}
			}

			for _, cds := range cdsRecords {
				matched := false
				for _, cdnskey := range cdnskeyRecords {
					if (cds.KeyTag == keyTag(&cdnskey.DNSKEY) && cds.Algorithm == cdnskey.Algorithm) || (cds.Algorithm == 0 && cdnskey.Algorithm == 0) {
						matched = true
						break
					}
				}
				if !matched {
					mismatch[nsIP] = true
				}
			}

			for _, cdnskey := range cdnskeyRecords {
				matched := false
				for _, cds := range cdsRecords {
					if (keyTag(&cdnskey.DNSKEY) == cds.KeyTag && cdnskey.Algorithm == cds.Algorithm) || (cdnskey.Algorithm == 0 && cds.Algorithm == 0) {
						matched = true
						break
					}
				}
				if !matched {
					mismatch[nsIP] = true
				}
			}
		}

		if len(hasCDSNoCDNSKEY) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(hasCDSNoCDNSKEY))
			if err := appendLog(ctx, &results, testcase, "DS15_HAS_CDS_NO_CDNSKEY", args); err != nil {
				return results, err
			}
		}
		if len(hasCDNSKEYNoCDS) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(hasCDNSKEYNoCDS))
			if err := appendLog(ctx, &results, testcase, "DS15_HAS_CDNSKEY_NO_CDS", args); err != nil {
				return results, err
			}
		}
		if len(hasCDSAndCDNSKEY) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(hasCDSAndCDNSKEY))
			if err := appendLog(ctx, &results, testcase, "DS15_HAS_CDS_AND_CDNSKEY", args); err != nil {
				return results, err
			}
		}

		if rrsetInconsistent(cdsForConsistency) {
			if err := appendLog(ctx, &results, testcase, "DS15_INCONSISTENT_CDS", map[string]any{}); err != nil {
				return results, err
			}
		}

		if rrsetInconsistent(cdnskeyRRsets) {
			if err := appendLog(ctx, &results, testcase, "DS15_INCONSISTENT_CDNSKEY", map[string]any{}); err != nil {
				return results, err
			}
		}

		if len(mismatch) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(mismatch))
			if err := appendLog(ctx, &results, testcase, "DS15_MISMATCH_CDS_CDNSKEY", args); err != nil {
				return results, err
			}
		}

		if len(cdsNonMUSTDigest) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(cdsNonMUSTDigest))
			if err := appendLog(ctx, &results, testcase, "DS15_CDS_NON_MUST_DIGEST", args); err != nil {
				return results, err
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC16 runs the DNSSEC16 test case.
func DNSSEC16(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC16"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	queryTypes := []string{"CDS", "DNSKEY"}
	cdsRRsets := map[string][]*dns.CDS{}
	cdsRRSIG := map[string][]*dns.RRSIG{}
	dnskeyRRsets := map[string][]*dns.DNSKEY{}
	dnskeyRRSIG := map[string][]*dns.RRSIG{}
	noDNSKEYRRset := map[string]bool{}
	mixedDeleteCDS := map[string]bool{}
	deleteCDS := map[string]bool{}
	noMatchCDSWithDNSKEY := map[uint16][]string{}
	cdsPointsToNonZoneDNSKEY := map[uint16][]string{}
	cdsPointsToNonSEPDNSKEY := map[uint16][]string{}
	dnskeyNotSignedByCDS := map[uint16][]string{}
	cdsNotSignedByCDS := map[uint16][]string{}
	cdsNotSigned := map[string]bool{}
	cdsSignedByUnknownDNSKEY := map[uint16][]string{}
	cdsInvalidRRSIG := map[keytagReason][]string{}

	nssDel, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	nssChild, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range append(nssDel, nssChild...) {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))

	testingTime := util.Now(ctx)
	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			nsIP           string
			cdsRecords     []*dns.CDS
			cdsRRSIG       []*dns.RRSIG
			dnskeyRecords  []*dns.DNSKEY
			dnskeyRRSIG    []*dns.RRSIG
			testingTime    time.Time
			hasTestingTime bool
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{nsIP: ns.Address.String()}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				useVC := false
				cdsResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "CDS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if cdsResp.Msg == nil || !cdsResp.AA() || cdsResp.Rcode() != "NOERROR" {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range cdsResp.GetRecords("CDS", "answer") {
					if cds, ok := rr.(*dns.CDS); ok {
						outcome.cdsRecords = append(outcome.cdsRecords, cds)
					}
				}
				if len(outcome.cdsRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range cdsResp.GetRecords("RRSIG", "answer") {
					if sig, ok := rr.(*dns.RRSIG); ok {
						outcome.cdsRRSIG = append(outcome.cdsRRSIG, sig)
					}
				}

				useVC = false
				dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if dnskeyResp.Msg == nil || !dnskeyResp.AA() || dnskeyResp.Rcode() != "NOERROR" {
					outcomes[i] = outcome
					return nil
				}
				outcome.dnskeyRecords = apexDNSKEYs(dnskeyResp, z.Name)
				if len(outcome.dnskeyRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range dnskeyResp.GetRecords("RRSIG", "answer") {
					if sig, ok := rr.(*dns.RRSIG); ok {
						outcome.dnskeyRRSIG = append(outcome.dnskeyRRSIG, sig)
					}
				}
				outcome.testingTime = packetTime(ctx, dnskeyResp)
				outcome.hasTestingTime = true
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if len(outcome.cdsRecords) > 0 {
				cdsRRsets[outcome.nsIP] = outcome.cdsRecords
				cdsRRSIG[outcome.nsIP] = outcome.cdsRRSIG
			}
			if len(outcome.dnskeyRecords) > 0 {
				dnskeyRRsets[outcome.nsIP] = outcome.dnskeyRecords
				dnskeyRRSIG[outcome.nsIP] = outcome.dnskeyRRSIG
				if outcome.hasTestingTime {
					testingTime = outcome.testingTime
				}
			}
		}
	}

	if len(cdsRRsets) > 0 {
		orderedIPs := make([]string, 0, len(ordered))
		seenIPs := map[string]bool{}
		for _, ns := range ordered {
			ip := ns.Address.String()
			orderedIPs = append(orderedIPs, ip)
			seenIPs[ip] = true
		}
		var extraIPs []string
		for nsIP := range cdsRRsets {
			if !seenIPs[nsIP] {
				extraIPs = append(extraIPs, nsIP)
			}
		}
		sort.Strings(extraIPs)
		orderedIPs = append(orderedIPs, extraIPs...)

		type validationOutcome struct {
			nsIP                     string
			noDNSKEYRRset            bool
			mixedDeleteCDS           bool
			deleteCDS                bool
			cdsNotSigned             bool
			noMatchCDSWithDNSKEY     map[uint16]bool
			cdsPointsToNonZoneDNSKEY map[uint16]bool
			cdsPointsToNonSEPDNSKEY  map[uint16]bool
			dnskeyNotSignedByCDS     map[uint16]bool
			cdsNotSignedByCDS        map[uint16]bool
			cdsSignedByUnknownDNSKEY map[uint16]bool
			cdsInvalidRRSIG          map[keytagReason]bool
		}

		var tasks []parallel.Task[validationOutcome]
		for _, nsIP := range orderedIPs {
			cdsRecords := cdsRRsets[nsIP]
			if len(cdsRecords) == 0 {
				continue
			}
			nsIP := nsIP
			tasks = append(tasks, func(_ context.Context) (validationOutcome, error) {
				outcome := validationOutcome{
					nsIP:                     nsIP,
					noMatchCDSWithDNSKEY:     map[uint16]bool{},
					cdsPointsToNonZoneDNSKEY: map[uint16]bool{},
					cdsPointsToNonSEPDNSKEY:  map[uint16]bool{},
					dnskeyNotSignedByCDS:     map[uint16]bool{},
					cdsNotSignedByCDS:        map[uint16]bool{},
					cdsSignedByUnknownDNSKEY: map[uint16]bool{},
					cdsInvalidRRSIG:          map[keytagReason]bool{},
				}

				hasDelete := false
				hasNonDelete := false
				for _, cds := range cdsRecords {
					if cds.Algorithm == 0 {
						hasDelete = true
					} else {
						hasNonDelete = true
					}
				}
				if hasDelete {
					if hasNonDelete {
						outcome.mixedDeleteCDS = true
					} else {
						outcome.deleteCDS = true
					}
					return outcome, nil
				}

				dnskeys := dnskeyRRsets[nsIP]
				if len(dnskeys) == 0 {
					outcome.noDNSKEYRRset = true
					return outcome, nil
				}

				for _, cds := range cdsRecords {
					if cds.Algorithm == 0 {
						continue
					}
					keytag := cds.KeyTag
					var matchingDNSKEYs []*dns.DNSKEY
					for _, dnskey := range dnskeys {
						if keyTag(dnskey) == keytag {
							matchingDNSKEYs = append(matchingDNSKEYs, dnskey)
						}
					}
					if len(matchingDNSKEYs) == 0 {
						outcome.noMatchCDSWithDNSKEY[keytag] = true
						continue
					}
					hasNonZone := false
					for _, dnskey := range matchingDNSKEYs {
						if dnskey.Flags&dns.FlagZONE == 0 {
							hasNonZone = true
							break
						}
					}
					if hasNonZone {
						outcome.cdsPointsToNonZoneDNSKEY[keytag] = true
						continue
					}

					if !rrsigHasKeytag(dnskeyRRSIG[nsIP], keytag) {
						outcome.dnskeyNotSignedByCDS[keytag] = true
					}
					if !rrsigHasKeytag(cdsRRSIG[nsIP], keytag) {
						outcome.cdsNotSignedByCDS[keytag] = true
					}
					hasNonSEP := false
					for _, dnskey := range matchingDNSKEYs {
						if dnskey.Flags&dns.FlagSEP == 0 {
							hasNonSEP = true
							break
						}
					}
					if hasNonSEP {
						outcome.cdsPointsToNonSEPDNSKEY[keytag] = true
					}
				}

				if len(cdsRRSIG[nsIP]) == 0 {
					outcome.cdsNotSigned = true
				} else {
					rrset := make([]dns.RR, 0, len(cdsRecords))
					for _, cds := range cdsRecords {
						rrset = append(rrset, cds)
					}
					for _, sig := range capRRSIGs(ctx, cdsRRSIG[nsIP]) {
						keytag := sig.KeyTag
						matchingDNSKEYs, _ := candidateKeys(ctx, sig, dnskeys)
						if len(matchingDNSKEYs) == 0 {
							outcome.cdsSignedByUnknownDNSKEY[keytag] = true
							continue
						}
						verified, errs := verifyCandidates(sig, rrset, matchingDNSKEYs, testingTime)
						valid := verified != nil
						if !valid {
							outcome.cdsInvalidRRSIG[keytagReason{keytag, sigFailReason(errs...)}] = true
						}
					}
				}

				return outcome, nil
			})
		}

		if len(tasks) > 0 {
			parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
			validationResults := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: parallelism, CancelOnError: false})
			for _, res := range validationResults {
				if res.Err != nil {
					return results, res.Err
				}
				outcome := res.Value
				if outcome.noDNSKEYRRset {
					noDNSKEYRRset[outcome.nsIP] = true
				}
				if outcome.mixedDeleteCDS {
					mixedDeleteCDS[outcome.nsIP] = true
				}
				if outcome.deleteCDS {
					deleteCDS[outcome.nsIP] = true
				}
				if outcome.cdsNotSigned {
					cdsNotSigned[outcome.nsIP] = true
				}
				for keytag := range outcome.noMatchCDSWithDNSKEY {
					noMatchCDSWithDNSKEY[keytag] = append(noMatchCDSWithDNSKEY[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdsPointsToNonZoneDNSKEY {
					cdsPointsToNonZoneDNSKEY[keytag] = append(cdsPointsToNonZoneDNSKEY[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdsPointsToNonSEPDNSKEY {
					cdsPointsToNonSEPDNSKEY[keytag] = append(cdsPointsToNonSEPDNSKEY[keytag], outcome.nsIP)
				}
				for keytag := range outcome.dnskeyNotSignedByCDS {
					dnskeyNotSignedByCDS[keytag] = append(dnskeyNotSignedByCDS[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdsNotSignedByCDS {
					cdsNotSignedByCDS[keytag] = append(cdsNotSignedByCDS[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdsSignedByUnknownDNSKEY {
					cdsSignedByUnknownDNSKEY[keytag] = append(cdsSignedByUnknownDNSKEY[keytag], outcome.nsIP)
				}
				for kr := range outcome.cdsInvalidRRSIG {
					cdsInvalidRRSIG[kr] = append(cdsInvalidRRSIG[kr], outcome.nsIP)
				}
			}
		}

		if len(noDNSKEYRRset) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(noDNSKEYRRset))
			if err := appendLog(ctx, &results, testcase, "DS16_CDS_WITHOUT_DNSKEY", args); err != nil {
				return results, err
			}
		}

		if len(mixedDeleteCDS) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(mixedDeleteCDS))
			if err := appendLog(ctx, &results, testcase, "DS16_MIXED_DELETE_CDS", args); err != nil {
				return results, err
			}
		}

		if len(deleteCDS) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(deleteCDS))
			if err := appendLog(ctx, &results, testcase, "DS16_DELETE_CDS", args); err != nil {
				return results, err
			}
		}

		if len(noMatchCDSWithDNSKEY) > 0 {
			keytags := make([]int, 0, len(noMatchCDSWithDNSKEY))
			for keytag := range noMatchCDSWithDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, noMatchCDSWithDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS16_CDS_MATCHES_NO_DNSKEY", args); err != nil {
					return results, err
				}
			}
		}

		if len(cdsPointsToNonZoneDNSKEY) > 0 {
			keytags := make([]int, 0, len(cdsPointsToNonZoneDNSKEY))
			for keytag := range cdsPointsToNonZoneDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdsPointsToNonZoneDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS16_CDS_MATCHES_NON_ZONE_DNSKEY", args); err != nil {
					return results, err
				}
			}
		}

		if len(cdsPointsToNonSEPDNSKEY) > 0 {
			keytags := make([]int, 0, len(cdsPointsToNonSEPDNSKEY))
			for keytag := range cdsPointsToNonSEPDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdsPointsToNonSEPDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS16_CDS_MATCHES_NON_SEP_DNSKEY", args); err != nil {
					return results, err
				}
			}
		}

		if len(dnskeyNotSignedByCDS) > 0 {
			keytags := make([]int, 0, len(dnskeyNotSignedByCDS))
			for keytag := range dnskeyNotSignedByCDS {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, dnskeyNotSignedByCDS[kt])
				if err := appendLog(ctx, &results, testcase, "DS16_DNSKEY_NOT_SIGNED_BY_CDS", args); err != nil {
					return results, err
				}
			}
		}

		if len(cdsNotSignedByCDS) > 0 {
			keytags := make([]int, 0, len(cdsNotSignedByCDS))
			for keytag := range cdsNotSignedByCDS {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdsNotSignedByCDS[kt])
				if err := appendLog(ctx, &results, testcase, "DS16_CDS_NOT_SIGNED_BY_CDS", args); err != nil {
					return results, err
				}
			}
		}

		for _, kr := range sortedKeytagReasons(cdsInvalidRRSIG) {
			args := map[string]any{
				"keytag": kr.keytag,
				"reason": kr.reason,
			}
			setTypedAddressesFromValues(args, cdsInvalidRRSIG[kr])
			if err := appendLog(ctx, &results, testcase, "DS16_CDS_INVALID_RRSIG", args); err != nil {
				return results, err
			}
		}

		if len(cdsNotSigned) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(cdsNotSigned))
			if err := appendLog(ctx, &results, testcase, "DS16_CDS_UNSIGNED", args); err != nil {
				return results, err
			}
		}

		if len(cdsSignedByUnknownDNSKEY) > 0 {
			keytags := make([]int, 0, len(cdsSignedByUnknownDNSKEY))
			for keytag := range cdsSignedByUnknownDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdsSignedByUnknownDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS16_CDS_SIGNED_BY_UNKNOWN_DNSKEY", args); err != nil {
					return results, err
				}
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC17 runs the DNSSEC17 test case.
func DNSSEC17(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC17"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	queryTypes := []string{"CDNSKEY", "DNSKEY"}
	cdnskeyRRsets := map[string][]*dns.CDNSKEY{}
	cdnskeyRRSIG := map[string][]*dns.RRSIG{}
	dnskeyRRsets := map[string][]*dns.DNSKEY{}
	dnskeyRRSIG := map[string][]*dns.RRSIG{}
	noDNSKEYRRset := map[string]bool{}
	mixedDeleteCDNSKEY := map[string]bool{}
	deleteCDNSKEY := map[string]bool{}
	noMatchCDNSKEYWithDNSKEY := map[uint16][]string{}
	cdnskeyIsNonZone := map[uint16][]string{}
	cdnskeyIsNonSEP := map[uint16][]string{}
	dnskeyNotSignedByCDNSKEY := map[uint16][]string{}
	cdnskeyNotSignedByCDNSKEY := map[uint16][]string{}
	cdnskeyNotSigned := map[string]bool{}
	cdnskeySignedByUnknownDNSKEY := map[uint16][]string{}
	cdnskeyInvalidRRSIG := map[keytagReason][]string{}

	nssDel, err := glueNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	nssChild, err := apexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range append(nssDel, nssChild...) {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))

	testingTime := util.Now(ctx)
	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			nsIP           string
			cdnskeyRecords []*dns.CDNSKEY
			cdnskeyRRSIG   []*dns.RRSIG
			dnskeyRecords  []*dns.DNSKEY
			dnskeyRRSIG    []*dns.RRSIG
			testingTime    time.Time
			hasTestingTime bool
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{nsIP: ns.Address.String()}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				useVC := false
				cdnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "CDNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if cdnskeyResp.Msg == nil || !cdnskeyResp.AA() || cdnskeyResp.Rcode() != "NOERROR" {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range cdnskeyResp.GetRecords("CDNSKEY", "answer") {
					if cdnskey, ok := rr.(*dns.CDNSKEY); ok {
						outcome.cdnskeyRecords = append(outcome.cdnskeyRecords, cdnskey)
					}
				}
				if len(outcome.cdnskeyRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range cdnskeyResp.GetRecords("RRSIG", "answer") {
					if sig, ok := rr.(*dns.RRSIG); ok {
						outcome.cdnskeyRRSIG = append(outcome.cdnskeyRRSIG, sig)
					}
				}

				useVC = false
				dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if dnskeyResp.Msg == nil || !dnskeyResp.AA() || dnskeyResp.Rcode() != "NOERROR" {
					outcomes[i] = outcome
					return nil
				}
				outcome.dnskeyRecords = apexDNSKEYs(dnskeyResp, z.Name)
				if len(outcome.dnskeyRecords) == 0 {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range dnskeyResp.GetRecords("RRSIG", "answer") {
					if sig, ok := rr.(*dns.RRSIG); ok {
						outcome.dnskeyRRSIG = append(outcome.dnskeyRRSIG, sig)
					}
				}
				outcome.testingTime = packetTime(ctx, dnskeyResp)
				outcome.hasTestingTime = true
				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if len(outcome.cdnskeyRecords) > 0 {
				cdnskeyRRsets[outcome.nsIP] = outcome.cdnskeyRecords
				cdnskeyRRSIG[outcome.nsIP] = outcome.cdnskeyRRSIG
			}
			if len(outcome.dnskeyRecords) > 0 {
				dnskeyRRsets[outcome.nsIP] = outcome.dnskeyRecords
				dnskeyRRSIG[outcome.nsIP] = outcome.dnskeyRRSIG
				if outcome.hasTestingTime {
					testingTime = outcome.testingTime
				}
			}
		}
	}

	if len(cdnskeyRRsets) > 0 {
		orderedIPs := make([]string, 0, len(ordered))
		seenIPs := map[string]bool{}
		for _, ns := range ordered {
			ip := ns.Address.String()
			orderedIPs = append(orderedIPs, ip)
			seenIPs[ip] = true
		}
		var extraIPs []string
		for nsIP := range cdnskeyRRsets {
			if !seenIPs[nsIP] {
				extraIPs = append(extraIPs, nsIP)
			}
		}
		sort.Strings(extraIPs)
		orderedIPs = append(orderedIPs, extraIPs...)

		type validationOutcome struct {
			nsIP                         string
			noDNSKEYRRset                bool
			mixedDeleteCDNSKEY           bool
			deleteCDNSKEY                bool
			cdnskeyNotSigned             bool
			noMatchCDNSKEYWithDNSKEY     map[uint16]bool
			cdnskeyIsNonZone             map[uint16]bool
			cdnskeyIsNonSEP              map[uint16]bool
			dnskeyNotSignedByCDNSKEY     map[uint16]bool
			cdnskeyNotSignedByCDNSKEY    map[uint16]bool
			cdnskeySignedByUnknownDNSKEY map[uint16]bool
			cdnskeyInvalidRRSIG          map[keytagReason]bool
		}

		var tasks []parallel.Task[validationOutcome]
		for _, nsIP := range orderedIPs {
			cdnskeyRecords := cdnskeyRRsets[nsIP]
			if len(cdnskeyRecords) == 0 {
				continue
			}
			nsIP := nsIP
			tasks = append(tasks, func(_ context.Context) (validationOutcome, error) {
				outcome := validationOutcome{
					nsIP:                         nsIP,
					noMatchCDNSKEYWithDNSKEY:     map[uint16]bool{},
					cdnskeyIsNonZone:             map[uint16]bool{},
					cdnskeyIsNonSEP:              map[uint16]bool{},
					dnskeyNotSignedByCDNSKEY:     map[uint16]bool{},
					cdnskeyNotSignedByCDNSKEY:    map[uint16]bool{},
					cdnskeySignedByUnknownDNSKEY: map[uint16]bool{},
					cdnskeyInvalidRRSIG:          map[keytagReason]bool{},
				}

				hasDelete := false
				hasNonDelete := false
				for _, cdnskey := range cdnskeyRecords {
					if cdnskey.Algorithm == 0 {
						hasDelete = true
					} else {
						hasNonDelete = true
					}
				}
				if hasDelete {
					if hasNonDelete {
						outcome.mixedDeleteCDNSKEY = true
					} else {
						outcome.deleteCDNSKEY = true
					}
					return outcome, nil
				}

				dnskeys := dnskeyRRsets[nsIP]
				if len(dnskeys) == 0 {
					outcome.noDNSKEYRRset = true
					return outcome, nil
				}

				for _, cdnskey := range cdnskeyRecords {
					if cdnskey.Algorithm == 0 {
						continue
					}
					keytag := keyTag(&cdnskey.DNSKEY)
					if cdnskey.Flags&dns.FlagZONE == 0 {
						outcome.cdnskeyIsNonZone[keytag] = true
						continue
					}
					if cdnskey.Flags&dns.FlagSEP == 0 {
						outcome.cdnskeyIsNonSEP[keytag] = true
					}

					var matchingDNSKEYs []*dns.DNSKEY
					for _, dnskey := range dnskeys {
						if keyTag(dnskey) == keytag {
							matchingDNSKEYs = append(matchingDNSKEYs, dnskey)
						}
					}
					if len(matchingDNSKEYs) == 0 {
						outcome.noMatchCDNSKEYWithDNSKEY[keytag] = true
						continue
					}

					if !rrsigHasKeytag(dnskeyRRSIG[nsIP], keytag) {
						outcome.dnskeyNotSignedByCDNSKEY[keytag] = true
					}
					if !rrsigHasKeytag(cdnskeyRRSIG[nsIP], keytag) {
						outcome.cdnskeyNotSignedByCDNSKEY[keytag] = true
					}
				}

				if len(cdnskeyRRSIG[nsIP]) == 0 {
					outcome.cdnskeyNotSigned = true
				} else {
					rrset := make([]dns.RR, 0, len(cdnskeyRecords))
					for _, cdnskey := range cdnskeyRecords {
						rrset = append(rrset, cdnskey)
					}
					for _, sig := range capRRSIGs(ctx, cdnskeyRRSIG[nsIP]) {
						keytag := sig.KeyTag
						matchingDNSKEYs, _ := candidateKeys(ctx, sig, dnskeys)
						if len(matchingDNSKEYs) == 0 {
							outcome.cdnskeySignedByUnknownDNSKEY[keytag] = true
							continue
						}
						verified, errs := verifyCandidates(sig, rrset, matchingDNSKEYs, testingTime)
						valid := verified != nil
						if !valid {
							outcome.cdnskeyInvalidRRSIG[keytagReason{keytag, sigFailReason(errs...)}] = true
						}
					}
				}

				return outcome, nil
			})
		}

		if len(tasks) > 0 {
			parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
			validationResults := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: parallelism, CancelOnError: false})
			for _, res := range validationResults {
				if res.Err != nil {
					return results, res.Err
				}
				outcome := res.Value
				if outcome.noDNSKEYRRset {
					noDNSKEYRRset[outcome.nsIP] = true
				}
				if outcome.mixedDeleteCDNSKEY {
					mixedDeleteCDNSKEY[outcome.nsIP] = true
				}
				if outcome.deleteCDNSKEY {
					deleteCDNSKEY[outcome.nsIP] = true
				}
				if outcome.cdnskeyNotSigned {
					cdnskeyNotSigned[outcome.nsIP] = true
				}
				for keytag := range outcome.noMatchCDNSKEYWithDNSKEY {
					noMatchCDNSKEYWithDNSKEY[keytag] = append(noMatchCDNSKEYWithDNSKEY[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdnskeyIsNonZone {
					cdnskeyIsNonZone[keytag] = append(cdnskeyIsNonZone[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdnskeyIsNonSEP {
					cdnskeyIsNonSEP[keytag] = append(cdnskeyIsNonSEP[keytag], outcome.nsIP)
				}
				for keytag := range outcome.dnskeyNotSignedByCDNSKEY {
					dnskeyNotSignedByCDNSKEY[keytag] = append(dnskeyNotSignedByCDNSKEY[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdnskeyNotSignedByCDNSKEY {
					cdnskeyNotSignedByCDNSKEY[keytag] = append(cdnskeyNotSignedByCDNSKEY[keytag], outcome.nsIP)
				}
				for keytag := range outcome.cdnskeySignedByUnknownDNSKEY {
					cdnskeySignedByUnknownDNSKEY[keytag] = append(cdnskeySignedByUnknownDNSKEY[keytag], outcome.nsIP)
				}
				for kr := range outcome.cdnskeyInvalidRRSIG {
					cdnskeyInvalidRRSIG[kr] = append(cdnskeyInvalidRRSIG[kr], outcome.nsIP)
				}
			}
		}

		if len(noDNSKEYRRset) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(noDNSKEYRRset))
			if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_WITHOUT_DNSKEY", args); err != nil {
				return results, err
			}
		}

		if len(mixedDeleteCDNSKEY) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(mixedDeleteCDNSKEY))
			if err := appendLog(ctx, &results, testcase, "DS17_MIXED_DELETE_CDNSKEY", args); err != nil {
				return results, err
			}
		}

		if len(deleteCDNSKEY) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(deleteCDNSKEY))
			if err := appendLog(ctx, &results, testcase, "DS17_DELETE_CDNSKEY", args); err != nil {
				return results, err
			}
		}

		if len(noMatchCDNSKEYWithDNSKEY) > 0 {
			keytags := make([]int, 0, len(noMatchCDNSKEYWithDNSKEY))
			for keytag := range noMatchCDNSKEYWithDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, noMatchCDNSKEYWithDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_MATCHES_NO_DNSKEY", args); err != nil {
					return results, err
				}
			}
		}

		if len(cdnskeyIsNonZone) > 0 {
			keytags := make([]int, 0, len(cdnskeyIsNonZone))
			for keytag := range cdnskeyIsNonZone {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdnskeyIsNonZone[kt])
				if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_IS_NON_ZONE", args); err != nil {
					return results, err
				}
			}
		}

		if len(cdnskeyIsNonSEP) > 0 {
			keytags := make([]int, 0, len(cdnskeyIsNonSEP))
			for keytag := range cdnskeyIsNonSEP {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdnskeyIsNonSEP[kt])
				if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_IS_NON_SEP", args); err != nil {
					return results, err
				}
			}
		}

		if len(dnskeyNotSignedByCDNSKEY) > 0 {
			keytags := make([]int, 0, len(dnskeyNotSignedByCDNSKEY))
			for keytag := range dnskeyNotSignedByCDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, dnskeyNotSignedByCDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS17_DNSKEY_NOT_SIGNED_BY_CDNSKEY", args); err != nil {
					return results, err
				}
			}
		}

		if len(cdnskeyNotSignedByCDNSKEY) > 0 {
			keytags := make([]int, 0, len(cdnskeyNotSignedByCDNSKEY))
			for keytag := range cdnskeyNotSignedByCDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdnskeyNotSignedByCDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_NOT_SIGNED_BY_CDNSKEY", args); err != nil {
					return results, err
				}
			}
		}

		for _, kr := range sortedKeytagReasons(cdnskeyInvalidRRSIG) {
			args := map[string]any{
				"keytag": kr.keytag,
				"reason": kr.reason,
			}
			setTypedAddressesFromValues(args, cdnskeyInvalidRRSIG[kr])
			if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_INVALID_RRSIG", args); err != nil {
				return results, err
			}
		}

		if len(cdnskeyNotSigned) > 0 {
			args := map[string]any{}
			setTypedAddressesFromValues(args, mapKeysSorted(cdnskeyNotSigned))
			if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_UNSIGNED", args); err != nil {
				return results, err
			}
		}

		if len(cdnskeySignedByUnknownDNSKEY) > 0 {
			keytags := make([]int, 0, len(cdnskeySignedByUnknownDNSKEY))
			for keytag := range cdnskeySignedByUnknownDNSKEY {
				keytags = append(keytags, int(keytag))
			}
			sort.Ints(keytags)
			for _, keytag := range keytags {
				kt := uint16(keytag)
				args := map[string]any{
					"keytag": kt,
				}
				setTypedAddressesFromValues(args, cdnskeySignedByUnknownDNSKEY[kt])
				if err := appendLog(ctx, &results, testcase, "DS17_CDNSKEY_SIGNED_BY_UNKNOWN_DNSKEY", args); err != nil {
					return results, err
				}
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// DNSSEC18 runs the DNSSEC18 test case.
func DNSSEC18(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC18"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	var dsRecords []*dns.DS
	dsNoMatchCDSRRSIG := map[string]bool{}
	dsNoMatchCDNSKEYRRSIG := map[string]bool{}

	parentNS, err := parentApexNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := map[string]nameserver.Nameserver{}
	for _, ns := range parentNS {
		nss[ns.String()] = ns
	}

	keys := slices.Sorted(maps.Keys(nss))

	var ordered []nameserver.Nameserver
	ipAlreadyProcessed := map[string]bool{}
	for _, key := range keys {
		ns := nss[key]
		nsIP := ns.Address.String()
		if ipAlreadyProcessed[nsIP] {
			continue
		}
		ipAlreadyProcessed[nsIP] = true
		ordered = append(ordered, ns)
	}

	if len(ordered) > 0 {
		type nsOutcome struct {
			dsRecords []*dns.DS
		}

		outcomes := make([]nsOutcome, len(ordered))
		tasks := make([]runner.Task, len(ordered))
		for i, ns := range ordered {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				buf := testlogger.Wrap(log, moduleName, testcase)
				outcome := nsOutcome{}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DS"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				useVC := false
				dsResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
				if dsResp.Msg == nil || dsResp.Rcode() != "NOERROR" || !dsResp.AA() {
					outcomes[i] = outcome
					return nil
				}

				dsRRs := dsResp.GetRecordsForName("DS", z.Name, "answer")
				if len(dsRRs) == 0 {
					outcomes[i] = outcome
					return nil
				}
				for _, rr := range dsRRs {
					if ds, ok := rr.(*dns.DS); ok {
						if !containsDS(outcome.dsRecords, ds) {
							outcome.dsRecords = append(outcome.dsRecords, ds)
						}
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			for _, ds := range outcome.dsRecords {
				if !containsDS(dsRecords, ds) {
					dsRecords = append(dsRecords, ds)
				}
			}
		}
	}

	if len(dsRecords) > 0 {
		queryTypes := []string{"CDNSKEY", "CDS", "DNSKEY"}
		cdsRRSIG := map[string][]*dns.RRSIG{}
		cdnskeyRRSIG := map[string][]*dns.RRSIG{}
		cdsRRsets := map[string]bool{}
		cdnskeyRRsets := map[string]bool{}
		dnskeyRRsets := map[string][]*dns.DNSKEY{}
		// rollover detection: actual record content and DNSKEY RRSIGs
		cdsRecords := map[string][]*dns.CDS{}
		cdnskeyRecords := map[string][]*dns.CDNSKEY{}
		dnskeyRRSIGs := map[string][]*dns.RRSIG{}

		nssDel, err := glueNameservers(ctx, z)
		if err != nil {
			return results, err
		}
		nssChild, err := apexNameservers(ctx, z)
		if err != nil {
			return results, err
		}

		childNSS := map[string]nameserver.Nameserver{}
		for _, ns := range append(nssDel, nssChild...) {
			childNSS[ns.String()] = ns
		}

		childKeys := slices.Sorted(maps.Keys(childNSS))

		var ordered []nameserver.Nameserver
		ipAlreadyProcessed = map[string]bool{}
		for _, key := range childKeys {
			ns := childNSS[key]
			nsIP := ns.Address.String()
			if ipAlreadyProcessed[nsIP] {
				continue
			}
			ipAlreadyProcessed[nsIP] = true
			ordered = append(ordered, ns)
		}

		if len(ordered) > 0 {
			type nsOutcome struct {
				nsIP            string
				cdsHasRRset     bool
				cdnskeyHasRRset bool
				cdsRRSIG        []*dns.RRSIG
				cdnskeyRRSIG    []*dns.RRSIG
				dnskeyRecords   []*dns.DNSKEY
				// rollover detection
				cdsRecords     []*dns.CDS
				cdnskeyRecords []*dns.CDNSKEY
				dnskeyRRSIG    []*dns.RRSIG
			}

			outcomes := make([]nsOutcome, len(ordered))
			tasks := make([]runner.Task, len(ordered))
			for i, ns := range ordered {
				tasks[i] = func(ctx context.Context, log *logger.Logger) error {
					buf := testlogger.Wrap(log, moduleName, testcase)
					outcome := nsOutcome{nsIP: ns.Address.String()}

					if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, queryTypes...); err != nil {
						return err
					} else if disabled {
						outcomes[i] = outcome
						return nil
					}

					dnssecOn := true
					useVC := false
					cdsResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "CDS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
					if cdsResp.Msg == nil || !cdsResp.AA() || cdsResp.Rcode() != "NOERROR" {
						outcomes[i] = outcome
						return nil
					}
					if len(cdsResp.GetRecords("CDS", "answer")) > 0 {
						outcome.cdsHasRRset = true
						for _, rr := range cdsResp.GetRecords("RRSIG", "answer") {
							if sig, ok := rr.(*dns.RRSIG); ok {
								outcome.cdsRRSIG = append(outcome.cdsRRSIG, sig)
							}
						}
						for _, rr := range cdsResp.GetRecords("CDS", "answer") {
							if cds, ok := rr.(*dns.CDS); ok {
								outcome.cdsRecords = append(outcome.cdsRecords, cds)
							}
						}
					}

					useVC = false
					cdnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "CDNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
					if cdnskeyResp.Msg == nil || !cdnskeyResp.AA() || cdnskeyResp.Rcode() != "NOERROR" {
						outcomes[i] = outcome
						return nil
					}
					if len(cdnskeyResp.GetRecords("CDNSKEY", "answer")) > 0 {
						outcome.cdnskeyHasRRset = true
						for _, rr := range cdnskeyResp.GetRecords("RRSIG", "answer") {
							if sig, ok := rr.(*dns.RRSIG); ok {
								outcome.cdnskeyRRSIG = append(outcome.cdnskeyRRSIG, sig)
							}
						}
						for _, rr := range cdnskeyResp.GetRecords("CDNSKEY", "answer") {
							if cdnskey, ok := rr.(*dns.CDNSKEY); ok {
								outcome.cdnskeyRecords = append(outcome.cdnskeyRecords, cdnskey)
							}
						}
					}

					useVC = false
					dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
					if dnskeyResp.Msg == nil || dnskeyResp.Rcode() != "NOERROR" || !dnskeyResp.AA() {
						outcomes[i] = outcome
						return nil
					}
					outcome.dnskeyRecords = apexDNSKEYs(dnskeyResp, z.Name)
					for _, rr := range dnskeyResp.GetRecords("RRSIG", "answer") {
						if sig, ok := rr.(*dns.RRSIG); ok && sig.TypeCovered == dns.TypeDNSKEY {
							outcome.dnskeyRRSIG = append(outcome.dnskeyRRSIG, sig)
						}
					}

					outcomes[i] = outcome
					return nil
				}
			}

			parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
			entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
			if err != nil {
				return results, err
			}
			results = append(results, entries...)

			for _, outcome := range outcomes {
				if outcome.cdsHasRRset {
					cdsRRsets[outcome.nsIP] = true
					cdsRRSIG[outcome.nsIP] = outcome.cdsRRSIG
					cdsRecords[outcome.nsIP] = outcome.cdsRecords
				}
				if outcome.cdnskeyHasRRset {
					cdnskeyRRsets[outcome.nsIP] = true
					cdnskeyRRSIG[outcome.nsIP] = outcome.cdnskeyRRSIG
					cdnskeyRecords[outcome.nsIP] = outcome.cdnskeyRecords
				}
				if len(outcome.dnskeyRecords) > 0 {
					dnskeyRRsets[outcome.nsIP] = outcome.dnskeyRecords
					dnskeyRRSIGs[outcome.nsIP] = outcome.dnskeyRRSIG
				}
			}
		}

		if (len(cdsRRsets) > 0 || len(cdnskeyRRsets) > 0) && len(dnskeyRRsets) > 0 {
			orderedIPs := make([]string, 0, len(ordered))
			seenIPs := map[string]bool{}
			for _, ns := range ordered {
				ip := ns.Address.String()
				orderedIPs = append(orderedIPs, ip)
				seenIPs[ip] = true
			}
			var extraIPs []string
			for nsIP := range cdsRRsets {
				if !seenIPs[nsIP] {
					extraIPs = append(extraIPs, nsIP)
				}
			}
			for nsIP := range cdnskeyRRsets {
				if !seenIPs[nsIP] {
					extraIPs = append(extraIPs, nsIP)
				}
			}
			if len(extraIPs) > 0 {
				sort.Strings(extraIPs)
				orderedIPs = append(orderedIPs, extraIPs...)
			}

			if len(cdsRRsets) > 0 {
				type sigOutcome struct {
					nsIP    string
					noMatch bool
				}

				var tasks []parallel.Task[sigOutcome]
				for _, nsIP := range orderedIPs {
					if !cdsRRsets[nsIP] {
						continue
					}
					nsIP := nsIP
					tasks = append(tasks, func(_ context.Context) (sigOutcome, error) {
						rrsig := cdsRRSIG[nsIP]
						dnskeys := dnskeyRRsets[nsIP]
						match := false
						for _, ds := range dsRecords {
							if !dnskeyHasKeytag(dnskeys, ds.KeyTag) {
								continue
							}
							if rrsigHasKeytag(rrsig, ds.KeyTag) {
								match = true
								break
							}
						}
						return sigOutcome{nsIP: nsIP, noMatch: !match}, nil
					})
				}

				if len(tasks) > 0 {
					parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
					validationResults := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: parallelism, CancelOnError: false})
					for _, res := range validationResults {
						if res.Err != nil {
							return results, res.Err
						}
						if res.Value.noMatch {
							dsNoMatchCDSRRSIG[res.Value.nsIP] = true
						}
					}
				}
			}

			if len(cdnskeyRRsets) > 0 {
				type sigOutcome struct {
					nsIP    string
					noMatch bool
				}

				var tasks []parallel.Task[sigOutcome]
				for _, nsIP := range orderedIPs {
					if !cdnskeyRRsets[nsIP] {
						continue
					}
					nsIP := nsIP
					tasks = append(tasks, func(_ context.Context) (sigOutcome, error) {
						rrsig := cdnskeyRRSIG[nsIP]
						dnskeys := dnskeyRRsets[nsIP]
						match := false
						for _, ds := range dsRecords {
							if !dnskeyHasKeytag(dnskeys, ds.KeyTag) {
								continue
							}
							if rrsigHasKeytag(rrsig, ds.KeyTag) {
								match = true
								break
							}
						}
						return sigOutcome{nsIP: nsIP, noMatch: !match}, nil
					})
				}

				if len(tasks) > 0 {
					parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
					validationResults := parallel.RunOrdered(ctx, tasks, parallel.Options{Limit: parallelism, CancelOnError: false})
					for _, res := range validationResults {
						if res.Err != nil {
							return results, res.Err
						}
						if res.Value.noMatch {
							dsNoMatchCDNSKEYRRSIG[res.Value.nsIP] = true
						}
					}
				}
			}

			if len(dsNoMatchCDSRRSIG) > 0 {
				args := map[string]any{}
				setTypedAddressesFromValues(args, mapKeysSorted(dsNoMatchCDSRRSIG))
				if err := appendLog(ctx, &results, testcase, "DS18_NO_MATCH_CDS_RRSIG_DS", args); err != nil {
					return results, err
				}
			}
			if len(dsNoMatchCDNSKEYRRSIG) > 0 {
				args := map[string]any{}
				setTypedAddressesFromValues(args, mapKeysSorted(dsNoMatchCDNSKEYRRSIG))
				if err := appendLog(ctx, &results, testcase, "DS18_NO_MATCH_CDNSKEY_RRSIG_DS", args); err != nil {
					return results, err
				}
			}
			var matchedCDSIPs []string
			for nsIP := range cdsRRsets {
				if !dsNoMatchCDSRRSIG[nsIP] {
					matchedCDSIPs = append(matchedCDSIPs, nsIP)
				}
			}
			if len(matchedCDSIPs) > 0 {
				sort.Strings(matchedCDSIPs)
				args := map[string]any{}
				setTypedAddressesFromValues(args, matchedCDSIPs)
				if err := appendLog(ctx, &results, testcase, "DS18_MATCH_CDS_RRSIG_DS", args); err != nil {
					return results, err
				}
			}
			var matchedCDNSKEYIPs []string
			for nsIP := range cdnskeyRRsets {
				if !dsNoMatchCDNSKEYRRSIG[nsIP] {
					matchedCDNSKEYIPs = append(matchedCDNSKEYIPs, nsIP)
				}
			}
			if len(matchedCDNSKEYIPs) > 0 {
				sort.Strings(matchedCDNSKEYIPs)
				args := map[string]any{}
				setTypedAddressesFromValues(args, matchedCDNSKEYIPs)
				if err := appendLog(ctx, &results, testcase, "DS18_MATCH_CDNSKEY_RRSIG_DS", args); err != nil {
					return results, err
				}
			}
		}

		// Rollover detection: CDS/CDNSKEY content vs parent DS, plus soft signals.
		var rolloverEvidence bool

		// CDS-vs-DS content comparison using first NS with at least one non-DELETE CDS.
		for _, ns := range ordered {
			ip := ns.Address.String()
			if !cdsRRsets[ip] {
				continue
			}
			var nonDel []*dns.CDS
			for _, cds := range cdsRecords[ip] {
				if cds.Algorithm != 0 { // skip DELETE sentinel (Algorithm == 0)
					nonDel = append(nonDel, cds)
				}
			}
			if len(nonDel) == 0 {
				continue
			}
			args := map[string]any{
				"cds_keytags": keytags16FromCDS(nonDel),
				"ds_keytags":  keytags16FromDS(dsRecords),
			}
			if cdsContentMatchesDS(nonDel, dsRecords) {
				if err := appendLog(ctx, &results, testcase, "DS18_CDS_MATCHES_DS", args); err != nil {
					return results, err
				}
			} else {
				rolloverEvidence = true
				if err := appendLog(ctx, &results, testcase, "DS18_CDS_ROLLOVER_SIGNALED", args); err != nil {
					return results, err
				}
			}
			break
		}

		// CDNSKEY-vs-DS content comparison using first NS with at least one non-DELETE CDNSKEY.
		for _, ns := range ordered {
			ip := ns.Address.String()
			if !cdnskeyRRsets[ip] {
				continue
			}
			var nonDel []*dns.CDNSKEY
			for _, cdnskey := range cdnskeyRecords[ip] {
				if cdnskey.Algorithm != 0 {
					nonDel = append(nonDel, cdnskey)
				}
			}
			if len(nonDel) == 0 {
				continue
			}
			args := map[string]any{
				"cdnskey_keytags": keytags16FromCDNSKEY(nonDel),
				"ds_keytags":      keytags16FromDS(dsRecords),
			}
			if cdnskeyContentMatchesDS(nonDel, dsRecords) {
				if err := appendLog(ctx, &results, testcase, "DS18_CDNSKEY_MATCHES_DS", args); err != nil {
					return results, err
				}
			} else {
				rolloverEvidence = true
				if err := appendLog(ctx, &results, testcase, "DS18_CDNSKEY_ROLLOVER_SIGNALED", args); err != nil {
					return results, err
				}
			}
			break
		}

		// Soft signals: use first NS with DNSKEY records.
		for _, ns := range ordered {
			ip := ns.Address.String()
			dnskeys := dnskeyRRsets[ip]
			if len(dnskeys) == 0 {
				continue
			}

			sepKeytags := make(map[uint16]bool)
			for _, key := range dnskeys {
				if key.Flags&dns.FlagSEP != 0 {
					sepKeytags[keyTag(key)] = true
				}
			}
			dnskeyKeytagSet := make(map[uint16]bool)
			for _, key := range dnskeys {
				dnskeyKeytagSet[keyTag(key)] = true
			}
			dsKeytags := make(map[uint16]bool)
			for _, ds := range dsRecords {
				dsKeytags[ds.KeyTag] = true
			}
			// KSK keytags appearing in DNSKEY RRSIGs (double-signature indicator).
			dnskeySigners := make(map[uint16]bool)
			for _, sig := range dnskeyRRSIGs[ip] {
				if sepKeytags[sig.KeyTag] {
					dnskeySigners[sig.KeyTag] = true
				}
			}

			if len(sepKeytags) > 1 {
				rolloverEvidence = true
				if err := appendLog(ctx, &results, testcase, "DS18_ROLLOVER_EVIDENCE_MULTI_KSK",
					map[string]any{"keytags": sortedKeytags16(sepKeytags)}); err != nil {
					return results, err
				}
			}
			if len(dnskeySigners) > 1 {
				rolloverEvidence = true
				if err := appendLog(ctx, &results, testcase, "DS18_ROLLOVER_EVIDENCE_DOUBLE_SIG",
					map[string]any{"keytags": sortedKeytags16(dnskeySigners)}); err != nil {
					return results, err
				}
			}
			if orphaned := setDiff16(dsKeytags, dnskeyKeytagSet); len(orphaned) > 0 {
				rolloverEvidence = true
				if err := appendLog(ctx, &results, testcase, "DS18_ROLLOVER_EVIDENCE_DS_WITHOUT_DNSKEY",
					map[string]any{"keytags": orphaned}); err != nil {
					return results, err
				}
			}
			if orphaned := setDiff16(sepKeytags, dsKeytags); len(orphaned) > 0 {
				rolloverEvidence = true
				if err := appendLog(ctx, &results, testcase, "DS18_ROLLOVER_EVIDENCE_DNSKEY_WITHOUT_DS",
					map[string]any{"keytags": orphaned}); err != nil {
					return results, err
				}
			}
			break
		}

		// No CDS/CDNSKEY but rollover evidence: on-demand publication (e.g. Knot DNS).
		if len(cdsRRsets) == 0 && len(cdnskeyRRsets) == 0 && rolloverEvidence {
			if err := appendLog(ctx, &results, testcase, "DS18_NO_CDS_CDNSKEY_BUT_ROLLOVER_EVIDENCE", map[string]any{}); err != nil {
				return results, err
			}
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

type dnssec19Key struct {
	keytag uint16
	algo   uint8
}

type dnssec19FindingKey struct {
	key           dnssec19Key
	check         string
	blocklistName string
}

// DNSSEC19 runs the DNSSEC19 test case.
func DNSSEC19(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC19"
	var results []*logger.Entry
	ctx = withRunScope(ctx, testcase, z.Name)

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	prof := profile.FromContext(ctx)
	blocklistPath := strings.TrimSpace(prof.Badkeys.Path)
	bl, err := badkeys.LoaderFromContext(ctx).Load(blocklistPath)
	if err != nil {
		bl = nil
	}
	if bl == nil {
		if err := appendLog(ctx, &results, testcase, "DS19_BLOCKLIST_NOT_FOUND", nil); err != nil {
			return results, err
		}
	}

	delItems, err := delegationNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	zoneItems, err := zoneNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	merged := map[string]nameserver.Nameserver{}
	for _, ns := range append(nameserversFromNSItems(ctx, z, delItems), nameserversFromNSItems(ctx, z, zoneItems)...) {
		merged[strings.ToLower(ns.String())] = ns
	}

	keys := slices.Sorted(maps.Keys(merged))

	ordered := make([]nameserver.Nameserver, 0, len(keys))
	for _, key := range keys {
		ordered = append(ordered, merged[key])
	}
	nsByIP := nameserversByIP(ordered)
	checks := &dnssec19Checks{bl: bl, runs: map[string]func() ([]badkeys.Finding, error){}}

	findingServers := map[dnssec19FindingKey][]logargs.Server{}
	okServers := map[dnssec19Key][]logargs.Server{}
	var ignored []logargs.Server
	var noDNSKEY []logargs.Server
	respondsWithDNSKEY := false

	if len(nsByIP) > 0 {
		type nsOutcome struct {
			respondsWithDNSKEY bool
			ignored            []logargs.Server
			noDNSKEY           []logargs.Server
			findings           map[dnssec19FindingKey][]logargs.Server
			ok                 map[dnssec19Key][]logargs.Server
		}

		outcomes := make([]nsOutcome, len(nsByIP))
		tasks := make([]runner.Task, len(nsByIP))
		for i, matchingNS := range nsByIP {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				outcome := nsOutcome{
					findings: map[dnssec19FindingKey][]logargs.Server{},
					ok:       map[dnssec19Key][]logargs.Server{},
				}
				if len(matchingNS) == 0 {
					outcomes[i] = outcome
					return nil
				}

				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := matchingNS[0]
				servers := dnssec19ServersForNameservers(matchingNS)
				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, "DNSKEY"); err != nil {
					return err
				} else if disabled {
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.AA() {
					outcome.ignored = append(outcome.ignored, servers...)
					outcomes[i] = outcome
					return nil
				}

				dnskeyRRs := resp.GetRecordsForName("DNSKEY", z.Name, "answer")
				if len(dnskeyRRs) == 0 {
					outcome.noDNSKEY = append(outcome.noDNSKEY, servers...)
					outcomes[i] = outcome
					return nil
				}

				var dnskeys []*dns.DNSKEY
				for _, rr := range dnskeyRRs {
					if key, ok := rr.(*dns.DNSKEY); ok {
						dnskeys = append(dnskeys, key)
					}
				}
				if len(dnskeys) == 0 {
					outcome.noDNSKEY = append(outcome.noDNSKEY, servers...)
					outcomes[i] = outcome
					return nil
				}
				if len(dnskeys) > maxKeysPerAnswer {
					limitReached(ctx, boundKeysPerAnswer, maxKeysPerAnswer, len(dnskeys))
					dnskeys = dnskeys[:maxKeysPerAnswer]
				}

				outcome.respondsWithDNSKEY = true
				keysWithFindings := map[dnssec19Key]bool{}

				for _, key := range dnskeys {
					if key == nil {
						continue
					}
					keyData, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key.PublicKey))
					if err != nil || len(keyData) == 0 {
						continue
					}

					findings, err := checks.check(key.Algorithm, keyData)
					if err != nil {
						continue
					}

					keyID := dnssec19Key{keytag: keyTag(key), algo: key.Algorithm}
					if len(findings) == 0 {
						outcome.ok[keyID] = append(outcome.ok[keyID], servers...)
						continue
					}

					keysWithFindings[keyID] = true
					for _, finding := range findings {
						group := dnssec19FindingKey{
							key:           keyID,
							check:         finding.Check,
							blocklistName: finding.BlocklistName,
						}
						outcome.findings[group] = append(outcome.findings[group], servers...)
					}
				}

				for keyID := range keysWithFindings {
					delete(outcome.ok, keyID)
				}

				outcomes[i] = outcome
				return nil
			}
		}

		parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
		entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
		if err != nil {
			return results, err
		}
		results = append(results, entries...)

		for _, outcome := range outcomes {
			if outcome.respondsWithDNSKEY {
				respondsWithDNSKEY = true
			}
			ignored = append(ignored, outcome.ignored...)
			noDNSKEY = append(noDNSKEY, outcome.noDNSKEY...)

			for key, servers := range outcome.findings {
				findingServers[key] = append(findingServers[key], servers...)
			}
			for key, servers := range outcome.ok {
				okServers[key] = append(okServers[key], servers...)
			}
		}
	}

	if len(findingServers) > 0 {
		keys := make([]dnssec19FindingKey, 0, len(findingServers))
		for key := range findingServers {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			left, right := keys[i], keys[j]
			if left.key.keytag != right.key.keytag {
				return left.key.keytag < right.key.keytag
			}
			leftOrder, rightOrder := dnssec19CheckOrder(left.check), dnssec19CheckOrder(right.check)
			if leftOrder != rightOrder {
				return leftOrder < rightOrder
			}
			if left.check != right.check {
				return left.check < right.check
			}
			if left.key.algo != right.key.algo {
				return left.key.algo < right.key.algo
			}
			return left.blocklistName < right.blocklistName
		})

		for _, key := range keys {
			tag := dnssec19CheckTag(key.check)
			if tag == "" {
				continue
			}
			args := map[string]any{
				"keytag":     key.key.keytag,
				"algo_num":   key.key.algo,
				"algo_descr": dnssec19AlgoDescription(key.key.algo),
			}
			if key.check == "blocklist" && strings.TrimSpace(key.blocklistName) != "" {
				args["blocklist_name"] = key.blocklistName
			}
			if key.check == "rsainvalid" {
				args["subtest"] = "invalid_params"
			}
			setTypedServersFromEndpoints(args, findingServers[key])
			if err := appendLog(ctx, &results, testcase, tag, args); err != nil {
				return results, err
			}
		}
	}

	keysWithFindings := map[dnssec19Key]bool{}
	for key := range findingServers {
		keysWithFindings[key.key] = true
	}
	if len(okServers) > 0 {
		keys := make([]dnssec19Key, 0, len(okServers))
		for key := range okServers {
			if keysWithFindings[key] {
				continue
			}
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].keytag != keys[j].keytag {
				return keys[i].keytag < keys[j].keytag
			}
			return keys[i].algo < keys[j].algo
		})
		for _, key := range keys {
			args := map[string]any{
				"keytag":     key.keytag,
				"algo_num":   key.algo,
				"algo_descr": dnssec19AlgoDescription(key.algo),
			}
			setTypedServersFromEndpoints(args, okServers[key])
			if err := appendLog(ctx, &results, testcase, "DS19_KEY_OK", args); err != nil {
				return results, err
			}
		}
	}

	if !respondsWithDNSKEY && len(noDNSKEY) > 0 {
		args := map[string]any{}
		setTypedServersFromEndpoints(args, noDNSKEY)
		if err := appendLog(ctx, &results, testcase, "DS19_NO_DNSKEY", args); err != nil {
			return results, err
		}
	}

	if !respondsWithDNSKEY && len(noDNSKEY) == 0 && len(ignored) > 0 {
		args := map[string]any{}
		setTypedServersFromEndpoints(args, ignored)
		if err := appendLog(ctx, &results, testcase, "DS19_NO_RESPONSE", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	return results, nil
}

// dnssec19Checks runs the badkeys checks once per algorithm and public key in a run.
type dnssec19Checks struct {
	bl   *badkeys.Blocklist
	mu   sync.Mutex
	runs map[string]func() ([]badkeys.Finding, error)
}

func (c *dnssec19Checks) check(algo uint8, keyData []byte) ([]badkeys.Finding, error) {
	id := string(append([]byte{algo}, keyData...))
	c.mu.Lock()
	run, ok := c.runs[id]
	if !ok {
		run = sync.OnceValues(func() ([]badkeys.Finding, error) { return checkDNSKEY(algo, keyData, c.bl) })
		c.runs[id] = run
	}
	c.mu.Unlock()
	return run()
}

func dnssec19ServersForNameservers(servers []nameserver.Nameserver) []logargs.Server {
	if len(servers) == 0 {
		return nil
	}
	out := make([]logargs.Server, 0, len(servers))
	for _, ns := range servers {
		out = append(out, logargs.Server{
			NS:      ns.NameString(),
			Address: ns.AddressString(),
		})
	}
	return out
}

func dnssec19CheckOrder(check string) int {
	switch check {
	case "blocklist":
		return 0
	case "fermat":
		return 1
	case "pattern":
		return 2
	case "roca":
		return 3
	case "rsainvalid":
		return 4
	case "smallfactors":
		return 5
	case "smalld":
		return 6
	default:
		return 99
	}
}

func dnssec19CheckTag(check string) string {
	switch check {
	case "blocklist":
		return "DS19_BADKEY_BLOCKLIST"
	case "fermat":
		return "DS19_BADKEY_FERMAT"
	case "pattern":
		return "DS19_BADKEY_PATTERN"
	case "roca":
		return "DS19_BADKEY_ROCA"
	case "rsainvalid":
		return "DS19_BADKEY_RSA_INVALID"
	case "smallfactors":
		return "DS19_BADKEY_SMALL_FACTORS"
	case "smalld":
		return "DS19_BADKEY_SMALL_D"
	default:
		return ""
	}
}

func dnssec19AlgoDescription(algo uint8) string {
	if props, ok := algoProperties[algo]; ok && strings.TrimSpace(props.description) != "" {
		return props.description
	}
	return "Unknown"
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func symmetricDifferenceStrings(left []string, right []string) []string {
	leftSet := map[string]bool{}
	rightSet := map[string]bool{}
	for _, value := range left {
		leftSet[value] = true
	}
	for _, value := range right {
		rightSet[value] = true
	}
	out := []string{}
	for value := range leftSet {
		if !rightSet[value] {
			out = append(out, value)
		}
	}
	for value := range rightSet {
		if !leftSet[value] {
			out = append(out, value)
		}
	}
	return out
}

func intersectionStrings(left []string, right []string) []string {
	rightSet := map[string]bool{}
	for _, value := range right {
		rightSet[value] = true
	}
	out := []string{}
	for _, value := range uniqueStrings(left) {
		if rightSet[value] {
			out = append(out, value)
		}
	}
	return out
}

func typeMapFromBitmap(types []uint16) map[string]bool {
	if len(types) == 0 {
		return nil
	}
	out := map[string]bool{}
	for _, t := range types {
		if name, ok := dns.TypeToString[t]; ok {
			out[name] = true
		} else {
			out[strconv.Itoa(int(t))] = true
		}
	}
	return out
}

func typeListIncorrect(typeMap map[string]bool, mandatory []string, forbidden []string) bool {
	for _, t := range mandatory {
		if !typeMap[t] {
			return true
		}
	}
	for _, t := range forbidden {
		if typeMap[t] {
			return true
		}
	}
	return false
}

func rrOwnerMatchesZone(rr dns.RR, zoneName dnsname.Name) bool {
	if rr == nil {
		return false
	}
	owner := dnsname.New(rr.Header().Name)
	return strings.EqualFold(owner.String(), zoneName.String())
}

// signedByOtherZone reports whether every RRSIG covering rrtype at owner names a zone other than zoneName as signer.
func signedByOtherZone(resp packet.Packet, owner string, rrtype uint16, section string, zoneName dnsname.Name) bool {
	sigs := filterRRSIGByType(resp.GetRecordsForName("RRSIG", dnsname.New(owner), section), rrtype)
	if len(sigs) == 0 {
		return false
	}
	for _, sig := range sigs {
		if strings.EqualFold(dnsname.New(sig.SignerName).String(), zoneName.String()) {
			return false
		}
	}
	return true
}

// nsec3OwnerMatchesApex reports whether rr is the NSEC3 owned by the apex hash; hashed is false past the iteration bound.
func nsec3OwnerMatchesApex(ctx context.Context, rr *dns.NSEC3, apex dnsname.Name) (match, hashed bool) {
	return nsec3OwnerMatchesName(ctx, rr, apex)
}

// nsec3OwnerMatchesName reports whether rr is the NSEC3 owned by the SHA-1 hash of name; rr.Hash is not consulted.
func nsec3OwnerMatchesName(ctx context.Context, rr *dns.NSEC3, name dnsname.Name) (match, hashed bool) {
	if rr == nil {
		return false, true
	}
	hash, ok := nsec3Hash(ctx, rr, name)
	if !ok {
		return false, false
	}
	labels := dnsname.New(rr.Hdr.Name).Labels()
	return hash != "" && len(labels) > 0 && strings.EqualFold(hash, labels[0]), true
}

// nsec3FlagOptOut is the Opt-Out bit of the NSEC3 flags field (RFC 5155 section 3.1.2.1).
const nsec3FlagOptOut = 1

// nsec3Covers reports whether the hash of name lies strictly inside the span of rr; false past the iteration bound.
func nsec3Covers(ctx context.Context, rr *dns.NSEC3, name dnsname.Name) (bool, bool) {
	hash, ok := nsec3Hash(ctx, rr, name)
	labels := dnsname.New(rr.Hdr.Name).Labels()
	if !ok || hash == "" || len(labels) == 0 {
		return false, ok
	}
	span := dnssec23Record{key: strings.ToLower(labels[0]), nextKey: strings.ToLower(rr.NextDomain)}
	return span.covers(hash, strings.Compare), true
}

func filterRRSIGByType(rrs []dns.RR, typeCovered uint16) []*dns.RRSIG {
	var out []*dns.RRSIG
	for _, rr := range rrs {
		sig, ok := rr.(*dns.RRSIG)
		if !ok {
			continue
		}
		if sig.TypeCovered != typeCovered {
			continue
		}
		out = append(out, sig)
	}
	return out
}

func rrsetForName(rrs []dns.RR, owner string) []dns.RR {
	if len(rrs) == 0 {
		return nil
	}
	ownerName := dnsname.New(owner)
	var out []dns.RR
	for _, rr := range rrs {
		if rr == nil {
			continue
		}
		rrName := dnsname.New(rr.Header().Name)
		if strings.EqualFold(rrName.String(), ownerName.String()) {
			out = append(out, rr)
		}
	}
	return out
}

var dnskeyKeySize = dnssecutil.KeySize

func rrsigHasKeytag(rrs []*dns.RRSIG, keytag uint16) bool {
	for _, sig := range rrs {
		if sig == nil {
			continue
		}
		if sig.KeyTag == keytag {
			return true
		}
	}
	return false
}

func dnskeyHasKeytag(rrs []*dns.DNSKEY, keytag uint16) bool {
	for _, dnskey := range rrs {
		if dnskey == nil {
			continue
		}
		if keyTag(dnskey) == keytag {
			return true
		}
	}
	return false
}

func mapKeysSorted(values map[string]bool) []string {
	if len(values) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(values))
	return keys
}

func rrsetSignature(rrs []dns.RR) string {
	if len(rrs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(rrs))
	for _, rr := range rrs {
		if rr == nil {
			continue
		}
		parts = append(parts, rr.String())
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

func rrsetInconsistent(rrsets map[string][]dns.RR) bool {
	if len(rrsets) == 0 {
		return false
	}
	keys := slices.Sorted(maps.Keys(rrsets))

	first := true
	var signature string
	for _, key := range keys {
		current := rrsetSignature(rrsets[key])
		if first {
			signature = current
			first = false
			continue
		}
		if current != signature {
			return true
		}
	}
	return false
}

func appendLog(ctx context.Context, results *[]*logger.Entry, testcase string, tag string, args map[string]any) error {
	entry, err := util.LoggerFromContext(ctx).Add(tag, args, moduleName, testcase)
	if err != nil {
		return err
	}
	*results = append(*results, entry)
	return nil
}

func withNameserverArgs(server nameserver.Nameserver, args map[string]any) map[string]any {
	if args == nil {
		args = map[string]any{}
	}
	logargs.NormalizeQueryIdentity(args)
	logargs.SetNS(args, server.NameString(), server.AddressString())
	return args
}

func hasTag(entries []*logger.Entry, tag string) bool {
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if entry.Tag == tag {
			return true
		}
	}
	return false
}

func ipDisabledMessageWithLogger(ctx context.Context, buf *testlogger.Buffer, server nameserver.Nameserver, rrtypes ...string) (bool, error) {
	if server.Address.Is6() && !profile.FromContext(ctx).Net.IPv6 {
		for _, rrtype := range rrtypes {
			if _, err := buf.Add("IPV6_DISABLED", withNameserverArgs(server, map[string]any{
				"query_type": rrtype,
			})); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	if server.Address.Is4() && !profile.FromContext(ctx).Net.IPv4 {
		for _, rrtype := range rrtypes {
			if _, err := buf.Add("IPV4_DISABLED", withNameserverArgs(server, map[string]any{
				"query_type": rrtype,
			})); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	return false, nil
}

func nameserversByIP(servers []nameserver.Nameserver) [][]nameserver.Nameserver {
	if len(servers) == 0 {
		return nil
	}
	seen := map[string]int{}
	var grouped [][]nameserver.Nameserver
	for _, ns := range servers {
		ip := ns.Address.String()
		if idx, ok := seen[ip]; ok {
			grouped[idx] = append(grouped[idx], ns)
			continue
		}
		seen[ip] = len(grouped)
		grouped = append(grouped, []nameserver.Nameserver{ns})
	}
	return grouped
}

func nsStrings(servers []nameserver.Nameserver) []string {
	values := make([]string, 0, len(servers))
	for _, ns := range servers {
		values = append(values, ns.String())
	}
	return values
}

func uniqueSortedValues(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func setTypedAddressesFromValues(args map[string]any, values []string) {
	if args == nil || len(values) == 0 {
		return
	}
	addresses := uniqueSortedValues(values)
	if len(addresses) == 0 {
		return
	}
	args["addresses"] = append([]string(nil), addresses...)
}

func setTypedServersFromEndpoints(args map[string]any, values []logargs.Server) {
	if args == nil || len(values) == 0 {
		return
	}
	seen := map[string]bool{}
	servers := make([]logargs.Server, 0, len(values))
	for _, value := range values {
		name := strings.TrimSpace(value.NS)
		address := strings.TrimSpace(value.Address)
		if name == "" && address == "" {
			continue
		}
		key := strings.ToLower(name) + "|" + address
		if seen[key] {
			continue
		}
		seen[key] = true
		servers = append(servers, logargs.Server{NS: name, Address: address})
	}
	if typed, ok := logargs.Servers(servers)["servers"]; ok {
		args["servers"] = typed
	}
}

// Appends v unless dst already holds it.
func appendDistinct[T comparable](dst []T, v T) []T {
	if slices.Contains(dst, v) {
		return dst
	}
	return append(dst, v)
}

func setTypedServersFromNames(args map[string]any, values []string) {
	if args == nil || len(values) == 0 {
		return
	}
	raw, ok := logargs.ServersFromValues(values)["servers"]
	if !ok {
		return
	}
	servers, ok := raw.([]map[string]any)
	if !ok || len(servers) == 0 {
		return
	}
	args["servers"] = servers
}

func differenceStrings(left []string, right []string) []string {
	if len(left) == 0 {
		return nil
	}
	rightSet := map[string]bool{}
	for _, value := range right {
		rightSet[value] = true
	}
	out := []string{}
	for _, value := range left {
		if !rightSet[value] {
			out = append(out, value)
		}
	}
	return out
}

// dnssec01TagForDigest classifies a DS digest type by registry status and delegation recommendation.
func dnssec01TagForDigest(digest uint8) string {
	switch {
	case digest == 0:
		return "DS01_DS_ALGO_NOT_DS"
	case dnssecutil.DigestSigningProhibited(digest):
		return "DS01_DS_ALGO_DEPRECATED"
	case digest == 2:
		return "DS01_DS_ALGO_OK"
	case digest == 4:
		return "DS01_DS_ALGO_OK"
	case digest == 5:
		return "DS01_DS_ALGO_OK"
	case digest == 6:
		return "DS01_DS_ALGO_OK"
	case digest >= 7 && digest <= 127:
		return "DS01_DS_ALGO_UNASSIGNED"
	case digest >= 128 && digest <= 252:
		return "DS01_DS_ALGO_RESERVED"
	case digest == 253 || digest == 254:
		return "DS01_DS_ALGO_PRIVATE"
	case digest == 255:
		return "DS01_DS_ALGO_UNASSIGNED"
	default:
		return "DS01_DS_ALGO_UNASSIGNED"
	}
}

// dnssec01TagForKeyAlgorithm classifies the DS algorithm field with the same ranges as dnssec05TagForAlgorithm.
func dnssec01TagForKeyAlgorithm(algo uint8) string {
	return "DS01_KEY_ALGO_" + strings.TrimPrefix(dnssec05TagForAlgorithm(algo), "DS05_ALGO_")
}

// dnssec05TagForAlgorithm classifies a DNSKEY algorithm by registry status and signing recommendation.
func dnssec05TagForAlgorithm(algo uint8) string {
	switch {
	case dnssecutil.AlgorithmSigningProhibited(algo):
		return "DS05_ALGO_DEPRECATED"
	case dnssecutil.AlgorithmSigningNotRecommended(algo):
		return "DS05_ALGO_NOT_RECOMMENDED"
	case algo == 0:
		return "DS05_ALGO_NOT_ZONE_SIGN"
	case algo == 2:
		return "DS05_ALGO_NOT_ZONE_SIGN"
	case algo == 4:
		return "DS05_ALGO_RESERVED"
	case algo == 8:
		return "DS05_ALGO_OK"
	case algo == 9:
		return "DS05_ALGO_RESERVED"
	case algo == 11:
		return "DS05_ALGO_RESERVED"
	case algo == 13:
		return "DS05_ALGO_OK"
	case algo == 14:
		return "DS05_ALGO_OK"
	case algo == 15:
		return "DS05_ALGO_OK"
	case algo == 16:
		return "DS05_ALGO_OK"
	case algo == 17:
		return "DS05_ALGO_OK"
	case algo == 18:
		return "DS05_ALGO_OK"
	case algo == 19:
		return "DS05_ALGO_OK"
	case algo >= 20 && algo <= 22:
		return "DS05_ALGO_UNASSIGNED"
	case algo == 23:
		return "DS05_ALGO_OK"
	case algo >= 24 && algo <= 122:
		return "DS05_ALGO_UNASSIGNED"
	case algo >= 123 && algo <= 251:
		return "DS05_ALGO_RESERVED"
	case algo == 252:
		return "DS05_ALGO_NOT_ZONE_SIGN"
	case algo == 253 || algo == 254:
		return "DS05_ALGO_PRIVATE"
	case algo == 255:
		return "DS05_ALGO_RESERVED"
	default:
		return "DS05_ALGO_UNASSIGNED"
	}
}

func digestDescription(digest uint8) string {
	switch {
	case digest == 0:
		return "Reserved"
	case digest == 1:
		return "SHA-1"
	case digest == 2:
		return "SHA-256"
	case digest == 3:
		return "GOST R 34.11-94"
	case digest == 4:
		return "SHA-384"
	case digest == 5:
		return "GOST R 34.11-2012"
	case digest == 6:
		return "SM3"
	case digest >= 7 && digest <= 127:
		return "Unassigned"
	case digest >= 128 && digest <= 252:
		return "Reserved"
	case digest == 253 || digest == 254:
		return "Reserved for Private Use"
	case digest == 255:
		return "Unassigned"
	default:
		return "Unassigned"
	}
}

func defaultZoneQueryOne(ctx context.Context, z *zone.Zone, name string, rrtype string, opts *nameserver.QueryOptions) (packet.Packet, error) {
	if z == nil {
		return packet.Packet{}, errors.New("zone is nil")
	}
	return z.QueryAuthOrFirst(ctx, name, rrtype, opts)
}

func defaultZoneQueryAll(ctx context.Context, z *zone.Zone, name string, rrtype string, opts *nameserver.QueryOptions) ([]packet.Packet, error) {
	if z == nil {
		return nil, errors.New("zone is nil")
	}
	return z.QueryAll(ctx, name, rrtype, opts)
}

func defaultZoneParent(ctx context.Context, z *zone.Zone) (*zone.Zone, error) {
	if z == nil {
		return nil, errors.New("zone is nil")
	}
	return z.Parent(ctx)
}

func defaultParentApexNameservers(ctx context.Context, z *zone.Zone) ([]nameserver.Nameserver, error) {
	if z == nil {
		return nil, errors.New("zone is nil")
	}
	parent, err := z.Parent(ctx)
	if err != nil {
		return nil, err
	}
	return parent.NS(ctx)
}

func defaultHasFakeAddresses(z *zone.Zone) bool {
	if z == nil {
		return false
	}
	rec := z.Recursor()
	if rec == nil {
		return false
	}
	return rec.HasFakeAddresses(z.Name.String())
}

// dsContentKey identifies a DS record by its four comparable fields.
type dsContentKey struct {
	keyTag     uint16
	algorithm  uint8
	digestType uint8
	digest     string
}

func makeDSContentKey(ds *dns.DS) dsContentKey {
	return dsContentKey{keyTag: ds.KeyTag, algorithm: ds.Algorithm, digestType: ds.DigestType, digest: strings.ToLower(ds.Digest)}
}

// cdsContentMatchesDS returns true when the non-DELETE CDS set equals the parent DS set.
func cdsContentMatchesDS(cdsRecs []*dns.CDS, dsRecs []*dns.DS) bool {
	cdsSet := make(map[dsContentKey]bool, len(cdsRecs))
	for _, cds := range cdsRecs {
		cdsSet[makeDSContentKey(&cds.DS)] = true
	}
	dsSet := make(map[dsContentKey]bool, len(dsRecs))
	for _, ds := range dsRecs {
		dsSet[makeDSContentKey(ds)] = true
	}
	if len(cdsSet) != len(dsSet) {
		return false
	}
	for k := range cdsSet {
		if !dsSet[k] {
			return false
		}
	}
	return true
}

// cdnskeyContentMatchesDS returns true when each parent DS is covered by a CDNSKEY digest
// and each CDNSKEY contributes at least one matching DS entry. Each CDNSKEY's keytag must
// also be in the parent DS keytag set; without that check, two unrelated keys whose
// digests happen to collide could be reported as matching.
func cdnskeyContentMatchesDS(cdnskeyRecs []*dns.CDNSKEY, dsRecs []*dns.DS) bool {
	digestTypes := make(map[uint8]bool)
	dsKeytagSet := make(map[uint16]bool, len(dsRecs))
	dsSet := make(map[dsContentKey]bool, len(dsRecs))
	for _, ds := range dsRecs {
		dsKeytagSet[ds.KeyTag] = true
		// A digest we cannot recompute proves nothing, so it stays out of the
		// comparison rather than counting as a mismatch.
		if !dsDigestSupported(ds.DigestType) {
			continue
		}
		digestTypes[ds.DigestType] = true
		dsSet[makeDSContentKey(ds)] = true
	}
	for _, cdnskey := range cdnskeyRecs {
		if !dsKeytagSet[keyTag(&cdnskey.DNSKEY)] {
			return false
		}
	}
	if len(dsSet) == 0 {
		return true
	}
	for _, cdnskey := range cdnskeyRecs {
		contributed := false
		for dt := range digestTypes {
			computed := dnssecutil.ToDS(&cdnskey.DNSKEY, dt)
			if computed != nil && dsSet[makeDSContentKey(computed)] {
				contributed = true
				break
			}
		}
		if !contributed {
			return false
		}
	}
	cdnskeySet := make(map[dsContentKey]bool)
	for _, cdnskey := range cdnskeyRecs {
		for dt := range digestTypes {
			computed := dnssecutil.ToDS(&cdnskey.DNSKEY, dt)
			if computed != nil {
				cdnskeySet[makeDSContentKey(computed)] = true
			}
		}
	}
	for k := range dsSet {
		if !cdnskeySet[k] {
			return false
		}
	}
	return true
}

// keytags16FromCDS returns a sorted de-duplicated keytag slice from CDS records.
func keytags16FromCDS(recs []*dns.CDS) []uint16 {
	seen := make(map[uint16]bool, len(recs))
	for _, cds := range recs {
		seen[cds.KeyTag] = true
	}
	return sortedKeytags16(seen)
}

// keytags16FromDS returns a sorted de-duplicated keytag slice from DS records.
func keytags16FromDS(recs []*dns.DS) []uint16 {
	seen := make(map[uint16]bool, len(recs))
	for _, ds := range recs {
		seen[ds.KeyTag] = true
	}
	return sortedKeytags16(seen)
}

// keytags16FromCDNSKEY returns a sorted de-duplicated keytag slice from CDNSKEY records.
func keytags16FromCDNSKEY(recs []*dns.CDNSKEY) []uint16 {
	seen := make(map[uint16]bool, len(recs))
	for _, cdnskey := range recs {
		seen[keyTag(&cdnskey.DNSKEY)] = true
	}
	return sortedKeytags16(seen)
}

// sortedKeytags16 returns sorted keytag values from a boolean set.
func sortedKeytags16(set map[uint16]bool) []uint16 {
	tags := make([]uint16, 0, len(set))
	for t := range set {
		tags = append(tags, t)
	}
	slices.Sort(tags)
	return tags
}

// setDiff16 returns sorted elements present in a but absent from b.
func setDiff16(a, b map[uint16]bool) []uint16 {
	var diff []uint16
	for k := range a {
		if !b[k] {
			diff = append(diff, k)
		}
	}
	slices.Sort(diff)
	return diff
}

func containsDS(records []*dns.DS, candidate *dns.DS) bool {
	if candidate == nil {
		return false
	}
	for _, ds := range records {
		if ds == nil {
			continue
		}
		if ds.KeyTag == candidate.KeyTag &&
			ds.DigestType == candidate.DigestType &&
			ds.Algorithm == candidate.Algorithm &&
			strings.EqualFold(ds.Digest, candidate.Digest) {
			return true
		}
	}
	return false
}

var dsDigestSupported = dnssecutil.DigestSupported

// dsDigestMatchesDNSKEY reports whether key hashes to the digest in ds.
// A digest type this build cannot compute proves nothing, so it counts as a
// match rather than as a mismatch.
func dsDigestMatchesDNSKEY(ds *dns.DS, key *dns.DNSKEY) bool {
	if ds == nil || key == nil {
		return false
	}
	if !dsDigestSupported(ds.DigestType) {
		return true
	}
	computed := dnssecutil.ToDS(key, ds.DigestType)
	return computed == nil || strings.EqualFold(computed.Digest, ds.Digest)
}

// cdsDigestMUST: digest types designated MUST in the IANA "Implement for
// DNSSEC Delegation" column. RFC 9975 restricts CDS consistency checks to
// these. Today: SHA-256 and SHA-384.
func cdsDigestMUST(digest uint8) bool {
	switch digest {
	case 2, 4:
		return true
	}
	return false
}

// filterCDSDigestMUST drops CDS records with non-MUST digest types. The
// RFC 8078 delete signal (0/0/0) is preserved so mixed delete/update
// responses still trip inconsistency.
func filterCDSDigestMUST(rrs []dns.RR) []dns.RR {
	if len(rrs) == 0 {
		return rrs
	}
	out := make([]dns.RR, 0, len(rrs))
	for _, rr := range rrs {
		cds, ok := rr.(*dns.CDS)
		if !ok {
			continue
		}
		if cds.Algorithm == 0 && cds.DigestType == 0 && cds.KeyTag == 0 {
			out = append(out, rr)
			continue
		}
		if cdsDigestMUST(cds.DigestType) {
			out = append(out, rr)
		}
	}
	return out
}

// apexDNSKEYs returns the answer-section DNSKEY records owned by apex.
func apexDNSKEYs(resp packet.Packet, apex dnsname.Name) []*dns.DNSKEY {
	var keys []*dns.DNSKEY
	for _, rr := range resp.GetRecordsForName("DNSKEY", apex, "answer") {
		if key, ok := rr.(*dns.DNSKEY); ok {
			keys = append(keys, key)
		}
	}
	return keys
}

func dnskeyRRset(keys []*dns.DNSKEY) []dns.RR {
	rrs := make([]dns.RR, 0, len(keys))
	for _, key := range keys {
		if key == nil {
			continue
		}
		rrs = append(rrs, key)
	}
	return rrs
}

func nameserversFromNSItems(ctx context.Context, z *zone.Zone, items []nsdiscovery.NSItem) []nameserver.Nameserver {
	if z == nil {
		return nil
	}
	rec := z.Recursor()
	if rec == nil {
		return nil
	}

	seen := map[string]nameserver.Nameserver{}
	for _, item := range items {
		if !item.HasAddress {
			continue
		}
		ns, err := nameserver.NewWithContext(ctx, item.Name.String(), item.Address.String(), rec.Client())
		if err != nil {
			continue
		}
		seen[strings.ToLower(ns.String())] = ns
	}

	keys := slices.Sorted(maps.Keys(seen))

	out := make([]nameserver.Nameserver, 0, len(keys))
	for _, key := range keys {
		out = append(out, seen[key])
	}
	return out
}

func equalStringSets(left []string, right []string) bool {
	leftSet := map[string]bool{}
	for _, value := range left {
		leftSet[value] = true
	}
	rightSet := map[string]bool{}
	for _, value := range right {
		rightSet[value] = true
	}
	if len(leftSet) != len(rightSet) {
		return false
	}
	for value := range leftSet {
		if !rightSet[value] {
			return false
		}
	}
	return true
}

// packetTime returns the pinned run time, else the receive time of pkt, else the wall clock.
func packetTime(ctx context.Context, pkt packet.Packet) time.Time {
	if now, ok := util.PinnedNow(ctx); ok {
		return now
	}
	if pkt.Timestamp.IsZero() {
		return time.Now().UTC()
	}
	return pkt.Timestamp.UTC()
}

func rrsigTypeString(typeCovered uint16) string {
	if name, ok := dns.TypeToString[typeCovered]; ok && name != "" {
		return name
	}
	return strconv.Itoa(int(typeCovered))
}

// Aliases to the shared dnssecutil primitives; behavior is identical.
var (
	dnssecAlgorithmSupported = dnssecutil.AlgorithmSupported
	verifyCandidates         = dnssecutil.VerifyCandidates
	keyTag                   = dnssecutil.KeyTag
	checkDNSKEY              = badkeys.CheckDNSKEY
)

// Bound names in LIMIT_REACHED.
const (
	boundNSEC3Iterations = "nsec3_iterations"
	boundKeysPerTag      = "keys_per_tag"
	boundRRSIGsPerRRset  = "rrsigs_per_rrset"
	boundKeysPerAnswer   = "keys_per_answer"
)

// maxKeysPerAnswer is the DNSKEYs of one answer that DNSSEC19 checks.
const maxKeysPerAnswer = 16

// Values of the reason arg on a signature that does not verify.
const (
	reasonLabels    = "labels"
	reasonSignature = "signature"
)

// sigFailReason returns the reason arg for the errors of a signature that does not verify.
func sigFailReason(errs ...error) string {
	if slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, dnssecutil.ErrLabels) }) {
		return reasonLabels
	}
	return reasonSignature
}

// keytagReason keys a signature that does not verify.
type keytagReason struct {
	keytag uint16
	reason string
}

// hasKeytag reports whether m holds keytag under any reason.
func hasKeytag(m map[keytagReason]bool, keytag uint16) bool {
	return m[keytagReason{keytag, reasonLabels}] || m[keytagReason{keytag, reasonSignature}]
}

// sortedKeytagReasons returns the keys of m by key tag, then reason.
func sortedKeytagReasons[V any](m map[keytagReason]V) []keytagReason {
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b keytagReason) int {
		return cmp.Or(cmp.Compare(a.keytag, b.keytag), cmp.Compare(a.reason, b.reason))
	})
	return keys
}

// runScope is the per-run state of one testcase: the NSEC3 memo and the limits logged.
type runScope struct {
	testcase string
	domain   string
	hashes   dnssecutil.NSEC3Hashes
	mu       sync.Mutex
	logged   map[string]bool
}

type runScopeKey struct{}

// withRunScope starts the per-run state of testcase on domain.
func withRunScope(ctx context.Context, testcase string, domain dnsname.Name) context.Context {
	return context.WithValue(ctx, runScopeKey{}, &runScope{testcase: testcase, domain: domain.String(), logged: map[string]bool{}})
}

func scopeOf(ctx context.Context) *runScope {
	scope, _ := ctx.Value(runScopeKey{}).(*runScope)
	return scope
}

// limitReached logs LIMIT_REACHED once per bound and testcase run.
func limitReached(ctx context.Context, bound string, limit int, count int) {
	scope := scopeOf(ctx)
	if scope == nil {
		return
	}
	scope.mu.Lock()
	seen := scope.logged[bound]
	scope.logged[bound] = true
	scope.mu.Unlock()
	if seen {
		return
	}
	args := map[string]any{"bound": bound, "limit": limit, "count": count, "domain": scope.domain}
	_, _ = util.LoggerFromContext(ctx).Add("LIMIT_REACHED", args, logger.ModuleName, scope.testcase)
}

// candidateKeys returns the keys tried for sig and how many carry its tag, logging a cut.
func candidateKeys(ctx context.Context, sig *dns.RRSIG, keys []*dns.DNSKEY) ([]*dns.DNSKEY, int) {
	candidates, matched := dnssecutil.CandidateKeys(sig, keys)
	if matched > len(candidates) {
		limitReached(ctx, boundKeysPerTag, dnssecutil.MaxKeysPerTag, matched)
	}
	return candidates, matched
}

// capRRSIGs keeps the RRSIGs considered over one RRset, logging a cut.
func capRRSIGs[T any](ctx context.Context, sigs []T) []T {
	if len(sigs) <= dnssecutil.MaxRRSIGsPerRRset {
		return sigs
	}
	limitReached(ctx, boundRRSIGsPerRRset, dnssecutil.MaxRRSIGsPerRRset, len(sigs))
	return sigs[:dnssecutil.MaxRRSIGsPerRRset]
}

// nsec3Hash returns the hash of name under the parameters of rr; false past the iteration bound, which it logs.
func nsec3Hash(ctx context.Context, rr *dns.NSEC3, name dnsname.Name) (string, bool) {
	var hashes *dnssecutil.NSEC3Hashes
	if scope := scopeOf(ctx); scope != nil {
		hashes = &scope.hashes
	}
	hash, ok := hashes.Hash(name.FQDN(), rr.Salt, rr.Iterations)
	if !ok {
		limitReached(ctx, boundNSEC3Iterations, dnssecutil.NSEC3MaxIterations, int(rr.Iterations))
	}
	return hash, ok
}

// nsec3Matching returns the record owned by the hash of name, or nil; false past the iteration bound.
func nsec3Matching(ctx context.Context, records []*dns.NSEC3, name dnsname.Name) (*dns.NSEC3, bool) {
	for _, rr := range records {
		hash, ok := nsec3Hash(ctx, rr, name)
		if !ok {
			return nil, false
		}
		if labels := dnsname.New(rr.Hdr.Name).Labels(); hash != "" && len(labels) > 0 && strings.EqualFold(hash, labels[0]) {
			return rr, true
		}
	}
	return nil, true
}

// nsec3Records returns the NSEC3 records in section of resp.
func nsec3Records(resp packet.Packet, section string) []*dns.NSEC3 {
	var out []*dns.NSEC3
	for _, rr := range resp.GetRecords("NSEC3", section) {
		if nsec3, ok := rr.(*dns.NSEC3); ok {
			out = append(out, nsec3)
		}
	}
	return out
}

// DNSSEC20 runs the DNSSEC20 test case.
// It verifies that the NSEC/NSEC3 type bitmap at the zone apex accurately
// reflects the RR types actually present, detecting the "subset bitmap"
// problem that enables cache poisoning via RFC 8198.
func DNSSEC20(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC20"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	typeDNSKEY := "DNSKEY"
	typeNSEC := "NSEC"
	typeNSEC3PARAM := "NSEC3PARAM"
	probeTypes := []string{"A", "AAAA", "MX", "TXT"}

	// Aggregate per-type mismatch servers (NSEC vs NSEC3).
	nsecMismatchServers := map[string][]string{}
	nsec3MismatchServers := map[string][]string{}
	var bitmapOK []string
	var noDNSSEC []string
	var noBitmap []string

	delItems, err := delegationNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	zoneItems, err := zoneNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	nss := nameserversFromNSItems(ctx, z, append(delItems, zoneItems...))
	groups := nameserversByIP(nss)

	if len(groups) > 0 {
		type nsOutcome struct {
			groupList    []string
			ignored      bool
			noDNSSEC     bool
			noBitmap     bool
			isNSEC3      bool
			missingTypes []string // probed types present in zone but missing from bitmap
		}

		outcomes := make([]nsOutcome, len(groups))
		tasks := make([]runner.Task, len(groups))
		for i, group := range groups {
			tasks[i] = func(ctx context.Context, log *logger.Logger) error {
				if len(group) == 0 {
					return nil
				}
				buf := testlogger.Wrap(log, moduleName, testcase)
				ns := group[0]
				outcome := nsOutcome{
					groupList: nsStrings(group),
				}

				if disabled, err := ipDisabledMessageWithLogger(ctx, buf, ns, typeDNSKEY); err != nil {
					return err
				} else if disabled {
					outcome.ignored = true
					outcomes[i] = outcome
					return nil
				}

				dnssecOn := true
				dnskeyResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), typeDNSKEY, &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if dnskeyResp.Msg == nil || dnskeyResp.Rcode() != "NOERROR" || !dnskeyResp.AA() {
					outcome.noDNSSEC = true
					outcomes[i] = outcome
					return nil
				}
				dnskeyRRs := dnskeyResp.GetRecordsForName(typeDNSKEY, z.Name, "answer")
				if len(dnskeyRRs) == 0 {
					outcome.noDNSSEC = true
					outcomes[i] = outcome
					return nil
				}

				// Try to obtain the apex type bitmap from NSEC or NSEC3.
				var typeMap map[string]bool
				var isNSEC3 bool
				var nsec3Unusable bool

				nsecResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), typeNSEC, &nameserver.QueryOptions{DNSSEC: &dnssecOn})
				if nsecResp.Msg != nil && nsecResp.Rcode() == "NOERROR" && nsecResp.AA() {
					// NSEC zone: apex NSEC in answer section.
					nsecRRs := nsecResp.GetRecords(typeNSEC, "answer")
					for _, rr := range nsecRRs {
						nsec, ok := rr.(*dns.NSEC)
						if !ok || !rrOwnerMatchesZone(rr, z.Name) {
							continue
						}
						// A parent-side delegation NSEC carries the parent's signer name.
						if signedByOtherZone(nsecResp, nsec.Hdr.Name, dns.TypeNSEC, "answer", z.Name) {
							continue
						}
						typeMap = typeMapFromBitmap(nsec.TypeBitMap)
						break
					}
					// NSEC3 zone: NSEC3 in authority section (NODATA response).
					if typeMap == nil {
						var zoneNSEC3 []*dns.NSEC3
						for _, nsec3 := range nsec3Records(nsecResp, "authority") {
							if !signedByOtherZone(nsecResp, nsec3.Hdr.Name, dns.TypeNSEC3, "authority", z.Name) {
								zoneNSEC3 = append(zoneNSEC3, nsec3)
							}
						}
						records, usable := dnssecutil.NSEC3Usable(zoneNSEC3)
						var apex *dns.NSEC3
						if usable {
							apex, usable = nsec3Matching(ctx, records, z.Name)
						}
						if apex != nil {
							typeMap = typeMapFromBitmap(apex.TypeBitMap)
							isNSEC3 = true
						}
						nsec3Unusable = !usable
					}
				}

				// If we still don't have a bitmap, try NSEC3PARAM query; it carries no NSEC3.
				if typeMap == nil && !nsec3Unusable {
					nsec3paramResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), typeNSEC3PARAM, &nameserver.QueryOptions{DNSSEC: &dnssecOn})
					if nsec3paramResp.Msg != nil && nsec3paramResp.Rcode() == "NOERROR" && nsec3paramResp.AA() {
						// NSEC zone: NSEC in authority section (NODATA response).
						nsecRRs := nsec3paramResp.GetRecords(typeNSEC, "authority")
						for _, rr := range nsecRRs {
							nsec, ok := rr.(*dns.NSEC)
							if !ok || !rrOwnerMatchesZone(rr, z.Name) {
								continue
							}
							if signedByOtherZone(nsec3paramResp, nsec.Hdr.Name, dns.TypeNSEC, "authority", z.Name) {
								continue
							}
							typeMap = typeMapFromBitmap(nsec.TypeBitMap)
							break
						}
					}
				}

				if typeMap == nil {
					outcome.noBitmap = true
					outcomes[i] = outcome
					return nil
				}
				outcome.isNSEC3 = isNSEC3

				// Probe common types and check presence in bitmap.
				for _, probeType := range probeTypes {
					resp, _ := ns.QueryWithOptions(ctx, z.Name.String(), probeType, &nameserver.QueryOptions{DNSSEC: &dnssecOn})
					if resp.Msg == nil || resp.Rcode() != "NOERROR" || !resp.AA() {
						continue
					}
					matchingRRs := resp.GetRecordsForName(probeType, z.Name, "answer")
					if len(matchingRRs) == 0 {
						continue
					}
					// Type exists at apex - check if bitmap includes it.
					if !typeMap[probeType] {
						outcome.missingTypes = append(outcome.missingTypes, probeType)
					}
				}

				outcomes[i] = outcome
				return nil
			}
		}

		entries, err := runner.Run(ctx, tasks, runner.Options{
			Parallel:      profile.FromContext(ctx).Resolver.Defaults.Parallel,
			CancelOnError: false,
		})
		results = append(results, entries...)
		if err != nil {
			return results, err
		}

		for _, outcome := range outcomes {
			if outcome.ignored {
				continue
			}
			if outcome.noDNSSEC {
				noDNSSEC = append(noDNSSEC, outcome.groupList...)
				continue
			}
			if outcome.noBitmap {
				noBitmap = append(noBitmap, outcome.groupList...)
				continue
			}

			if len(outcome.missingTypes) == 0 {
				bitmapOK = append(bitmapOK, outcome.groupList...)
			} else {
				for _, rrtype := range outcome.missingTypes {
					if outcome.isNSEC3 {
						nsec3MismatchServers[rrtype] = append(nsec3MismatchServers[rrtype], outcome.groupList...)
					} else {
						nsecMismatchServers[rrtype] = append(nsecMismatchServers[rrtype], outcome.groupList...)
					}
				}
			}
		}
	}

	// Emit mismatch tags per type.
	mismatchTypes := slices.Sorted(maps.Keys(nsecMismatchServers))
	for _, rrtype := range mismatchTypes {
		args := map[string]any{"query_type": rrtype}
		setTypedServersFromNames(args, nsecMismatchServers[rrtype])
		if err := appendLog(ctx, &results, testcase, "DS20_NSEC_BITMAP_MISMATCHES_RRTYPE", args); err != nil {
			return results, err
		}
	}

	nsec3MismatchTypes := slices.Sorted(maps.Keys(nsec3MismatchServers))
	for _, rrtype := range nsec3MismatchTypes {
		args := map[string]any{"query_type": rrtype}
		setTypedServersFromNames(args, nsec3MismatchServers[rrtype])
		if err := appendLog(ctx, &results, testcase, "DS20_NSEC3_BITMAP_MISMATCHES_RRTYPE", args); err != nil {
			return results, err
		}
	}

	if len(nsecMismatchServers) == 0 && len(nsec3MismatchServers) == 0 && len(bitmapOK) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, bitmapOK)
		if err := appendLog(ctx, &results, testcase, "DS20_BITMAP_OK", args); err != nil {
			return results, err
		}
	}

	if len(noBitmap) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, noBitmap)
		if err := appendLog(ctx, &results, testcase, "DS20_NO_BITMAP", args); err != nil {
			return results, err
		}
	}

	if len(bitmapOK) == 0 && len(nsecMismatchServers) == 0 && len(nsec3MismatchServers) == 0 && len(noBitmap) == 0 && len(noDNSSEC) > 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, noDNSSEC)
		if err := appendLog(ctx, &results, testcase, "DS20_NO_DNSSEC", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	return results, nil
}

// DNSSEC21 runs the DNSSEC21 test case.
func DNSSEC21(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC21"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	emitNoParent := func() error {
		if err := appendLog(ctx, &results, testcase, "DS21_NO_PARENT_ZONE", map[string]any{}); err != nil {
			return err
		}
		return appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase})
	}

	if z == nil {
		if err := emitNoParent(); err != nil {
			return results, err
		}
		return results, nil
	}

	parent, err := zoneParent(ctx, z)
	if err != nil || parent == nil || parent == z || parent.Name.String() == z.Name.String() {
		if err := emitNoParent(); err != nil {
			return results, err
		}
		return results, nil
	}

	parentNS, err := parentNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	if len(parentNS) == 0 {
		return results, appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase})
	}

	type ds21Outcome struct {
		ip                     string
		ignored                bool
		noDS                   bool
		noDSRRSIG              bool
		parentDNSKEYMissing    bool
		hadRRSIG               bool
		verifiedKeytags        []uint16
		rrsigNotValidByDNSKEY  map[keytagReason]bool
		rrsigExpired           map[uint16]bool
		rrsigNotYetValid       map[uint16]bool
		noDNSKEYForRRSIG       map[uint16]bool
		algoNotSupported       map[uint16]map[uint8]bool
		rsaExponentUnsupported bool
	}

	parentApex := parent.Name.String()

	nsByIP := nameserversByIP(parentNS)
	outcomes := make([]ds21Outcome, len(nsByIP))
	tasks := make([]runner.Task, len(nsByIP))
	for i, group := range nsByIP {
		tasks[i] = func(ctx context.Context, log *logger.Logger) error {
			if len(group) == 0 {
				return nil
			}
			buf := testlogger.Wrap(log, moduleName, testcase)
			ns := group[0]
			outcome := ds21Outcome{
				ip:                    ns.Address.String(),
				rrsigNotValidByDNSKEY: map[keytagReason]bool{},
				rrsigExpired:          map[uint16]bool{},
				rrsigNotYetValid:      map[uint16]bool{},
				noDNSKEYForRRSIG:      map[uint16]bool{},
				algoNotSupported:      map[uint16]map[uint8]bool{},
			}

			if disabled, derr := ipDisabledMessageWithLogger(ctx, buf, ns, "DS", "DNSKEY"); derr != nil {
				return derr
			} else if disabled {
				outcome.ignored = true
				outcomes[i] = outcome
				return nil
			}

			dnssecOn := true
			useVC := false
			dsResp, _ := ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
			if dsResp.TC() {
				useVC = true
				dsResp, _ = ns.QueryWithOptions(ctx, z.Name.String(), "DS", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
			}
			if dsResp.Msg == nil || dsResp.Rcode() != "NOERROR" || !dsResp.AA() {
				outcomes[i] = outcome
				return nil
			}

			dsRRs := dsResp.GetRecordsForName("DS", z.Name, "answer")
			if len(dsRRs) == 0 {
				outcome.noDS = true
				outcomes[i] = outcome
				return nil
			}

			var rrsigCoverDS []*dns.RRSIG
			for _, rr := range dsResp.GetRecords("RRSIG", "answer") {
				sig, ok := rr.(*dns.RRSIG)
				if !ok || sig.TypeCovered != dns.TypeDS {
					continue
				}
				signer := strings.ToLower(strings.TrimSuffix(sig.SignerName, "."))
				expectedSigner := strings.ToLower(strings.TrimSuffix(parentApex, "."))
				if expectedSigner != "" && signer != expectedSigner {
					continue
				}
				rrsigCoverDS = append(rrsigCoverDS, sig)
			}

			if len(rrsigCoverDS) == 0 {
				outcome.noDSRRSIG = true
				outcomes[i] = outcome
				return nil
			}
			outcome.hadRRSIG = true

			useVC = false
			dnskeyResp, _ := ns.QueryWithOptions(ctx, parentApex, "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
			if dnskeyResp.TC() {
				useVC = true
				dnskeyResp, _ = ns.QueryWithOptions(ctx, parentApex, "DNSKEY", &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
			}
			if dnskeyResp.Msg == nil || dnskeyResp.Rcode() != "NOERROR" || !dnskeyResp.AA() {
				outcome.parentDNSKEYMissing = true
				outcomes[i] = outcome
				return nil
			}

			dnskeyRRs := dnskeyResp.GetRecordsForName("DNSKEY", parent.Name, "answer")
			var parentKeys []*dns.DNSKEY
			for _, rr := range dnskeyRRs {
				if k, ok := rr.(*dns.DNSKEY); ok {
					parentKeys = append(parentKeys, k)
				}
			}
			if len(parentKeys) == 0 {
				outcome.parentDNSKEYMissing = true
				outcomes[i] = outcome
				return nil
			}

			testTime := packetTime(ctx, dsResp)
			dsRRset := append([]dns.RR{}, dsRRs...)

			for _, sig := range capRRSIGs(ctx, rrsigCoverDS) {
				if int64(sig.Inception) > testTime.Unix() {
					outcome.rrsigNotYetValid[sig.KeyTag] = true
					continue
				}
				if int64(sig.Expiration) < testTime.Unix() {
					outcome.rrsigExpired[sig.KeyTag] = true
					continue
				}
				if !dnssecAlgorithmSupported(sig.Algorithm) {
					if outcome.algoNotSupported[sig.KeyTag] == nil {
						outcome.algoNotSupported[sig.KeyTag] = map[uint8]bool{}
					}
					outcome.algoNotSupported[sig.KeyTag][sig.Algorithm] = true
					continue
				}

				matchingKeys, _ := candidateKeys(ctx, sig, parentKeys)
				if len(matchingKeys) == 0 {
					outcome.noDNSKEYForRRSIG[sig.KeyTag] = true
					continue
				}

				key, errs := verifyCandidates(sig, dsRRset, matchingKeys, testTime)
				algoUnsupported := slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, dns.ErrAlg) })
				rsaUnsupported := slices.ContainsFunc(errs, func(err error) bool { return errors.Is(err, dnssecutil.ErrRSAExponentUnsupported) })
				if key != nil {
					outcome.verifiedKeytags = append(outcome.verifiedKeytags, sig.KeyTag)
					continue
				}
				if algoUnsupported {
					if outcome.algoNotSupported[sig.KeyTag] == nil {
						outcome.algoNotSupported[sig.KeyTag] = map[uint8]bool{}
					}
					outcome.algoNotSupported[sig.KeyTag][sig.Algorithm] = true
					continue
				}
				if rsaUnsupported {
					// RSA exponent we cannot verify locally: indeterminate, not a failure.
					outcome.rsaExponentUnsupported = true
					continue
				}
				outcome.rrsigNotValidByDNSKEY[keytagReason{sig.KeyTag, sigFailReason(errs...)}] = true
			}

			outcomes[i] = outcome
			return nil
		}
	}

	parallelism := profile.FromContext(ctx).Resolver.Defaults.Parallel
	entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: parallelism, CancelOnError: false})
	if err != nil {
		return results, err
	}
	results = append(results, entries...)

	verifiedIPs := []string{}
	notVerifiableIPs := []string{}
	noDSRRSIGIPs := []string{}
	parentDNSKEYMissingIPs := []string{}
	perKeytagInvalid := map[keytagReason][]string{}
	perKeytagExpired := map[uint16][]string{}
	perKeytagNotYet := map[uint16][]string{}
	perKeytagNoKey := map[uint16][]string{}
	perKeytagAlgo := map[uint16]map[uint8][]string{}

	for _, oc := range outcomes {
		if oc.ignored || oc.ip == "" {
			continue
		}
		if oc.noDS {
			continue
		}
		if oc.parentDNSKEYMissing {
			parentDNSKEYMissingIPs = append(parentDNSKEYMissingIPs, oc.ip)
			continue
		}
		if oc.noDSRRSIG {
			noDSRRSIGIPs = append(noDSRRSIGIPs, oc.ip)
			continue
		}
		if len(oc.verifiedKeytags) > 0 {
			verifiedIPs = append(verifiedIPs, oc.ip)
		} else if oc.hadRRSIG {
			// An outcome whose only unverifiable signature used an unsupported RSA
			// exponent is indeterminate, not a hard "not verifiable" result.
			onlyRSAUnsupported := oc.rsaExponentUnsupported &&
				len(oc.rrsigNotValidByDNSKEY) == 0 &&
				len(oc.rrsigExpired) == 0 &&
				len(oc.rrsigNotYetValid) == 0 &&
				len(oc.noDNSKEYForRRSIG) == 0 &&
				len(oc.algoNotSupported) == 0
			if !onlyRSAUnsupported {
				notVerifiableIPs = append(notVerifiableIPs, oc.ip)
			}
		}
		for kr := range oc.rrsigNotValidByDNSKEY {
			perKeytagInvalid[kr] = append(perKeytagInvalid[kr], oc.ip)
		}
		for kt := range oc.rrsigExpired {
			perKeytagExpired[kt] = append(perKeytagExpired[kt], oc.ip)
		}
		for kt := range oc.rrsigNotYetValid {
			perKeytagNotYet[kt] = append(perKeytagNotYet[kt], oc.ip)
		}
		for kt := range oc.noDNSKEYForRRSIG {
			perKeytagNoKey[kt] = append(perKeytagNoKey[kt], oc.ip)
		}
		for kt, algos := range oc.algoNotSupported {
			if perKeytagAlgo[kt] == nil {
				perKeytagAlgo[kt] = map[uint8][]string{}
			}
			for algo := range algos {
				perKeytagAlgo[kt][algo] = append(perKeytagAlgo[kt][algo], oc.ip)
			}
		}
	}

	emitKeytagFinding := func(tag string, perKeytag map[uint16][]string) error {
		keys := make([]uint16, 0, len(perKeytag))
		for kt := range perKeytag {
			keys = append(keys, kt)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for _, kt := range keys {
			args := map[string]any{"keytag": kt}
			setTypedAddressesFromValues(args, perKeytag[kt])
			if aerr := appendLog(ctx, &results, testcase, tag, args); aerr != nil {
				return aerr
			}
		}
		return nil
	}

	for _, kr := range sortedKeytagReasons(perKeytagInvalid) {
		args := map[string]any{"keytag": kr.keytag, "reason": kr.reason}
		setTypedAddressesFromValues(args, perKeytagInvalid[kr])
		if err := appendLog(ctx, &results, testcase, "DS21_DS_RRSIG_NOT_VALID_BY_DNSKEY", args); err != nil {
			return results, err
		}
	}
	if err := emitKeytagFinding("DS21_DS_RRSIG_EXPIRED", perKeytagExpired); err != nil {
		return results, err
	}
	if err := emitKeytagFinding("DS21_DS_RRSIG_NOT_YET_VALID", perKeytagNotYet); err != nil {
		return results, err
	}
	if err := emitKeytagFinding("DS21_NO_DNSKEY_FOR_DS_RRSIG", perKeytagNoKey); err != nil {
		return results, err
	}

	algoKeys := make([]uint16, 0, len(perKeytagAlgo))
	for kt := range perKeytagAlgo {
		algoKeys = append(algoKeys, kt)
	}
	sort.Slice(algoKeys, func(i, j int) bool { return algoKeys[i] < algoKeys[j] })
	for _, kt := range algoKeys {
		algoNums := make([]uint8, 0, len(perKeytagAlgo[kt]))
		for a := range perKeytagAlgo[kt] {
			algoNums = append(algoNums, a)
		}
		sort.Slice(algoNums, func(i, j int) bool { return algoNums[i] < algoNums[j] })
		for _, a := range algoNums {
			prop := algoPropertyFor(a)
			args := map[string]any{
				"keytag":     kt,
				"algo_num":   a,
				"algo_mnemo": prop.mnemonic,
			}
			setTypedAddressesFromValues(args, perKeytagAlgo[kt][a])
			if err := appendLog(ctx, &results, testcase, "DS21_ALGO_NOT_SUPPORTED", args); err != nil {
				return results, err
			}
		}
	}

	if len(noDSRRSIGIPs) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, noDSRRSIGIPs)
		if err := appendLog(ctx, &results, testcase, "DS21_NO_DS_RRSIG", args); err != nil {
			return results, err
		}
	}
	if len(parentDNSKEYMissingIPs) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, parentDNSKEYMissingIPs)
		if err := appendLog(ctx, &results, testcase, "DS21_PARENT_DNSKEY_MISSING", args); err != nil {
			return results, err
		}
	}
	if len(notVerifiableIPs) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, notVerifiableIPs)
		if err := appendLog(ctx, &results, testcase, "DS21_DS_RRSIG_NOT_VERIFIABLE", args); err != nil {
			return results, err
		}
	}
	if len(verifiedIPs) > 0 {
		args := map[string]any{}
		setTypedAddressesFromValues(args, verifiedIPs)
		if err := appendLog(ctx, &results, testcase, "DS21_DS_RRSIG_VERIFIED", args); err != nil {
			return results, err
		}
	}

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	return results, nil
}

// ds07Delegation is what the parent's signed denial says about the zone name.
type ds07Delegation int

const (
	// No NSEC or NSEC3 matches the name, so the parent states nothing.
	ds07Unproven ds07Delegation = iota
	// The bitmap carries the NS bit: an insecure delegation.
	ds07Delegated
	// The bitmap carries no NS bit: no delegation exists at the name.
	ds07Denied
)

// ds07Denial is the record that denies the delegation and the signatures over
// it, kept so the verdict can check that the parent really signed the denial.
type ds07Denial struct {
	rrset []dns.RR
	sigs  []*dns.RRSIG
	at    time.Time
}

// ds07ReadDenial reads the parent's statement about name off the NSEC or NSEC3
// matching it in a DS NODATA response. It adds no query.
func ds07ReadDenial(ctx context.Context, name dnsname.Name, resp packet.Packet) (ds07Delegation, ds07Denial) {
	for _, rr := range resp.GetRecords("NSEC", "authority") {
		nsec, ok := rr.(*dns.NSEC)
		if !ok || !rrOwnerMatchesZone(rr, name) {
			continue
		}
		return ds07DelegationFromBitmap(nsec.TypeBitMap), ds07DenialFor(ctx, resp, dns.TypeNSEC, rr)
	}
	records, ok := dnssecutil.NSEC3Usable(nsec3Records(resp, "authority"))
	if !ok {
		return ds07Unproven, ds07Denial{}
	}
	if nsec3, ok := nsec3Matching(ctx, records, name); ok && nsec3 != nil {
		return ds07DelegationFromBitmap(nsec3.TypeBitMap), ds07DenialFor(ctx, resp, dns.TypeNSEC3, nsec3)
	}
	return ds07Unproven, ds07Denial{}
}

// ds07DelegationFromBitmap maps a type bitmap onto the parent's statement. A
// bitmap carrying both NS and DS contradicts the NODATA it came with and is
// treated as no statement.
func ds07DelegationFromBitmap(types []uint16) ds07Delegation {
	typeMap := typeMapFromBitmap(types)
	if !typeMap["NS"] {
		return ds07Denied
	}
	if typeMap["DS"] {
		return ds07Unproven
	}
	return ds07Delegated
}

// ds07DenialFor collects the denial RRset of the given type and the signatures
// covering it. Owner names are compared case-insensitively: a server is free to
// vary the case it echoes, and 0x20 randomisation makes it do so.
func ds07DenialFor(ctx context.Context, resp packet.Packet, rrtype uint16, owner dns.RR) ds07Denial {
	ownerName := dnsname.New(owner.Header().Name)
	typeName := rrsigTypeString(rrtype)
	denial := ds07Denial{at: packetTime(ctx, resp)}
	for _, rr := range resp.GetRecords(typeName, "authority") {
		if rrOwnerMatchesZone(rr, ownerName) {
			denial.rrset = append(denial.rrset, rr)
		}
	}
	for _, rr := range resp.GetRecords("RRSIG", "authority") {
		sig, ok := rr.(*dns.RRSIG)
		if !ok || sig.TypeCovered != rrtype || !rrOwnerMatchesZone(rr, ownerName) {
			continue
		}
		denial.sigs = append(denial.sigs, sig)
	}
	return denial
}

// ds07ParentAnchors reports whether the parent zone is anchored by a DS at the
// grandparent and really signed the denial. It makes two queries and is called
// only once the free evidence already shows the parent denying the delegation.
// The walk is one level: a grandparent that is itself insecure is not detected.
func ds07ParentAnchors(ctx context.Context, z *zone.Zone, parentNS []nameserver.Nameserver, denials []ds07Denial) (string, bool) {
	if z == nil || len(parentNS) == 0 {
		return "", false
	}
	parent, err := zoneParent(ctx, z)
	if err != nil || parent == nil {
		return "", false
	}
	// The grandparent's servers hold the DS that anchors the parent. They are
	// the parent's own parent nameservers, resolved the same way the run
	// resolved this zone's.
	grandNS, err := parentNameservers(ctx, parent)
	if err != nil || len(grandNS) == 0 {
		return "", false
	}

	dsResp := ds07Answer(ctx, grandNS, parent.Name, "DS")
	dsRRs := dsResp.GetRecordsForName("DS", parent.Name, "answer")
	if len(dsRRs) == 0 {
		return "", false
	}
	keyResp := ds07Answer(ctx, parentNS, parent.Name, "DNSKEY")
	keyRRs := keyResp.GetRecordsForName("DNSKEY", parent.Name, "answer")
	if len(keyRRs) == 0 {
		return "", false
	}
	var keys []*dns.DNSKEY
	for _, rr := range keyRRs {
		if key, ok := rr.(*dns.DNSKEY); ok {
			keys = append(keys, key)
		}
	}

	// The DS anchors the DNSKEY RRset, not each signature in the zone: a key
	// the DS names must sign the DNSKEY RRset, and any key in that RRset may
	// then sign the denial.
	matched := dnssec22KeysMatchingDS(dsRRs, keys)
	if len(matched) == 0 {
		return "", false
	}
	keySigs := filterRRSIGByType(keyResp.GetRecordsForName("RRSIG", parent.Name, "answer"), dns.TypeDNSKEY)
	keyCheck := dnssec22VerifySigs(ctx, keySigs, matched, packetTime(ctx, keyResp), func(*dns.RRSIG) []dns.RR { return keyRRs })
	if !keyCheck.verified {
		return "", false
	}

	for _, denial := range denials {
		if len(denial.sigs) == 0 || len(denial.rrset) == 0 {
			continue
		}
		check := dnssec22VerifySigs(ctx, denial.sigs, keys, denial.at, func(*dns.RRSIG) []dns.RR { return denial.rrset })
		if check.verified {
			return parent.Name.String(), true
		}
	}
	return "", false
}

// ds07Answer queries rrtype at name with DNSSEC enabled and returns the first
// authoritative response carrying the RRset, or a zero packet.
func ds07Answer(ctx context.Context, servers []nameserver.Nameserver, name dnsname.Name, rrtype string) packet.Packet {
	for _, ns := range servers {
		resp := dnssec22Query(ctx, ns, name, rrtype)
		if resp.Msg == nil || !resp.AA() || resp.Rcode() != "NOERROR" {
			continue
		}
		if len(resp.GetRecordsForName(rrtype, name, "answer")) > 0 {
			return resp
		}
	}
	return packet.Packet{}
}

// dnssec22CutStatus is what one nameserver says about a name as a zone cut.
type dnssec22CutStatus int

const (
	dnssec22Indeterminate dnssec22CutStatus = iota
	dnssec22NotACut
	dnssec22InsecureCut
	dnssec22SecureCut
	dnssec22BrokenCut
	dnssec22SecureDelegation
)

// dnssec22Cut is one nameserver's view of a name as a zone cut. keys hold the
// DNSKEY RRset of a secure cut, ds the validated DS RRset of a secure
// delegation this nameserver refers for.
type dnssec22Cut struct {
	status dnssec22CutStatus
	keys   []*dns.DNSKEY
	ds     []dns.RR
}

// dnssec22SigCheck is the outcome of verifying the RRSIGs covering one RRset.
type dnssec22SigCheck struct {
	verified     bool
	expired      bool
	failed       bool
	unsupported  bool
	expiredTag   uint16
	failedTag    uint16
	failedReason string
}

// markExpired records the first expired signature.
func (c *dnssec22SigCheck) markExpired(keytag uint16) {
	if !c.expired {
		c.expiredTag = keytag
	}
	c.expired = true
}

// markFailed records the first signature that definitely does not verify.
func (c *dnssec22SigCheck) markFailed(keytag uint16, reason string) {
	if !c.failed {
		c.failedTag, c.failedReason = keytag, reason
	}
	c.failed = true
}

// dnssec22Finding is one classification of one name on one nameserver.
type dnssec22Finding struct {
	tag    string
	ns     string
	signer string
	zone   string
	keytag uint16
	reason string
}

// dnssec22Outcome is what one nameserver said about the whole name set.
// results keeps one entry per name reached, in name-set order.
type dnssec22Outcome struct {
	servers   []logargs.Server
	results   []dnssec22NameResult
	deferrals []dnssec22Deferral
}

// dnssec22Deferral is a secure delegation a nameserver referred names to, with
// the nameservers of the delegated zone taken from the referral's glue.
type dnssec22Deferral struct {
	cut  dnsname.Name
	ds   []dns.RR
	glue []nsdiscovery.NSItem
}

// dnssec22NameResult pairs one name with this nameserver's conclusion about it.
type dnssec22NameResult struct {
	name string
	dnssec22Result
}

// dnssec22ChainStatus maps a DS22 tag onto the status the chain document uses
// for the name. An unlisted tag is not a per-name verdict.
var dnssec22ChainStatus = map[string]string{
	"DS22_NS_ADDRESS_CHAIN_BROKEN":              dnssecchain.NSNameChainBroken,
	"DS22_NS_ADDRESS_INSECURE":                  dnssecchain.NSNameInsecure,
	"DS22_NS_ADDRESS_ORPHAN_ZONE":               dnssecchain.NSNameOrphan,
	"DS22_NS_ADDRESS_RRSIG_EXPIRED":             dnssecchain.NSNameRRSIGExpired,
	"DS22_NS_ADDRESS_RRSIG_NOT_VALID_BY_DNSKEY": dnssecchain.NSNameRRSIGInvalid,
	"DS22_NS_ADDRESS_UNSIGNED":                  dnssecchain.NSNameUnsigned,
}

// dnssec22Collect publishes one nameserver's per-name conclusions to the chain
// document collector, if a run installed one.
func dnssec22Collect(ctx context.Context, outcome dnssec22Outcome) {
	addresses := make([]string, 0, len(outcome.servers))
	for _, server := range outcome.servers {
		addresses = append(addresses, server.Address)
	}
	for _, result := range outcome.results {
		obs := dnssecchain.NSName{
			Name:    result.name,
			Status:  dnssecchain.NSNameIndeterminate,
			Signer:  result.signer,
			Servers: addresses,
		}
		switch {
		case result.finding != nil:
			obs.Status = dnssec22ChainStatus[result.finding.tag]
			obs.KeyTag = result.finding.keytag
			if result.finding.signer != "" {
				obs.Signer = result.finding.signer
			}
		case result.validated:
			obs.Status = dnssecchain.NSNameValidates
		}
		dnssecchain.CollectNSName(ctx, obs)
	}
}

// dnssec22ErrorTags are the DS22 tags that suppress the OK tag.
var dnssec22ErrorTags = map[string]bool{
	"DS22_NS_ADDRESS_CHAIN_BROKEN":              true,
	"DS22_NS_ADDRESS_ORPHAN_ZONE":               true,
	"DS22_NS_ADDRESS_RRSIG_EXPIRED":             true,
	"DS22_NS_ADDRESS_RRSIG_NOT_VALID_BY_DNSKEY": true,
	"DS22_NS_ADDRESS_UNSIGNED":                  true,
}

// dnssec22Walker holds the per-nameserver zone cut memo and referral set.
type dnssec22Walker struct {
	ns        nameserver.Nameserver
	zone      dnsname.Name
	zoneKeys  []*dns.DNSKEY
	cuts      map[string]dnssec22Cut
	refersFor []dnsname.Name
	glue      map[string][]nsdiscovery.NSItem
}

func newDNSSEC22Walker(ns nameserver.Nameserver, zoneName dnsname.Name, zoneKeys []*dns.DNSKEY) *dnssec22Walker {
	return &dnssec22Walker{
		ns:       ns,
		zone:     zoneName,
		zoneKeys: zoneKeys,
		cuts:     map[string]dnssec22Cut{},
		glue:     map[string][]nsdiscovery.NSItem{},
	}
}

// dnssec22Query asks name/rrtype with DO set, retrying over TCP on truncation.
func dnssec22Query(ctx context.Context, ns nameserver.Nameserver, name dnsname.Name, rrtype string) packet.Packet {
	dnssecOn := true
	useVC := false
	resp, _ := ns.QueryWithOptions(ctx, name.String(), rrtype, &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
	if resp.TC() {
		useVC = true
		resp, _ = ns.QueryWithOptions(ctx, name.String(), rrtype, &nameserver.QueryOptions{DNSSEC: &dnssecOn, UseVC: &useVC})
	}
	return resp
}

func (w *dnssec22Walker) query(ctx context.Context, name dnsname.Name, rrtype string) packet.Packet {
	return dnssec22Query(ctx, w.ns, name, rrtype)
}

// referred reports whether this nameserver already refused the subtree name lies in.
func (w *dnssec22Walker) referred(name dnsname.Name) bool {
	_, ok := w.referredFor(name)
	return ok
}

// referredFor returns the most specific cut this nameserver refused name under.
func (w *dnssec22Walker) referredFor(name dnsname.Name) (dnsname.Name, bool) {
	var best dnsname.Name
	found := false
	for _, cut := range w.refersFor {
		if !cut.IsInBailiwick(name) {
			continue
		}
		if !found || len(cut.Labels()) > len(best.Labels()) {
			best, found = cut, true
		}
	}
	return best, found
}

// noteReferral records the zone cuts a referral response delegated to and the
// glue it carried for them.
func (w *dnssec22Walker) noteReferral(resp packet.Packet) {
	seen := map[string]bool{}
	for _, rr := range resp.GetRecords("NS", "authority") {
		owner := dnsname.New(rr.Header().Name)
		if seen[owner.StringLower()] {
			continue
		}
		seen[owner.StringLower()] = true
		if !w.referred(owner) {
			w.refersFor = append(w.refersFor, owner)
		}
		w.noteGlue(resp, owner)
	}
}

// noteGlue keeps the addresses the referral carried for the nameservers of cut.
func (w *dnssec22Walker) noteGlue(resp packet.Packet, cut dnsname.Name) {
	targets := map[string]bool{}
	for _, rr := range resp.GetRecordsForName("NS", cut, "authority") {
		ns, ok := rr.(*dns.NS)
		if !ok {
			continue
		}
		targets[dnsname.New(ns.Ns).StringLower()] = true
	}
	if len(targets) == 0 {
		return
	}
	key := cut.StringLower()
	seen := map[string]bool{}
	for _, item := range w.glue[key] {
		seen[item.String()] = true
	}
	for _, rrtype := range []string{"A", "AAAA"} {
		for _, rr := range resp.GetRecords(rrtype, "additional") {
			owner := dnsname.New(rr.Header().Name)
			if !targets[owner.StringLower()] {
				continue
			}
			addr, ok := dnssec22GlueAddress(rr)
			if !ok {
				continue
			}
			item := nsdiscovery.NSItem{Name: owner, Address: addr, HasAddress: true}
			if seen[item.String()] {
				continue
			}
			seen[item.String()] = true
			w.glue[key] = append(w.glue[key], item)
		}
	}
}

// dnssec22GlueAddress reads the address out of an A or AAAA record.
func dnssec22GlueAddress(rr dns.RR) (netip.Addr, bool) {
	var addr netip.Addr
	switch record := rr.(type) {
	case *dns.A:
		addr = record.Addr
	case *dns.AAAA:
		addr = record.Addr
	default:
		return netip.Addr{}, false
	}
	if !addr.IsValid() {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// deferrals returns the secure delegations this nameserver referred names to.
func (w *dnssec22Walker) deferrals() []dnssec22Deferral {
	var out []dnssec22Deferral
	for _, cut := range w.refersFor {
		entry, ok := w.cuts[cut.StringLower()]
		if !ok || entry.status != dnssec22SecureDelegation {
			continue
		}
		out = append(out, dnssec22Deferral{cut: cut, ds: entry.ds, glue: w.glue[cut.StringLower()]})
	}
	return out
}

// cut returns the memoized zone cut status of name on this nameserver.
func (w *dnssec22Walker) cut(ctx context.Context, name dnsname.Name) dnssec22Cut {
	if name.Compare(w.zone) == 0 {
		return dnssec22Cut{status: dnssec22SecureCut, keys: w.zoneKeys}
	}
	key := name.StringLower()
	if cached, ok := w.cuts[key]; ok {
		return cached
	}
	result := w.probeCut(ctx, name, false)
	w.cuts[key] = result
	return result
}

// referredCut returns the memoized parent-side status of a cut this nameserver
// referred to. It never asks for the keys of the cut, which this nameserver
// does not serve.
func (w *dnssec22Walker) referredCut(ctx context.Context, name dnsname.Name) dnssec22Cut {
	key := name.StringLower()
	if cached, ok := w.cuts[key]; ok {
		return cached
	}
	result := w.probeCut(ctx, name, true)
	w.cuts[key] = result
	return result
}

// probeCut asks name DS and classifies the response. referred stops at the DS
// RRset, the whole statement a nameserver on the parent side can make.
func (w *dnssec22Walker) probeCut(ctx context.Context, name dnsname.Name, referred bool) dnssec22Cut {
	resp := w.query(ctx, name, "DS")
	if resp.Msg == nil || !resp.AA() {
		return dnssec22Cut{status: dnssec22Indeterminate}
	}
	switch resp.Rcode() {
	case "NXDOMAIN":
		return dnssec22Cut{status: dnssec22NotACut}
	case "NOERROR":
	default:
		return dnssec22Cut{status: dnssec22Indeterminate}
	}
	dsRRs := resp.GetRecordsForName("DS", name, "answer")
	if len(dsRRs) == 0 {
		return dnssec22Cut{status: w.cutFromDenial(ctx, name, resp)}
	}
	if referred {
		return w.dsStatus(ctx, name, resp, dsRRs)
	}
	return w.cutFromDS(ctx, name, resp, dsRRs)
}

// cutFromDenial reads the zone cut status off the NSEC or NSEC3 matching name.
func (w *dnssec22Walker) cutFromDenial(ctx context.Context, name dnsname.Name, resp packet.Packet) dnssec22CutStatus {
	for _, rr := range resp.GetRecords("NSEC", "authority") {
		nsec, ok := rr.(*dns.NSEC)
		if !ok || !rrOwnerMatchesZone(rr, name) {
			continue
		}
		return w.provenCut(ctx, name, resp, dnssec22CutFromBitmap(nsec.TypeBitMap), nsec)
	}
	records, ok := dnssecutil.NSEC3Usable(nsec3Records(resp, "authority"))
	if !ok {
		return dnssec22Indeterminate
	}
	match, ok := nsec3Matching(ctx, records, name)
	if !ok {
		return dnssec22Indeterminate
	}
	if match != nil {
		return w.provenCut(ctx, name, resp, dnssec22CutFromBitmap(match.TypeBitMap), match)
	}
	proof, ok := dnssec22OptOutProof(ctx, name, records)
	switch {
	case !ok:
		return dnssec22Indeterminate
	case proof != nil:
		return w.provenCut(ctx, name, resp, dnssec22InsecureCut, proof...)
	}
	// An unsigned enclosing zone proves nothing here; an ancestor decides.
	return dnssec22NotACut
}

// dnssec22OptOutProof returns the closest encloser NSEC3 and the Opt-Out NSEC3 covering the next closer name of name (RFC 5155 section 8.6), nil when none covers; false past the iteration bound.
func dnssec22OptOutProof(ctx context.Context, name dnsname.Name, records []*dns.NSEC3) ([]dns.RR, bool) {
	next := name
	for encloser, more := name.NextHigher(); more; encloser, more = encloser.NextHigher() {
		match, ok := nsec3Matching(ctx, records, encloser)
		if !ok {
			return nil, false
		}
		if match == nil {
			next = encloser
			continue
		}
		for _, rr := range records {
			if rr.Flags&nsec3FlagOptOut == 0 {
				continue
			}
			covers, ok := nsec3Covers(ctx, rr, next)
			if !ok {
				return nil, false
			}
			if covers {
				return []dns.RR{match, rr}, true
			}
		}
		return nil, true
	}
	return nil, true
}

// provenCut keeps an insecure status only when every denial record it rests on verifies (RFC 4035 section 5.4).
func (w *dnssec22Walker) provenCut(ctx context.Context, name dnsname.Name, resp packet.Packet, status dnssec22CutStatus, records ...dns.RR) dnssec22CutStatus {
	if status != dnssec22InsecureCut {
		return status
	}
	var keys []*dns.DNSKEY
	for _, rr := range records {
		owner, rrtype := dnsname.New(rr.Header().Name), dns.RRToType(rr)
		sigs := filterRRSIGByType(resp.GetRecordsForName("RRSIG", owner, "authority"), rrtype)
		if len(sigs) == 0 {
			return dnssec22BrokenCut
		}
		if keys == nil {
			signerKeys, keyStatus := w.signerKeys(ctx, name, dnsname.New(sigs[0].SignerName))
			if keyStatus != dnssec22SecureCut {
				return keyStatus
			}
			keys = signerKeys
		}
		check := dnssec22VerifySigs(ctx, sigs, keys, packetTime(ctx, resp), func(*dns.RRSIG) []dns.RR {
			return rrsetForName(resp.GetRecords(rrsigTypeString(rrtype), "authority"), owner.String())
		})
		if checked := dnssec22CutFromCheck(check); checked != dnssec22SecureCut {
			return checked
		}
	}
	return dnssec22InsecureCut
}

// signerKeys returns the DNSKEY RRset of signer, which must be a proper ancestor of name at or below the apex.
func (w *dnssec22Walker) signerKeys(ctx context.Context, name dnsname.Name, signer dnsname.Name) ([]*dns.DNSKEY, dnssec22CutStatus) {
	if signer.Compare(name) == 0 || !signer.IsInBailiwick(name) || !w.zone.IsInBailiwick(signer) {
		return nil, dnssec22BrokenCut
	}
	cut := w.cut(ctx, signer)
	switch cut.status {
	case dnssec22SecureCut:
		return cut.keys, dnssec22SecureCut
	case dnssec22Indeterminate:
		return nil, dnssec22Indeterminate
	}
	return nil, dnssec22BrokenCut
}

// dnssec22CutFromBitmap maps the NSEC or NSEC3 type bitmap onto a zone cut status.
func dnssec22CutFromBitmap(types []uint16) dnssec22CutStatus {
	typeMap := typeMapFromBitmap(types)
	if !typeMap["NS"] {
		return dnssec22NotACut
	}
	if typeMap["DS"] {
		// The bitmap contradicts the NODATA it came with.
		return dnssec22Indeterminate
	}
	return dnssec22InsecureCut
}

// cutFromDS validates the DS RRset of name and the DNSKEY RRset it points at.
func (w *dnssec22Walker) cutFromDS(ctx context.Context, name dnsname.Name, resp packet.Packet, dsRRs []dns.RR) dnssec22Cut {
	cut := w.dsStatus(ctx, name, resp, dsRRs)
	if cut.status != dnssec22SecureDelegation {
		return cut
	}
	keys, answered := dnssec22ChildKeys(ctx, w.ns, name, dsRRs)
	if !answered {
		// This nameserver serves both sides of the cut, so a missing apex
		// DNSKEY RRset is a fault and not a gap.
		return dnssec22Cut{status: dnssec22BrokenCut}
	}
	return keys
}

// dsStatus validates the DS RRset of name without asking for the keys it points
// at. A DS RRset that verifies is a secure delegation.
func (w *dnssec22Walker) dsStatus(ctx context.Context, name dnsname.Name, resp packet.Packet, dsRRs []dns.RR) dnssec22Cut {
	sigs := filterRRSIGByType(resp.GetRecordsForName("RRSIG", name, "answer"), dns.TypeDS)
	if len(sigs) == 0 {
		return dnssec22Cut{status: dnssec22BrokenCut}
	}
	keys, keyStatus := w.signerKeys(ctx, name, dnsname.New(sigs[0].SignerName))
	if keyStatus != dnssec22SecureCut {
		return dnssec22Cut{status: keyStatus}
	}

	dsCheck := dnssec22VerifySigs(ctx, sigs, keys, packetTime(ctx, resp), func(*dns.RRSIG) []dns.RR { return dsRRs })
	if status := dnssec22CutFromCheck(dsCheck); status != dnssec22SecureCut {
		return dnssec22Cut{status: status}
	}
	return dnssec22Cut{status: dnssec22SecureDelegation, ds: dsRRs}
}

// dnssec22ChildKeys asks ns for the DNSKEY RRset of name and checks it against
// an already validated DS RRset. answered is false where ns does not serve name
// as a zone apex.
func dnssec22ChildKeys(ctx context.Context, ns nameserver.Nameserver, name dnsname.Name, dsRRs []dns.RR) (dnssec22Cut, bool) {
	resp := dnssec22Query(ctx, ns, name, "DNSKEY")
	if resp.Msg == nil || !resp.AA() || resp.Rcode() != "NOERROR" {
		return dnssec22Cut{status: dnssec22Indeterminate}, false
	}
	keys := apexDNSKEYs(resp, name)
	matched := dnssec22KeysMatchingDS(dsRRs, keys)
	if len(matched) == 0 {
		return dnssec22Cut{status: dnssec22BrokenCut}, true
	}
	keyset := dnskeyRRset(keys)
	sigs := filterRRSIGByType(resp.GetRecordsForName("RRSIG", name, "answer"), dns.TypeDNSKEY)
	check := dnssec22VerifySigs(ctx, sigs, matched, packetTime(ctx, resp), func(*dns.RRSIG) []dns.RR { return keyset })
	if status := dnssec22CutFromCheck(check); status != dnssec22SecureCut {
		return dnssec22Cut{status: status}, true
	}
	return dnssec22Cut{status: dnssec22SecureCut, keys: keys}, true
}

// dnssec22CutFromCheck maps a signature check onto a zone cut status.
func dnssec22CutFromCheck(check dnssec22SigCheck) dnssec22CutStatus {
	switch {
	case check.verified:
		return dnssec22SecureCut
	case check.expired, check.failed:
		return dnssec22BrokenCut
	case check.unsupported:
		return dnssec22Indeterminate
	default:
		return dnssec22BrokenCut
	}
}

// dnssec22KeysMatchingDS returns the keys a DS names by keytag, algorithm and digest.
func dnssec22KeysMatchingDS(dsRRs []dns.RR, keys []*dns.DNSKEY) []*dns.DNSKEY {
	var out []*dns.DNSKEY
	for _, key := range keys {
		for _, rr := range dsRRs {
			ds, ok := rr.(*dns.DS)
			if !ok || ds.KeyTag != keyTag(key) || ds.Algorithm != key.Algorithm {
				continue
			}
			if dsDigestMatchesDNSKEY(ds, key) {
				out = append(out, key)
				break
			}
		}
	}
	return out
}

// expectedSigner returns the walk index of the lowest zone cut at or above
// order[start], and its cut. The zone apex terminates the walk unprobed.
func (w *dnssec22Walker) expectedSigner(ctx context.Context, order []dnsname.Name, start int) (int, dnssec22Cut) {
	for i := start; i < len(order)-1; i++ {
		cut := w.cut(ctx, order[i])
		switch cut.status {
		case dnssec22SecureCut, dnssec22InsecureCut, dnssec22BrokenCut:
			return i, cut
		}
	}
	return len(order) - 1, dnssec22Cut{status: dnssec22SecureCut, keys: w.zoneKeys}
}

// dnssec22Result is what one nameserver concluded about one in-domain name.
// finding is nil where the name raises no tag; signer is the Signer's Name of
// the covering RRSIG where one was seen; deferredTo names the secure delegation
// the name lies below, whose own nameservers hold the records.
type dnssec22Result struct {
	finding    *dnssec22Finding
	validated  bool
	signer     string
	deferredTo string
}

// referredResult classifies a name this nameserver referred away, from the
// parent-side status of the cut it named.
func (w *dnssec22Walker) referredResult(ctx context.Context, name dnsname.Name, cut dnsname.Name) dnssec22Result {
	if cut.Compare(w.zone) == 0 || !w.zone.IsInBailiwick(cut) {
		return dnssec22Result{}
	}
	switch w.referredCut(ctx, cut).status {
	case dnssec22InsecureCut:
		return dnssec22Result{finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_INSECURE", ns: name.String()}}
	case dnssec22BrokenCut:
		return dnssec22Result{
			finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_CHAIN_BROKEN", ns: name.String(), signer: cut.String()},
			signer:  cut.String(),
		}
	case dnssec22SecureDelegation:
		return dnssec22Result{deferredTo: cut.String()}
	}
	return dnssec22Result{}
}

// classify evaluates name on this nameserver, reading a subtree it already
// referred for from the memo instead of asking again.
func (w *dnssec22Walker) classify(ctx context.Context, name dnsname.Name) dnssec22Result {
	if cut, ok := w.referredFor(name); ok {
		return w.referredResult(ctx, name, cut)
	}
	return w.evaluate(ctx, name)
}

// evaluate classifies the address records of one in-domain name on this nameserver.
func (w *dnssec22Walker) evaluate(ctx context.Context, name dnsname.Name) dnssec22Result {
	resp := w.query(ctx, name, "A")
	if resp.Msg == nil {
		return dnssec22Result{}
	}
	if !resp.AA() {
		if resp.Type() == "referral" {
			w.noteReferral(resp)
			if cut, ok := w.referredFor(name); ok {
				return w.referredResult(ctx, name, cut)
			}
		}
		return dnssec22Result{}
	}
	switch resp.Rcode() {
	case "NOERROR":
	case "NXDOMAIN":
		// Delegation and nameserver testcases own a name that does not exist.
		return dnssec22Result{}
	default:
		return dnssec22Result{}
	}
	if len(resp.GetRecordsForName("CNAME", name, "answer")) > 0 {
		// RFC 2181 section 10.3 forbids an alias here; Delegation05 reports it.
		return dnssec22Result{}
	}

	sigResp := resp
	section := "answer"
	var sigs []*dns.RRSIG
	if len(resp.GetRecordsForName("A", name, "answer")) > 0 {
		sigs = filterRRSIGByType(resp.GetRecordsForName("RRSIG", name, "answer"), dns.TypeA)
	} else {
		aaaaResp := w.query(ctx, name, "AAAA")
		if aaaaResp.Msg != nil && aaaaResp.AA() && aaaaResp.Rcode() == "NOERROR" &&
			len(aaaaResp.GetRecordsForName("AAAA", name, "answer")) > 0 {
			sigResp = aaaaResp
			sigs = filterRRSIGByType(aaaaResp.GetRecordsForName("RRSIG", name, "answer"), dns.TypeAAAA)
		} else {
			section = "authority"
			sigs = dnssec22DenialSigs(resp)
		}
	}

	order := dnssec22WalkOrder(name, w.zone)
	var signer dnsname.Name
	signerKnown := len(sigs) > 0
	start := 0
	if signerKnown {
		signer = dnsname.New(sigs[0].SignerName)
		if idx := dnssec22IndexOf(order, signer); idx >= 0 {
			start = idx
		}
	}
	signerName := ""
	if signerKnown {
		signerName = signer.String()
	}
	expectedIdx, expectedCut := w.expectedSigner(ctx, order, start)
	expected := order[expectedIdx]

	switch expectedCut.status {
	case dnssec22InsecureCut:
		return dnssec22Result{
			finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_INSECURE", ns: name.String()},
			signer:  signerName,
		}
	case dnssec22BrokenCut:
		return dnssec22Result{
			finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_CHAIN_BROKEN", ns: name.String(), signer: expected.String()},
			signer:  expected.String(),
		}
	}
	if !signerKnown {
		return dnssec22Result{finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_UNSIGNED", ns: name.String()}}
	}

	if signer.Compare(expected) == 0 {
		check := dnssec22VerifySigs(ctx, sigs, expectedCut.keys, packetTime(ctx, sigResp), func(sig *dns.RRSIG) []dns.RR {
			return rrsetForName(sigResp.GetRecords(rrsigTypeString(sig.TypeCovered), section), sig.Hdr.Name)
		})
		switch {
		case check.verified:
			return dnssec22Result{validated: true, signer: signerName}
		case check.expired:
			return dnssec22Result{
				finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_RRSIG_EXPIRED", ns: name.String(), keytag: check.expiredTag},
				signer:  signerName,
			}
		case check.failed:
			return dnssec22Result{
				finding: &dnssec22Finding{
					tag:    "DS22_NS_ADDRESS_RRSIG_NOT_VALID_BY_DNSKEY",
					ns:     name.String(),
					signer: signerName,
					keytag: check.failedTag,
					reason: check.failedReason,
				},
				signer: signerName,
			}
		}
		// An algorithm the local verifier cannot process is indeterminate.
		return dnssec22Result{signer: signerName}
	}

	signerIdx := dnssec22IndexOf(order, signer)
	if signerIdx >= 0 && signerIdx < expectedIdx {
		switch w.cut(ctx, signer).status {
		case dnssec22NotACut:
			return dnssec22Result{
				finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_ORPHAN_ZONE", ns: name.String(), signer: signerName},
				signer:  signerName,
			}
		case dnssec22Indeterminate:
			// The nameserver said nothing about the signer as a zone cut.
			return dnssec22Result{signer: signerName}
		}
	}
	return dnssec22Result{
		finding: &dnssec22Finding{
			tag:    "DS22_NS_ADDRESS_RRSIG_NOT_VALID_BY_DNSKEY",
			ns:     name.String(),
			signer: signerName,
			keytag: sigs[0].KeyTag,
			reason: reasonSignature,
		},
		signer: signerName,
	}
}

// dnssec22DenialSigs returns the authority-section RRSIGs covering NSEC or NSEC3.
func dnssec22DenialSigs(resp packet.Packet) []*dns.RRSIG {
	rrs := resp.GetRecords("RRSIG", "authority")
	sigs := filterRRSIGByType(rrs, dns.TypeNSEC)
	return append(sigs, filterRRSIGByType(rrs, dns.TypeNSEC3)...)
}

// dnssec22VerifySigs checks sigs against keys at time at, taking each covered
// RRset from rrsetFor.
func dnssec22VerifySigs(ctx context.Context, sigs []*dns.RRSIG, keys []*dns.DNSKEY, at time.Time, rrsetFor func(*dns.RRSIG) []dns.RR) dnssec22SigCheck {
	var check dnssec22SigCheck
	for _, sig := range capRRSIGs(ctx, sigs) {
		if int64(sig.Expiration) < at.Unix() {
			check.markExpired(sig.KeyTag)
			continue
		}
		if int64(sig.Inception) > at.Unix() {
			check.markFailed(sig.KeyTag, reasonSignature)
			continue
		}
		if !dnssecAlgorithmSupported(sig.Algorithm) {
			check.unsupported = true
			continue
		}
		rrset := rrsetFor(sig)
		if len(rrset) == 0 {
			check.markFailed(sig.KeyTag, reasonSignature)
			continue
		}
		candidates, _ := candidateKeys(ctx, sig, keys)
		verified, errs := verifyCandidates(sig, rrset, candidates, at)
		if verified != nil {
			check.verified = true
			return check
		}
		unsupported := slices.ContainsFunc(errs, func(err error) bool {
			return errors.Is(err, dns.ErrAlg) || errors.Is(err, dnssecutil.ErrRSAExponentUnsupported)
		})
		if len(candidates) == 0 || !unsupported {
			check.markFailed(sig.KeyTag, sigFailReason(errs...))
			continue
		}
		check.unsupported = true
	}
	return check
}

// dnssec22WalkOrder returns name, its ancestors below the apex, and the apex last.
func dnssec22WalkOrder(name dnsname.Name, apex dnsname.Name) []dnsname.Name {
	if !apex.IsInBailiwick(name) {
		return []dnsname.Name{apex}
	}
	var order []dnsname.Name
	current := name
	for current.Compare(apex) != 0 {
		order = append(order, current)
		next, ok := current.NextHigher()
		if !ok {
			break
		}
		current = next
	}
	return append(order, apex)
}

// dnssec22IndexOf returns the position of name in the walk order, or -1.
func dnssec22IndexOf(order []dnsname.Name, name dnsname.Name) int {
	for i, candidate := range order {
		if candidate.Compare(name) == 0 {
			return i
		}
	}
	return -1
}

// dnssec22InDomainNames returns the in-domain nameserver names of the zone, sorted.
// The root zone has none by rule: every name is subordinate to it.
func dnssec22InDomainNames(apex dnsname.Name, lists ...[]nsdiscovery.NSItem) []dnsname.Name {
	if len(apex.Labels()) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var names []dnsname.Name
	for _, list := range lists {
		for _, item := range list {
			if !apex.IsInBailiwick(item.Name) {
				continue
			}
			key := item.Name.StringLower()
			if seen[key] {
				continue
			}
			seen[key] = true
			names = append(names, item.Name)
		}
	}
	sort.Slice(names, func(i, j int) bool { return names[i].Compare(names[j]) < 0 })
	return names
}

// dnssec22TransportEnabled reports whether the profile allows querying this address.
func dnssec22TransportEnabled(ctx context.Context, ns nameserver.Nameserver) bool {
	prof := profile.FromContext(ctx)
	if ns.Address.Is6() {
		return prof.Net.IPv6
	}
	return prof.Net.IPv4
}

// dnssec22ZoneKeys returns the apex DNSKEY RRset from the first child nameserver serving it.
func dnssec22ZoneKeys(ctx context.Context, apex dnsname.Name, groups [][]nameserver.Nameserver) []*dns.DNSKEY {
	for _, group := range groups {
		if len(group) == 0 || !dnssec22TransportEnabled(ctx, group[0]) {
			continue
		}
		resp := dnssec22Query(ctx, group[0], apex, "DNSKEY")
		if resp.Msg == nil || !resp.AA() || resp.Rcode() != "NOERROR" {
			continue
		}
		var keys []*dns.DNSKEY
		for _, rr := range resp.GetRecordsForName("DNSKEY", apex, "answer") {
			if key, ok := rr.(*dns.DNSKEY); ok {
				keys = append(keys, key)
			}
		}
		if len(keys) > 0 {
			return keys
		}
	}
	return nil
}

// dnssec22ParentHasDS reports whether any parent nameserver holds a DS for the zone.
func dnssec22ParentHasDS(ctx context.Context, z *zone.Zone) bool {
	servers, err := parentNameservers(ctx, z)
	if err != nil {
		return false
	}
	for _, ns := range servers {
		if !dnssec22TransportEnabled(ctx, ns) {
			continue
		}
		resp := dnssec22Query(ctx, ns, z.Name, "DS")
		if resp.Msg == nil || !resp.AA() || resp.Rcode() != "NOERROR" {
			continue
		}
		if len(resp.GetRecordsForName("DS", z.Name, "answer")) > 0 {
			return true
		}
	}
	return false
}

// dnssec22Endpoints returns the nameserver identities sharing one address.
func dnssec22Endpoints(group []nameserver.Nameserver) []logargs.Server {
	out := make([]logargs.Server, 0, len(group))
	for _, ns := range group {
		out = append(out, logargs.Server{NS: ns.NameString(), Address: ns.AddressString()})
	}
	return out
}

// dnssec22FindingOf returns the finding one result contributes. A name deferred
// to a secure delegation that no nameserver settled is reported as referred.
func dnssec22FindingOf(result dnssec22NameResult, resolved map[string]bool) (dnssec22Finding, bool) {
	if result.finding != nil {
		return *result.finding, true
	}
	if result.deferredTo == "" || resolved[result.name] {
		return dnssec22Finding{}, false
	}
	return dnssec22Finding{tag: "DS22_NS_ADDRESS_REFERRED", ns: result.name, zone: result.deferredTo}, true
}

// dnssec22MergeDeferrals unions the deferred cuts of every nameserver, keeping
// the first DS RRset seen and every glue endpoint.
func dnssec22MergeDeferrals(outcomes []dnssec22Outcome) []dnssec22Deferral {
	index := map[string]int{}
	var merged []dnssec22Deferral
	for _, outcome := range outcomes {
		for _, deferral := range outcome.deferrals {
			key := deferral.cut.StringLower()
			idx, ok := index[key]
			if !ok {
				index[key] = len(merged)
				entry := deferral
				entry.glue = append([]nsdiscovery.NSItem(nil), deferral.glue...)
				merged = append(merged, entry)
				continue
			}
			merged[idx].glue = append(merged[idx].glue, deferral.glue...)
		}
	}
	return merged
}

// dnssec22NamesBelow returns the names of the set at or below cut.
func dnssec22NamesBelow(names []dnsname.Name, cut dnsname.Name) []dnsname.Name {
	var out []dnsname.Name
	for _, name := range names {
		if cut.IsInBailiwick(name) {
			out = append(out, name)
		}
	}
	return out
}

// dnssec22FollowTask is one delegated zone nameserver and the names it holds.
type dnssec22FollowTask struct {
	deferral dnssec22Deferral
	group    []nameserver.Nameserver
	names    []dnsname.Name
}

// dnssec22Follow evaluates the names below each secure delegation the zone's
// nameservers referred to, on the nameservers of the delegated zone. Their
// addresses come from the glue of the referral and from nowhere else.
func dnssec22Follow(ctx context.Context, z *zone.Zone, names []dnsname.Name, outcomes []dnssec22Outcome) ([]dnssec22Outcome, []*logger.Entry, error) {
	var planned []dnssec22FollowTask
	for _, deferral := range dnssec22MergeDeferrals(outcomes) {
		below := dnssec22NamesBelow(names, deferral.cut)
		if len(below) == 0 {
			continue
		}
		for _, group := range nameserversByIP(nameserversFromNSItems(ctx, z, deferral.glue)) {
			planned = append(planned, dnssec22FollowTask{deferral: deferral, group: group, names: below})
		}
	}
	if len(planned) == 0 {
		return nil, nil, nil
	}

	followed := make([]dnssec22Outcome, len(planned))
	tasks := make([]runner.Task, len(planned))
	for i, plan := range planned {
		tasks[i] = func(ctx context.Context, log *logger.Logger) error {
			if len(plan.group) == 0 {
				return nil
			}
			buf := testlogger.Wrap(log, moduleName, "DNSSEC22")
			ns := plan.group[0]
			if disabled, derr := ipDisabledMessageWithLogger(ctx, buf, ns, "A"); derr != nil {
				return derr
			} else if disabled {
				return nil
			}
			followed[i] = dnssec22FollowOne(ctx, plan, ns)
			return nil
		}
	}

	entries, err := runner.Run(ctx, tasks, runner.Options{
		Parallel:      profile.FromContext(ctx).Resolver.Defaults.Parallel,
		CancelOnError: false,
	})

	out := make([]dnssec22Outcome, 0, len(followed))
	for _, outcome := range followed {
		if len(outcome.results) > 0 {
			out = append(out, outcome)
		}
	}
	return out, entries, err
}

// dnssec22FollowOne evaluates one delegated zone nameserver.
func dnssec22FollowOne(ctx context.Context, plan dnssec22FollowTask, ns nameserver.Nameserver) dnssec22Outcome {
	cut := plan.deferral.cut
	keys, answered := dnssec22ChildKeys(ctx, ns, cut, plan.deferral.ds)
	if !answered {
		// This nameserver does not serve the delegated zone; others may.
		return dnssec22Outcome{}
	}
	outcome := dnssec22Outcome{servers: dnssec22Endpoints(plan.group)}
	switch keys.status {
	case dnssec22BrokenCut:
		for _, name := range plan.names {
			outcome.results = append(outcome.results, dnssec22NameResult{
				name: name.String(),
				dnssec22Result: dnssec22Result{
					finding: &dnssec22Finding{tag: "DS22_NS_ADDRESS_CHAIN_BROKEN", ns: name.String(), signer: cut.String()},
					signer:  cut.String(),
				},
			})
		}
	case dnssec22SecureCut:
		walker := newDNSSEC22Walker(ns, cut, keys.keys)
		for _, name := range plan.names {
			result := walker.classify(ctx, name)
			outcome.results = append(outcome.results, dnssec22NameResult{name: name.String(), dnssec22Result: result})
		}
	}
	return outcome
}

// DNSSEC22 runs the DNSSEC22 test case.
// It validates the address records of the in-domain nameserver names of the
// zone against the zone's own chain of trust.
func DNSSEC22(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC22"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	endTestcase := func(tag string) ([]*logger.Entry, error) {
		if tag != "" {
			if err := appendLog(ctx, &results, testcase, tag, map[string]any{}); err != nil {
				return results, err
			}
		}
		return results, appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase})
	}

	if z == nil {
		return endTestcase("DS22_NO_IN_DOMAIN_NS")
	}

	delItems, err := delegationNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	zoneItems, err := zoneNameservers(ctx, z)
	if err != nil {
		return results, err
	}

	names := dnssec22InDomainNames(z.Name, delItems, zoneItems)
	if len(names) == 0 {
		return endTestcase("DS22_NO_IN_DOMAIN_NS")
	}

	groups := nameserversByIP(nameserversFromNSItems(ctx, z, append(delItems, zoneItems...)))
	zoneKeys := dnssec22ZoneKeys(ctx, z.Name, groups)
	if len(zoneKeys) == 0 || !dnssec22ParentHasDS(ctx, z) {
		return endTestcase("DS22_ZONE_NOT_SECURE")
	}

	outcomes := make([]dnssec22Outcome, len(groups))
	tasks := make([]runner.Task, len(groups))
	for i, group := range groups {
		tasks[i] = func(ctx context.Context, log *logger.Logger) error {
			if len(group) == 0 {
				return nil
			}
			buf := testlogger.Wrap(log, moduleName, testcase)
			ns := group[0]
			if disabled, derr := ipDisabledMessageWithLogger(ctx, buf, ns, "A"); derr != nil {
				return derr
			} else if disabled {
				return nil
			}

			walker := newDNSSEC22Walker(ns, z.Name, zoneKeys)
			outcome := dnssec22Outcome{servers: dnssec22Endpoints(group)}
			for _, name := range names {
				result := walker.classify(ctx, name)
				outcome.results = append(outcome.results, dnssec22NameResult{name: name.String(), dnssec22Result: result})
			}
			outcome.deferrals = walker.deferrals()
			outcomes[i] = outcome
			return nil
		}
	}

	entries, err := runner.Run(ctx, tasks, runner.Options{
		Parallel:      profile.FromContext(ctx).Resolver.Defaults.Parallel,
		CancelOnError: false,
	})
	results = append(results, entries...)
	if err != nil {
		return results, err
	}

	followed, entries, err := dnssec22Follow(ctx, z, names, outcomes)
	results = append(results, entries...)
	if err != nil {
		return results, err
	}
	outcomes = append(outcomes, followed...)

	resolved := map[string]bool{}
	for _, outcome := range outcomes {
		for _, result := range outcome.results {
			if result.finding != nil || result.validated {
				resolved[result.name] = true
			}
		}
	}

	byFinding := map[dnssec22Finding][]logargs.Server{}
	var findings []dnssec22Finding
	var validatedServers []logargs.Server
	for _, outcome := range outcomes {
		dnssec22Collect(ctx, outcome)
		validated := false
		for _, result := range outcome.results {
			if result.validated {
				validated = true
			}
			finding, ok := dnssec22FindingOf(result, resolved)
			if !ok {
				continue
			}
			if _, seen := byFinding[finding]; !seen {
				findings = append(findings, finding)
			}
			byFinding[finding] = append(byFinding[finding], outcome.servers...)
		}
		if validated {
			validatedServers = append(validatedServers, outcome.servers...)
		}
	}
	sort.Slice(findings, func(i, j int) bool {
		left, right := findings[i], findings[j]
		if left.tag != right.tag {
			return left.tag < right.tag
		}
		if left.ns != right.ns {
			return left.ns < right.ns
		}
		if left.signer != right.signer {
			return left.signer < right.signer
		}
		if left.zone != right.zone {
			return left.zone < right.zone
		}
		if left.keytag != right.keytag {
			return left.keytag < right.keytag
		}
		return left.reason < right.reason
	})

	sawError := false
	for _, finding := range findings {
		if dnssec22ErrorTags[finding.tag] {
			sawError = true
		}
		args := map[string]any{"ns": finding.ns}
		if finding.signer != "" {
			args["signer"] = finding.signer
		}
		if finding.zone != "" {
			args["zone"] = finding.zone
		}
		switch finding.tag {
		case "DS22_NS_ADDRESS_RRSIG_EXPIRED":
			args["keytag"] = finding.keytag
		case "DS22_NS_ADDRESS_RRSIG_NOT_VALID_BY_DNSKEY":
			args["keytag"] = finding.keytag
			args["reason"] = finding.reason
		}
		setTypedServersFromEndpoints(args, byFinding[finding])
		if err := appendLog(ctx, &results, testcase, finding.tag, args); err != nil {
			return results, err
		}
	}

	if !sawError && len(validatedServers) > 0 {
		args := map[string]any{}
		setTypedServersFromEndpoints(args, validatedServers)
		if err := appendLog(ctx, &results, testcase, "DS22_NS_ADDRESS_VALIDATES", args); err != nil {
			return results, err
		}
	}

	return endTestcase("")
}

// dnssec23ProbeLabel is a fake A-label no registry accepts, prepended to the apex for the probe.
const dnssec23ProbeLabel = "xn--gonemaster-dnssec23"

// dnssec23ErrorTags are the DS23 tags that suppress the OK tag.
var dnssec23ErrorTags = map[string]bool{
	"DS23_DENIAL_CASE_SENSITIVE":     true,
	"DS23_NO_DENIAL_PROOF":           true,
	"DS23_NSEC3_CHAIN_NOT_PUBLISHED": true,
	"DS23_NSEC3_DUPLICATE_NEXT":      true,
	"DS23_NSEC3_MIXED_PARAMETERS":    true,
	"DS23_NSEC3_RANGES_OVERLAP":      true,
	"DS23_NSEC_RANGES_OVERLAP":       true,
}

// dnssec23Finding is one rule violation seen on one nameserver.
type dnssec23Finding struct {
	tag     string
	owner   string
	covered string
	next    string
	domain  string
}

// dnssec23Outcome is what one nameserver's probe response showed.
type dnssec23Outcome struct {
	servers    []logargs.Server
	findings   []dnssec23Finding
	consistent bool
}

// dnssec23Record is one denial record as an interval; key and nextKey are the comparison forms.
type dnssec23Record struct {
	owner   string
	key     string
	next    string
	nextKey string
}

// covers reports whether key lies strictly inside the interval, wrapping at the chain end.
func (r dnssec23Record) covers(key string, cmp func(a, b string) int) bool {
	if cmp(r.nextKey, r.key) <= 0 {
		return cmp(key, r.key) > 0 || cmp(key, r.nextKey) < 0
	}
	return cmp(key, r.key) > 0 && cmp(key, r.nextKey) < 0
}

// dnssec23Params keys one NSEC3 chain by hash algorithm, iterations and salt.
func dnssec23Params(hash uint8, iterations uint16, salt string) string {
	return strconv.Itoa(int(hash)) + ":" + strconv.Itoa(int(iterations)) + ":" + strings.ToUpper(salt)
}

// dnssec23NSEC3Records returns the authority NSEC3 records one label below the apex.
func dnssec23NSEC3Records(resp packet.Packet, apex dnsname.Name) []*dns.NSEC3 {
	var out []*dns.NSEC3
	for _, rr := range resp.GetRecords("NSEC3", "authority") {
		nsec3, ok := rr.(*dns.NSEC3)
		if !ok {
			continue
		}
		parent, ok := dnsname.New(nsec3.Hdr.Name).NextHigher()
		if !ok || parent.Compare(apex) != 0 {
			continue
		}
		out = append(out, nsec3)
	}
	return out
}

// dnssec23NSECRecords returns the authority NSEC records at or below the apex.
func dnssec23NSECRecords(resp packet.Packet, apex dnsname.Name) []*dns.NSEC {
	var out []*dns.NSEC
	for _, rr := range resp.GetRecords("NSEC", "authority") {
		nsec, ok := rr.(*dns.NSEC)
		if !ok || !apex.IsInBailiwick(dnsname.New(nsec.Hdr.Name)) {
			continue
		}
		out = append(out, nsec)
	}
	return out
}

// dnssec23NSEC3Intervals orders NSEC3 records by their hashed owner label.
func dnssec23NSEC3Intervals(records []*dns.NSEC3) []dnssec23Record {
	out := make([]dnssec23Record, 0, len(records))
	for _, rr := range records {
		owner := dnsname.New(rr.Hdr.Name)
		out = append(out, dnssec23Record{
			owner:   owner.StringLower(),
			key:     strings.ToLower(owner.Labels()[0]),
			next:    rr.NextDomain,
			nextKey: strings.ToLower(rr.NextDomain),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

// dnssec23NSECIntervals orders NSEC records by canonical name order.
func dnssec23NSECIntervals(records []*dns.NSEC) []dnssec23Record {
	out := make([]dnssec23Record, 0, len(records))
	for _, rr := range records {
		owner := dnsname.New(rr.Hdr.Name)
		next := dnsname.New(rr.NextDomain)
		out = append(out, dnssec23Record{
			owner:   owner.StringLower(),
			key:     owner.FQDN(),
			next:    next.StringLower(),
			nextKey: next.FQDN(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return dns.CompareName(out[i].key, out[j].key) < 0 })
	return out
}

// dnssec23DuplicateNext applies R2 and returns the index pairs it reported.
func dnssec23DuplicateNext(records []dnssec23Record) ([]dnssec23Finding, map[[2]int]bool) {
	var out []dnssec23Finding
	reported := map[[2]int]bool{}
	for i := range records {
		for j := i + 1; j < len(records); j++ {
			a, b := records[i], records[j]
			if a.key == b.key || a.nextKey != b.nextKey {
				continue
			}
			out = append(out, dnssec23Finding{tag: "DS23_NSEC3_DUPLICATE_NEXT", owner: a.owner, covered: b.owner, next: a.next})
			reported[[2]int{i, j}] = true
			reported[[2]int{j, i}] = true
		}
	}
	return out, reported
}

// dnssec23Overlaps applies R1 to every ordered pair not in skip.
func dnssec23Overlaps(tag string, records []dnssec23Record, cmp func(a, b string) int, skip map[[2]int]bool) []dnssec23Finding {
	var out []dnssec23Finding
	for i, a := range records {
		for j, b := range records {
			if i == j || skip[[2]int{i, j}] || cmp(a.key, b.key) == 0 {
				continue
			}
			if a.covers(b.key, cmp) {
				out = append(out, dnssec23Finding{tag: tag, owner: a.owner, next: a.next, covered: b.owner})
			}
		}
	}
	return out
}

// dnssec23EvaluateNSEC3 applies R1 to R5 to the NSEC3 records of one response.
func dnssec23EvaluateNSEC3(ctx context.Context, ns nameserver.Nameserver, apex dnsname.Name, records []*dns.NSEC3, opts *nameserver.QueryOptions) []dnssec23Finding {
	var findings []dnssec23Finding
	chains := map[string]bool{}
	for _, rr := range records {
		chains[dnssec23Params(rr.Hash, rr.Iterations, rr.Salt)] = true
	}
	mixed := len(chains) > 1
	if mixed {
		findings = append(findings, dnssec23Finding{tag: "DS23_NSEC3_MIXED_PARAMETERS"})
	} else {
		intervals := dnssec23NSEC3Intervals(records)
		duplicates, reported := dnssec23DuplicateNext(intervals)
		findings = append(findings, duplicates...)
		findings = append(findings, dnssec23Overlaps("DS23_NSEC3_RANGES_OVERLAP", intervals, strings.Compare, reported)...)
	}

	paramResp, _ := ns.QueryWithOptions(ctx, apex.String(), "NSEC3PARAM", opts)
	if paramResp.Msg == nil || !paramResp.AA() || paramResp.Rcode() != "NOERROR" {
		return findings
	}
	published := map[string]bool{}
	count := 0
	for _, rr := range paramResp.GetRecordsForName("NSEC3PARAM", apex, "answer") {
		param, ok := rr.(*dns.NSEC3PARAM)
		if !ok {
			continue
		}
		count++
		published[dnssec23Params(param.Hash, param.Iterations, param.Salt)] = true
	}
	if !mixed {
		for chain := range chains {
			if !published[chain] {
				findings = append(findings, dnssec23Finding{tag: "DS23_NSEC3_CHAIN_NOT_PUBLISHED"})
			}
		}
	}
	if count > 1 {
		findings = append(findings, dnssec23Finding{tag: "DS23_MULTIPLE_NSEC3PARAM"})
	}
	return findings
}

// dnssec23ExactMatch reports whether every answer RRSIG with owner probe has Labels equal to the labels in probe.
func dnssec23ExactMatch(resp packet.Packet, probe dnsname.Name) bool {
	sigs := resp.GetRecordsForName("RRSIG", probe, "answer")
	want := len(probe.Labels())
	for _, rr := range sigs {
		sig, ok := rr.(*dns.RRSIG)
		if !ok || int(sig.Labels) != want {
			return false
		}
	}
	return len(sigs) > 0
}

// dnssec23Evaluate reads one nameserver's proof; ok is false without a usable response.
func dnssec23Evaluate(ctx context.Context, ns nameserver.Nameserver, apex dnsname.Name, probe string) (outcome dnssec23Outcome, ok bool) {
	dnssecOn := true
	opts := &nameserver.QueryOptions{DNSSEC: &dnssecOn}
	keyResp, _ := ns.QueryWithOptions(ctx, apex.String(), "DNSKEY", opts)
	if keyResp.Msg == nil || !keyResp.AA() || keyResp.Rcode() != "NOERROR" ||
		len(keyResp.GetRecordsForName("DNSKEY", apex, "answer")) == 0 {
		return outcome, false
	}
	resp, _ := ns.QueryWithOptions(ctx, probe, "A", opts)
	if resp.Msg == nil || !resp.AA() || resp.TC() || (resp.Rcode() != "NOERROR" && resp.Rcode() != "NXDOMAIN") {
		return outcome, false
	}
	if resp.Rcode() == "NOERROR" && dnssec23ExactMatch(resp, dnsname.New(probe)) {
		return outcome, false
	}
	// A DNAME at the apex redirects the probe (RFC 6672 section 2.1).
	if resp.HasRRsOfTypeForName("DNAME", apex, "answer") {
		return outcome, false
	}

	nsec3s := dnssec23NSEC3Records(resp, apex)
	nsecs := dnssec23NSECRecords(resp, apex)
	if len(nsec3s) == 0 && len(nsecs) == 0 {
		outcome.findings = []dnssec23Finding{{tag: "DS23_NO_DENIAL_PROOF"}}
	}
	if len(nsec3s) > 0 {
		outcome.findings = append(outcome.findings, dnssec23EvaluateNSEC3(ctx, ns, apex, nsec3s, opts)...)
	}
	if len(nsecs) > 0 {
		outcome.findings = append(outcome.findings,
			dnssec23Overlaps("DS23_NSEC_RANGES_OVERLAP", dnssec23NSECIntervals(nsecs), dns.CompareName, nil)...)
	}
	if finding, found := dnssec23CaseFinding(ctx, ns, apex, probe, resp, opts); found {
		outcome.findings = append(outcome.findings, finding)
	}
	outcome.consistent = true
	for _, finding := range outcome.findings {
		if dnssec23ErrorTags[finding.tag] {
			outcome.consistent = false
		}
	}
	return outcome, true
}

// dnssec23MixedCase writes every other letter of name in upper case, starting with upper case.
func dnssec23MixedCase(name string) string {
	b := []byte(strings.ToLower(name))
	upper := true
	for i, c := range b {
		if c < 'a' || c > 'z' {
			continue
		}
		if upper {
			b[i] = c - 'a' + 'A'
		}
		upper = !upper
	}
	return string(b)
}

// dnssec23DenialSet lists the denial records of resp as type, owner and next field, lowercased and sorted.
func dnssec23DenialSet(resp packet.Packet, apex dnsname.Name) []string {
	var out []string
	for _, rr := range dnssec23NSEC3Records(resp, apex) {
		out = append(out, "NSEC3 "+strings.ToLower(rr.Hdr.Name)+" "+strings.ToLower(rr.NextDomain))
	}
	for _, rr := range dnssec23NSECRecords(resp, apex) {
		out = append(out, "NSEC "+strings.ToLower(rr.Hdr.Name)+" "+strings.ToLower(rr.NextDomain))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// dnssec23CaseFinding asks the probe name in mixed case and reports a response that differs from resp.
func dnssec23CaseFinding(ctx context.Context, ns nameserver.Nameserver, apex dnsname.Name, probe string, resp packet.Packet, opts *nameserver.QueryOptions) (dnssec23Finding, bool) {
	mixed := dnssec23MixedCase(probe)
	other, _ := ns.QueryWithOptions(ctx, mixed, "A", opts)
	if other.Msg == nil || !other.AA() || other.TC() {
		return dnssec23Finding{}, false
	}
	if other.Rcode() == resp.Rcode() && slices.Equal(dnssec23DenialSet(resp, apex), dnssec23DenialSet(other, apex)) {
		return dnssec23Finding{}, false
	}
	return dnssec23Finding{tag: "DS23_DENIAL_CASE_SENSITIVE", domain: mixed}, true
}

// DNSSEC23 checks that the denial records of one negative response agree with each other and with the apex NSEC3PARAM RRset.
func DNSSEC23(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC23"
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}

	delItems, err := delegationNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	zoneItems, err := zoneNameservers(ctx, z)
	if err != nil {
		return results, err
	}
	groups := nameserversByIP(nameserversFromNSItems(ctx, z, append(delItems, zoneItems...)))
	probe := z.Name.Prepend(dnssec23ProbeLabel).String()

	outcomes := make([]dnssec23Outcome, len(groups))
	tasks := make([]runner.Task, len(groups))
	for i, group := range groups {
		tasks[i] = func(ctx context.Context, log *logger.Logger) error {
			if len(group) == 0 {
				return nil
			}
			buf := testlogger.Wrap(log, moduleName, testcase)
			ns := group[0]
			if disabled, derr := ipDisabledMessageWithLogger(ctx, buf, ns, "A"); derr != nil {
				return derr
			} else if disabled {
				return nil
			}
			outcome, ok := dnssec23Evaluate(ctx, ns, z.Name, probe)
			if !ok {
				return nil
			}
			outcome.servers = dnssec22Endpoints(group)
			outcomes[i] = outcome
			return nil
		}
	}

	entries, err := runner.Run(ctx, tasks, runner.Options{
		Parallel:      profile.FromContext(ctx).Resolver.Defaults.Parallel,
		CancelOnError: false,
	})
	results = append(results, entries...)
	if err != nil {
		return results, err
	}

	byFinding := map[dnssec23Finding][]logargs.Server{}
	var findings []dnssec23Finding
	var consistent []logargs.Server
	for _, outcome := range outcomes {
		for _, finding := range outcome.findings {
			if _, seen := byFinding[finding]; !seen {
				findings = append(findings, finding)
			}
			byFinding[finding] = append(byFinding[finding], outcome.servers...)
		}
		if outcome.consistent {
			consistent = append(consistent, outcome.servers...)
		}
	}
	sort.Slice(findings, func(i, j int) bool {
		left, right := findings[i], findings[j]
		if left.tag != right.tag {
			return left.tag < right.tag
		}
		if left.owner != right.owner {
			return left.owner < right.owner
		}
		if left.covered != right.covered {
			return left.covered < right.covered
		}
		return left.next < right.next
	})

	sawError := false
	for _, finding := range findings {
		if dnssec23ErrorTags[finding.tag] {
			sawError = true
		}
		args := map[string]any{}
		if finding.owner != "" {
			args = map[string]any{"owner": finding.owner, "next": finding.next, "covered": finding.covered}
		}
		if finding.domain != "" {
			args["domain"] = finding.domain
		}
		setTypedServersFromEndpoints(args, byFinding[finding])
		if err := appendLog(ctx, &results, testcase, finding.tag, args); err != nil {
			return results, err
		}
	}

	if !sawError && len(consistent) > 0 {
		args := map[string]any{}
		setTypedServersFromEndpoints(args, consistent)
		if err := appendLog(ctx, &results, testcase, "DS23_DENIAL_PROOF_CONSISTENT", args); err != nil {
			return results, err
		}
	}

	return results, appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase})
}

// ds24MaxServers caps the servers asked per question on a signaling path.
const ds24MaxServers = 2

// DNSSEC24 inputs that do not come from a nameserver query.
var (
	delegationNSNames = func(ctx context.Context, z *zone.Zone) ([]dnsname.Name, error) { return z.GlueNames(ctx) }
	rootTrustAnchors  = dnssecutil.RootTrustAnchors
)

type ds24Status int

const (
	ds24Secure ds24Status = iota
	ds24Insecure
	ds24Broken
	ds24Unreachable
	ds24Indeterminate
)

// ds24Verdict is the chain status at a zone cut; zone names the cut at fault.
type ds24Verdict struct {
	status  ds24Status
	zone    string
	servers []logargs.Server
	keys    []*dns.DNSKEY
}

// ds24Level is one zone cut on the path to a signaling name.
type ds24Level struct {
	cut         dnsname.Name
	parent      *ds24Level
	ds          []dns.RR
	dsSigs      []*dns.RRSIG
	dsAt        time.Time
	broken      bool
	names       []dnsname.Name
	glue        map[string][]netip.Addr
	servers     []nameserver.Nameserver
	resolved    bool
	unreachable bool
	tried       []logargs.Server
	verified    bool
	verdict     ds24Verdict
}

type ds24Kind int

const (
	ds24Absent ds24Kind = iota
	ds24Signal
	ds24AtCut
	ds24Unreached
)

// ds24Found is where the descent for one signaling name ended.
type ds24Found struct {
	kind        ds24Kind
	level       *ds24Level
	server      nameserver.Nameserver
	cdsResp     packet.Packet
	cdnskeyResp packet.Packet
	cds         []dns.RR
	cdnskey     []dns.RR
}

// ds24Walker validates signaling names from the root hints, sharing levels by cut.
type ds24Walker struct {
	rec     *recursor.Recursor
	anchors []dns.RR
	levels  map[string]*ds24Level
}

func newDS24Walker(ctx context.Context, rec *recursor.Recursor, anchors []*dns.DS) *ds24Walker {
	w := &ds24Walker{rec: rec, levels: map[string]*ds24Level{}}
	for _, ds := range anchors {
		w.anchors = append(w.anchors, ds)
	}
	root := &ds24Level{cut: dnsname.New("."), resolved: true}
	if rec != nil {
		servers, _ := rec.RootServers(ctx)
		root.servers = ds24Pick(ds24ByName(ctx, servers))
	}
	w.store(root)
	return w
}

func (w *ds24Walker) store(l *ds24Level) *ds24Level {
	w.levels[l.cut.StringLower()] = l
	return l
}

// ds24ByName groups servers by name, in order, leaving out disabled transports.
func ds24ByName(ctx context.Context, servers []nameserver.Nameserver) [][]nameserver.Nameserver {
	var groups [][]nameserver.Nameserver
	for _, ns := range servers {
		if !dnssec22TransportEnabled(ctx, ns) {
			continue
		}
		if n := len(groups); n > 0 && groups[n-1][0].Name.Compare(ns.Name) == 0 {
			groups[n-1] = append(groups[n-1], ns)
			continue
		}
		groups = append(groups, []nameserver.Nameserver{ns})
	}
	return groups
}

// ds24Pick takes the first address of each name before the second of any.
func ds24Pick(groups [][]nameserver.Nameserver) []nameserver.Nameserver {
	var out []nameserver.Nameserver
	for round := 0; len(out) < ds24MaxServers; round++ {
		added := false
		for _, group := range groups {
			if round >= len(group) || len(out) == ds24MaxServers {
				continue
			}
			out = append(out, group[round])
			added = true
		}
		if !added {
			break
		}
	}
	return out
}

// ds24FirstServer returns servers with first in front, capped.
func ds24FirstServer(servers []nameserver.Nameserver, first nameserver.Nameserver) []nameserver.Nameserver {
	out := []nameserver.Nameserver{first}
	for _, ns := range servers {
		if len(out) == ds24MaxServers {
			break
		}
		if ns.Address != first.Address || ns.Name.Compare(first.Name) != 0 {
			out = append(out, ns)
		}
	}
	return out
}

func ds24Endpoint(ns nameserver.Nameserver) logargs.Server {
	return logargs.Server{NS: ns.NameString(), Address: ns.AddressString()}
}

// ds24Below reports whether child lies strictly below parent.
func ds24Below(child dnsname.Name, parent dnsname.Name) bool {
	return parent.IsInBailiwick(child) && child.Compare(parent) != 0
}

// serversOf resolves the servers of l on first use, glue before the recursor.
func (w *ds24Walker) serversOf(ctx context.Context, l *ds24Level) []nameserver.Nameserver {
	if l.resolved {
		return l.servers
	}
	l.resolved = true
	var groups [][]nameserver.Nameserver
	for _, name := range l.names {
		if len(groups) == ds24MaxServers {
			break
		}
		addrs := l.glue[name.StringLower()]
		if len(addrs) == 0 && w.rec != nil {
			addrs, _ = w.rec.GetAddressesFor(ctx, name.String())
		}
		var group []nameserver.Nameserver
		for _, addr := range addrs {
			ns, err := nameserver.NewWithContext(ctx, name.String(), addr.String(), w.rec.Client())
			if err == nil && dnssec22TransportEnabled(ctx, ns) {
				group = append(group, ns)
			}
		}
		if len(group) > 0 {
			groups = append(groups, group)
		}
	}
	l.servers = ds24Pick(groups)
	return l.servers
}

// ds24ReferralCut returns the owner of the NS RRset a referral delegates to.
func ds24ReferralCut(resp packet.Packet) (dnsname.Name, bool) {
	if resp.Msg == nil || resp.AA() || resp.Rcode() != "NOERROR" || len(resp.Answer()) > 0 {
		return dnsname.Name{}, false
	}
	ns := resp.GetRecords("NS", "authority")
	if len(ns) == 0 {
		return dnsname.Name{}, false
	}
	return dnsname.New(ns[0].Header().Name), true
}

// levelFromReferral returns the memoized level of cut, or builds it from the referral.
func (w *ds24Walker) levelFromReferral(ctx context.Context, resp packet.Packet, cut dnsname.Name, parent *ds24Level) *ds24Level {
	if known, ok := w.levels[cut.StringLower()]; ok {
		return known
	}
	l := &ds24Level{cut: cut, parent: parent, dsAt: packetTime(ctx, resp), glue: map[string][]netip.Addr{}}
	l.ds = resp.GetRecordsForName("DS", cut, "authority")
	l.dsSigs = filterRRSIGByType(resp.GetRecordsForName("RRSIG", cut, "authority"), dns.TypeDS)
	seen := map[string]bool{}
	for _, rr := range resp.GetRecordsForName("NS", cut, "authority") {
		ns, ok := rr.(*dns.NS)
		if !ok {
			continue
		}
		name := dnsname.New(strings.ToLower(ns.Ns))
		if !seen[name.StringLower()] {
			seen[name.StringLower()] = true
			l.names = append(l.names, name)
		}
	}
	sort.Slice(l.names, func(i, j int) bool { return l.names[i].Compare(l.names[j]) < 0 })
	for _, rrtype := range []string{"A", "AAAA"} {
		for _, rr := range resp.GetRecords(rrtype, "additional") {
			owner := dnsname.New(rr.Header().Name)
			key := owner.StringLower()
			if !seen[key] || !parent.cut.IsInBailiwick(owner) {
				continue
			}
			if addr, ok := dnssec22GlueAddress(rr); ok {
				l.glue[key] = appendDistinct(l.glue[key], addr)
			}
		}
	}
	return w.store(l)
}

// start returns the deepest known level above n.
func (w *ds24Walker) start(n dnsname.Name) *ds24Level {
	for cur, ok := n.NextHigher(); ok; cur, ok = cur.NextHigher() {
		if l, found := w.levels[cur.StringLower()]; found {
			return l
		}
	}
	return w.levels["."]
}

// locate descends to the zone answering n CDS authoritatively.
func (w *ds24Walker) locate(ctx context.Context, n dnsname.Name) ds24Found {
	level := w.start(n)
	for range len(n.Labels()) + 1 {
		if level.unreachable {
			break
		}
		found, next := w.ask(ctx, level, n)
		if next == nil {
			level.unreachable = found.kind == ds24Unreached
			return found
		}
		level = next
	}
	return ds24Found{kind: ds24Unreached, level: level}
}

// ask puts n CDS to the servers of level; next is set on a referral down the path.
func (w *ds24Walker) ask(ctx context.Context, level *ds24Level, n dnsname.Name) (ds24Found, *ds24Level) {
	for _, ns := range w.serversOf(ctx, level) {
		level.tried = appendDistinct(level.tried, ds24Endpoint(ns))
		resp := dnssec22Query(ctx, ns, n, "CDS")
		if cut, ok := ds24ReferralCut(resp); ok {
			if cut.Compare(n) == 0 {
				return ds24Found{kind: ds24AtCut, level: level}, nil
			}
			if ds24Below(cut, level.cut) && cut.IsInBailiwick(n) {
				return ds24Found{}, w.levelFromReferral(ctx, resp, cut, level)
			}
			continue
		}
		if resp.Msg == nil || !resp.AA() {
			continue
		}
		switch resp.Rcode() {
		case "NXDOMAIN":
			return ds24Found{kind: ds24Absent, level: level, server: ns}, nil
		case "NOERROR":
		default:
			continue
		}
		keyResp := dnssec22Query(ctx, ns, n, "CDNSKEY")
		if keyResp.Msg == nil || !keyResp.AA() || (keyResp.Rcode() != "NOERROR" && keyResp.Rcode() != "NXDOMAIN") {
			continue
		}
		found := ds24Found{kind: ds24Absent, level: level, server: ns, cdsResp: resp, cdnskeyResp: keyResp}
		found.cds = resp.GetRecordsForName("CDS", n, "answer")
		found.cdnskey = keyResp.GetRecordsForName("CDNSKEY", n, "answer")
		if len(found.cds) > 0 || len(found.cdnskey) > 0 {
			found.kind = ds24Signal
		}
		return found, nil
	}
	return ds24Found{kind: ds24Unreached, level: level}, nil
}

// ds24Signer returns the Signer's Name of the first RRSIG over a non-empty signaling RRset.
func ds24Signer(found ds24Found, n dnsname.Name) (dnsname.Name, bool) {
	for _, set := range []struct {
		resp   packet.Packet
		rrs    []dns.RR
		rrtype uint16
	}{{found.cdsResp, found.cds, dns.TypeCDS}, {found.cdnskeyResp, found.cdnskey, dns.TypeCDNSKEY}} {
		if len(set.rrs) == 0 {
			continue
		}
		if sigs := filterRRSIGByType(set.resp.GetRecordsForName("RRSIG", n, "answer"), set.rrtype); len(sigs) > 0 {
			return dnsname.New(sigs[0].SignerName), true
		}
	}
	return dnsname.Name{}, false
}

// signalZone returns the level of the signaling zone, a fault, or atCut.
func (w *ds24Walker) signalZone(ctx context.Context, n dnsname.Name, found ds24Found) (*ds24Level, *ds24Verdict, bool) {
	level := found.level
	signer, ok := ds24Signer(found, n)
	if !ok || !level.cut.IsInBailiwick(signer) || !signer.IsInBailiwick(n) || signer.Compare(level.cut) == 0 {
		return level, nil, false
	}
	if signer.Compare(n) == 0 {
		return nil, nil, true
	}
	z, fault := w.discover(ctx, level, signer, found.server)
	return z, fault, false
}

// discover links a zone cut s below from that no referral marked, by s DS.
func (w *ds24Walker) discover(ctx context.Context, from *ds24Level, s dnsname.Name, first nameserver.Nameserver) (*ds24Level, *ds24Verdict) {
	if known, ok := w.levels[s.StringLower()]; ok {
		return known, nil
	}
	cur := from
	for range len(s.Labels()) {
		var tried []logargs.Server
		var next *ds24Level
		for _, ns := range ds24FirstServer(w.serversOf(ctx, cur), first) {
			tried = append(tried, ds24Endpoint(ns))
			resp := dnssec22Query(ctx, ns, s, "DS")
			if cut, ok := ds24ReferralCut(resp); ok {
				if ds24Below(cut, cur.cut) && cut.IsInBailiwick(s) {
					next = w.levelFromReferral(ctx, resp, cut, cur)
					break
				}
				continue
			}
			if resp.Msg == nil || !resp.AA() {
				continue
			}
			switch resp.Rcode() {
			case "NXDOMAIN":
				return w.store(&ds24Level{cut: s, parent: cur, broken: true}), nil
			case "NOERROR":
				return w.levelFromAnswer(ctx, cur, s, first, resp)
			}
		}
		if next == nil {
			return nil, &ds24Verdict{status: ds24Unreachable, zone: cur.cut.String(), servers: tried}
		}
		if next.cut.Compare(s) == 0 {
			return next, nil
		}
		cur = next
	}
	return nil, &ds24Verdict{status: ds24Unreachable, zone: cur.cut.String()}
}

// levelFromAnswer builds the level of s from an authoritative answer to s DS.
func (w *ds24Walker) levelFromAnswer(ctx context.Context, cur *ds24Level, s dnsname.Name, first nameserver.Nameserver, resp packet.Packet) (*ds24Level, *ds24Verdict) {
	l := &ds24Level{cut: s, parent: cur, dsAt: packetTime(ctx, resp), resolved: true}
	l.servers = ds24FirstServer(w.serversOf(ctx, cur), first)
	l.ds = resp.GetRecordsForName("DS", s, "answer")
	l.dsSigs = filterRRSIGByType(resp.GetRecordsForName("RRSIG", s, "answer"), dns.TypeDS)
	if len(l.ds) > 0 && len(l.dsSigs) > 0 {
		signer := dnsname.New(l.dsSigs[0].SignerName)
		if ds24Below(signer, cur.cut) && ds24Below(s, signer) {
			parent, fault := w.discover(ctx, cur, signer, first)
			if fault != nil {
				return nil, fault
			}
			l.parent = parent
		}
	}
	return w.store(l), nil
}

// verify returns the memoized chain verdict of l, ancestors first.
func (w *ds24Walker) verify(ctx context.Context, l *ds24Level) ds24Verdict {
	if !l.verified {
		l.verdict = w.check(ctx, l)
		l.verified = true
	}
	return l.verdict
}

func (w *ds24Walker) check(ctx context.Context, l *ds24Level) ds24Verdict {
	if l.parent == nil {
		return w.keys(ctx, l, w.anchors)
	}
	parent := w.verify(ctx, l.parent)
	if parent.status != ds24Secure {
		return parent
	}
	zone := l.cut.String()
	if l.broken {
		return ds24Verdict{status: ds24Broken, zone: zone}
	}
	if len(l.ds) == 0 {
		return ds24Verdict{status: ds24Insecure, zone: zone}
	}
	sigs := ds24SignedBy(l.dsSigs, l.parent.cut)
	check := dnssec22VerifySigs(ctx, sigs, parent.keys, l.dsAt, func(*dns.RRSIG) []dns.RR { return l.ds })
	if status := ds24StatusOf(check); status != ds24Secure {
		return ds24Verdict{status: status, zone: zone}
	}
	return w.keys(ctx, l, l.ds)
}

// keys fetches the DNSKEY RRset of l and validates it against ds.
func (w *ds24Walker) keys(ctx context.Context, l *ds24Level, ds []dns.RR) ds24Verdict {
	zone := l.cut.String()
	var tried []logargs.Server
	for _, ns := range w.serversOf(ctx, l) {
		tried = append(tried, ds24Endpoint(ns))
		cut, answered := dnssec22ChildKeys(ctx, ns, l.cut, ds)
		if !answered {
			continue
		}
		switch cut.status {
		case dnssec22SecureCut:
			return ds24Verdict{status: ds24Secure, zone: zone, keys: cut.keys}
		case dnssec22Indeterminate:
			return ds24Verdict{status: ds24Indeterminate, zone: zone}
		}
		return ds24Verdict{status: ds24Broken, zone: zone}
	}
	return ds24Verdict{status: ds24Unreachable, zone: zone, servers: tried}
}

func ds24StatusOf(check dnssec22SigCheck) ds24Status {
	switch dnssec22CutFromCheck(check) {
	case dnssec22SecureCut:
		return ds24Secure
	case dnssec22Indeterminate:
		return ds24Indeterminate
	}
	return ds24Broken
}

// ds24SignedBy keeps the signatures whose Signer's Name is signer.
func ds24SignedBy(sigs []*dns.RRSIG, signer dnsname.Name) []*dns.RRSIG {
	var out []*dns.RRSIG
	for _, sig := range sigs {
		if dnsname.New(sig.SignerName).Compare(signer) == 0 {
			out = append(out, sig)
		}
	}
	return out
}

// ds24Apex is the apex view: the RRsets of each delegation server that answered, by type.
type ds24Apex map[uint16][][]dns.RR

// differs reports whether rrs differs from the apex RRset of any server.
func (a ds24Apex) differs(rrtype uint16, rrs []dns.RR) bool {
	for _, rrset := range a[rrtype] {
		if !dsboot.Equal(rrset, rrs) {
			return true
		}
	}
	return false
}

// ds24Domain is the outcome for the signaling name of one nameserver.
type ds24Domain struct {
	host      string
	name      string
	tooLong   bool
	kind      ds24Kind
	signaled  bool
	fault     *ds24Verdict
	zone      string
	unsigned  []string
	mismatch  []string
	validated bool
}

// evaluate locates n and validates its signaling records against the apex.
func (w *ds24Walker) evaluate(ctx context.Context, n dnsname.Name, apex ds24Apex) ds24Domain {
	d := ds24Domain{name: n.String()}
	found := w.locate(ctx, n)
	d.kind = found.kind
	switch found.kind {
	case ds24Unreached:
		d.fault = &ds24Verdict{status: ds24Unreachable, zone: found.level.cut.String(), servers: found.level.tried}
		return d
	case ds24Signal:
		d.signaled = true
	default:
		return d
	}
	level, fault, atCut := w.signalZone(ctx, n, found)
	switch {
	case atCut:
		d.kind = ds24AtCut
		return d
	case fault != nil:
		d.fault = fault
		return d
	}
	verdict := w.verify(ctx, level)
	if verdict.status != ds24Secure {
		d.fault = &verdict
		return d
	}
	d.zone = level.cut.String()
	indeterminate := false
	for _, set := range []struct {
		resp   packet.Packet
		rrs    []dns.RR
		rrtype uint16
	}{{found.cdsResp, found.cds, dns.TypeCDS}, {found.cdnskeyResp, found.cdnskey, dns.TypeCDNSKEY}} {
		qtype := dns.TypeToString[set.rrtype]
		if len(set.rrs) > 0 {
			sigs := ds24SignedBy(filterRRSIGByType(set.resp.GetRecordsForName("RRSIG", n, "answer"), set.rrtype), level.cut)
			rrs := set.rrs
			switch ds24StatusOf(dnssec22VerifySigs(ctx, sigs, verdict.keys, packetTime(ctx, set.resp), func(*dns.RRSIG) []dns.RR { return rrs })) {
			case ds24Broken:
				d.unsigned = append(d.unsigned, qtype)
				continue
			case ds24Indeterminate:
				indeterminate = true
			}
		}
		if apex.differs(set.rrtype, set.rrs) {
			d.mismatch = append(d.mismatch, qtype)
		}
	}
	d.validated = !indeterminate && len(d.unsigned) == 0 && len(d.mismatch) == 0
	return d
}

// ds24ParentDS returns the parent servers holding a DS for the zone, fake data first.
func ds24ParentDS(ctx context.Context, z *zone.Zone, testcase string) ([]logargs.Server, []*logger.Entry, error) {
	var held []logargs.Server
	if fakeParents, err := parentApexNameservers(ctx, z); err == nil {
		for _, ns := range fakeParents {
			if len(ns.FakeDSRecords(z.Name.String())) > 0 {
				held = append(held, ds24Endpoint(ns))
			}
		}
	}
	if len(held) > 0 {
		return held, nil, nil
	}
	parentNS, err := parentNameservers(ctx, z)
	if err != nil {
		return nil, nil, err
	}
	groups := nameserversByIP(parentNS)
	holds := make([]bool, len(groups))
	tasks := make([]runner.Task, len(groups))
	for i, group := range groups {
		tasks[i] = func(ctx context.Context, log *logger.Logger) error {
			buf := testlogger.Wrap(log, moduleName, testcase)
			if disabled, err := ipDisabledMessageWithLogger(ctx, buf, group[0], "DS"); err != nil || disabled {
				return err
			}
			resp := dnssec22Query(ctx, group[0], z.Name, "DS")
			holds[i] = resp.Msg != nil && resp.AA() && resp.Rcode() == "NOERROR" && len(resp.GetRecordsForName("DS", z.Name, "answer")) > 0
			return nil
		}
	}
	entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: profile.FromContext(ctx).Resolver.Defaults.Parallel, CancelOnError: false})
	for i, group := range groups {
		if holds[i] {
			held = append(held, dnssec22Endpoints(group)...)
		}
	}
	return held, entries, err
}

// ds24ApexServer is what one delegation server returned at the apex.
type ds24ApexServer struct {
	servers   []logargs.Server
	asked     bool
	cdsOK     bool
	cdnskeyOK bool
	cds       []dns.RR
	cdnskey   []dns.RR
}

// ds24ApexView asks each delegation server, by IP, for the apex CDS and CDNSKEY.
func ds24ApexView(ctx context.Context, z *zone.Zone, testcase string) ([]ds24ApexServer, []*logger.Entry, error) {
	glue, err := glueNameservers(ctx, z)
	if err != nil {
		return nil, nil, err
	}
	groups := nameserversByIP(glue)
	outcomes := make([]ds24ApexServer, len(groups))
	tasks := make([]runner.Task, len(groups))
	for i, group := range groups {
		tasks[i] = func(ctx context.Context, log *logger.Logger) error {
			buf := testlogger.Wrap(log, moduleName, testcase)
			outcome := ds24ApexServer{servers: dnssec22Endpoints(group)}
			if disabled, err := ipDisabledMessageWithLogger(ctx, buf, group[0], "CDS", "CDNSKEY"); err != nil || disabled {
				outcomes[i] = outcome
				return err
			}
			outcome.asked = true
			cdsResp := dnssec22Query(ctx, group[0], z.Name, "CDS")
			if cdsResp.Msg != nil && cdsResp.AA() && cdsResp.Rcode() == "NOERROR" {
				outcome.cdsOK = true
				outcome.cds = cdsResp.GetRecordsForName("CDS", z.Name, "answer")
			}
			keyResp := dnssec22Query(ctx, group[0], z.Name, "CDNSKEY")
			if keyResp.Msg != nil && keyResp.AA() && keyResp.Rcode() == "NOERROR" {
				outcome.cdnskeyOK = true
				outcome.cdnskey = keyResp.GetRecordsForName("CDNSKEY", z.Name, "answer")
			}
			outcomes[i] = outcome
			return nil
		}
	}
	entries, err := runner.Run(ctx, tasks, runner.Options{Parallel: profile.FromContext(ctx).Resolver.Defaults.Parallel, CancelOnError: false})
	return outcomes, entries, err
}

// DNSSEC24 runs the DNSSEC24 test case.
func DNSSEC24(ctx context.Context, z *zone.Zone) ([]*logger.Entry, error) {
	const testcase = "DNSSEC24"
	ctx = withRunScope(ctx, testcase, z.Name)
	var results []*logger.Entry

	if err := appendLog(ctx, &results, testcase, "TEST_CASE_START", map[string]any{"testcase": testcase}); err != nil {
		return results, err
	}
	end := func() ([]*logger.Entry, error) {
		return results, appendLog(ctx, &results, testcase, "TEST_CASE_END", map[string]any{"testcase": testcase})
	}

	held, entries, err := ds24ParentDS(ctx, z, testcase)
	results = append(results, entries...)
	if err != nil {
		return results, err
	}
	if len(held) > 0 {
		args := map[string]any{}
		setTypedServersFromEndpoints(args, held)
		if err := appendLog(ctx, &results, testcase, "DS24_DELEGATION_SECURE", args); err != nil {
			return results, err
		}
		return end()
	}

	view, entries, err := ds24ApexView(ctx, z, testcase)
	results = append(results, entries...)
	if err != nil {
		return results, err
	}
	apex := ds24Apex{}
	var unavailable []logargs.Server
	var cds, cdnskey []dns.RR
	for _, server := range view {
		if !server.asked {
			continue
		}
		if !server.cdsOK || !server.cdnskeyOK {
			unavailable = append(unavailable, server.servers...)
		}
		if server.cdsOK {
			apex[dns.TypeCDS] = append(apex[dns.TypeCDS], server.cds)
		}
		if server.cdnskeyOK {
			apex[dns.TypeCDNSKEY] = append(apex[dns.TypeCDNSKEY], server.cdnskey)
		}
		cds = append(cds, server.cds...)
		cdnskey = append(cdnskey, server.cdnskey...)
	}
	if len(cds)+len(cdnskey) == 0 {
		if err := appendLog(ctx, &results, testcase, "DS24_NO_CDS_CDNSKEY", map[string]any{}); err != nil {
			return results, err
		}
		return end()
	}
	if !dsboot.RequestsDS(cds, cdnskey) {
		if err := appendLog(ctx, &results, testcase, "DS24_DELETE_REQUESTED", map[string]any{}); err != nil {
			return results, err
		}
		return end()
	}
	if len(unavailable) > 0 {
		args := map[string]any{}
		setTypedServersFromEndpoints(args, unavailable)
		if err := appendLog(ctx, &results, testcase, "DS24_APEX_UNAVAILABLE", args); err != nil {
			return results, err
		}
	}

	nsNames, err := delegationNSNames(ctx, z)
	if err != nil {
		return results, err
	}
	var all []string
	for _, name := range nsNames {
		if host := name.StringLower(); !slices.Contains(all, host) {
			all = append(all, host)
		}
	}
	hosts := dsboot.SignalingHosts(z.Name, nsNames)
	if len(hosts) == 0 {
		args := map[string]any{}
		setTypedServersFromNames(args, all)
		if err := appendLog(ctx, &results, testcase, "DS24_ONLY_IN_DOMAIN_NS", args); err != nil {
			return results, err
		}
		return end()
	}

	walker := newDS24Walker(ctx, z.Recursor(), rootTrustAnchors())
	ready := len(unavailable) == 0
	signaled := false
	var absent []ds24Domain
	for _, host := range hosts {
		name, ok := dsboot.SignalName(z.Name, host)
		domain := ds24Domain{host: host.String(), name: name.String(), tooLong: !ok}
		if ok {
			domain = walker.evaluate(ctx, name, apex)
			domain.host = host.String()
		}
		ready = ready && domain.validated
		signaled = signaled || domain.signaled
		if err := ds24Emit(ctx, &results, testcase, domain, &absent); err != nil {
			return results, err
		}
	}

	if signaled {
		for _, domain := range absent {
			if err := appendLog(ctx, &results, testcase, "DS24_SIGNAL_MISSING", map[string]any{"ns": domain.host, "query_name": domain.name}); err != nil {
				return results, err
			}
		}
	} else if len(absent) > 0 {
		var names []string
		for _, domain := range absent {
			names = append(names, domain.host)
		}
		args := map[string]any{}
		setTypedServersFromNames(args, names)
		if err := appendLog(ctx, &results, testcase, "DS24_NO_SIGNAL", args); err != nil {
			return results, err
		}
	}
	if ready {
		if err := appendLog(ctx, &results, testcase, "DS24_BOOTSTRAP_READY", map[string]any{}); err != nil {
			return results, err
		}
	}
	return end()
}

// ds24Emit logs the verdict of one signaling name; absent names are collected.
func ds24Emit(ctx context.Context, results *[]*logger.Entry, testcase string, d ds24Domain, absent *[]ds24Domain) error {
	switch {
	case d.tooLong:
		return appendLog(ctx, results, testcase, "DS24_SIGNAL_NAME_TOO_LONG", map[string]any{"ns": d.host, "query_name": d.name})
	case d.kind == ds24AtCut:
		return appendLog(ctx, results, testcase, "DS24_SIGNAL_AT_ZONE_CUT", map[string]any{"ns": d.host, "query_name": d.name})
	case d.kind == ds24Absent:
		*absent = append(*absent, d)
		return nil
	case d.fault != nil:
		switch d.fault.status {
		case ds24Insecure:
			return appendLog(ctx, results, testcase, "DS24_SIGNAL_ZONE_INSECURE", map[string]any{"ns": d.host, "zone": d.fault.zone})
		case ds24Broken:
			return appendLog(ctx, results, testcase, "DS24_SIGNAL_CHAIN_BROKEN", map[string]any{"ns": d.host, "zone": d.fault.zone})
		case ds24Unreachable:
			args := map[string]any{"ns": d.host, "zone": d.fault.zone}
			setTypedServersFromEndpoints(args, d.fault.servers)
			return appendLog(ctx, results, testcase, "DS24_SIGNAL_ZONE_UNREACHABLE", args)
		}
		return nil
	}
	for _, qtype := range d.unsigned {
		if err := appendLog(ctx, results, testcase, "DS24_SIGNAL_UNSIGNED", map[string]any{"ns": d.host, "query_name": d.name, "query_type": qtype, "zone": d.zone}); err != nil {
			return err
		}
	}
	for _, qtype := range d.mismatch {
		if err := appendLog(ctx, results, testcase, "DS24_SIGNAL_MISMATCH", map[string]any{"ns": d.host, "query_name": d.name, "query_type": qtype}); err != nil {
			return err
		}
	}
	if d.validated {
		return appendLog(ctx, results, testcase, "DS24_SIGNAL_VALIDATED", map[string]any{"ns": d.host, "query_name": d.name, "zone": d.zone})
	}
	return nil
}

func algoPropertyFor(algo uint8) algoProperty {
	if prop, ok := algoProperties[algo]; ok {
		return prop
	}
	switch {
	case algo >= 20 && algo <= 22:
		return algoProperty{description: "Unassigned", mnemonic: "UNASSIGNED"}
	case algo >= 24 && algo <= 122:
		return algoProperty{description: "Unassigned", mnemonic: "UNASSIGNED"}
	case algo >= 123 && algo <= 251:
		return algoProperty{description: "Reserved", mnemonic: "RESERVED"}
	default:
		return algoProperty{description: "Reserved", mnemonic: "RESERVED"}
	}
}
