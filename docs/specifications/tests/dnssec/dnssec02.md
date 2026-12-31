# DNSSEC02

Status: Final

## Purpose
- Verify that DS records found at the parent delegation match usable DNSKEYs in the child zone and that matching DNSKEYs can validate DNSKEY RRset signatures.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - Parent nameserver names/IPs from [`ParentNameservers`](../../nameserver-resolution.md#parentnameservers).
  - Child nameserver sets from [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers) and [`ApexNameservers`](../../nameserver-resolution.md#apexnameservers).
  - Parent DS responses and child DNSKEY/RRSIG responses.
- Profile/config knobs that affect behavior:
  - `net.ipv4` and `net.ipv6`: disabled transports are skipped with transport debug tags.
  - `resolver.defaults.parallel`: parallel parent and child query execution fanout.

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Collect DS records from parent nameservers:
   - Query each unique parent nameserver IP in parallel.
   - If transport is disabled, emit `IPV4_DISABLED` or `IPV6_DISABLED` for query type `DS` and skip.
   - Accept response only if DNSSEC response shape passes (`NOERROR`, `OPT`, `DO`, `AA`) and at least one DS record matches child zone owner name.
   - Add unique DS RDATA values to DS record set.
3. If DS record set is empty, emit `TEST_CASE_END` and stop.
4. Build child nameserver set from the union of [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers) and [`ApexNameservers`](../../nameserver-resolution.md#apexnameservers) (deduplicated by `ns.String()`), then deduplicate by IP.
5. For each unique child nameserver IP (parallelized):
   - If transport is disabled, emit `IPV4_DISABLED` or `IPV6_DISABLED` for query type `DNSKEY` and skip.
   - Query DNSKEY with DNSSEC enabled.
   - Require `NOERROR`, `OPT`, `DO`, `AA`, the TC flag clear, and at least one DNSKEY at child apex; otherwise skip. A truncated answer is a partial RRset, whichever transport delivered it.
   - Mark nameserver as responding.
   - For each DS record:
     - Find DNSKEY candidates by keytag and select a matching candidate (digest-checked when digest type is supported).
     - A keytag candidate whose DNSKEY algorithm differs from the DS algorithm field is never a match: add keytag/ns with both algorithm values to `DS02_DS_ALGO_DNSKEY_MISMATCH` and skip the candidate. This applies on both the supported-digest and unsupported-digest branches (RFC 4035 section 5.2 requires the DS algorithm field to equal the DNSKEY algorithm).
     - If no DNSKEY by keytag exists, add keytag/ns to `DS02_NO_DNSKEY_FOR_DS`.
     - If DNSKEY exists but DS digest check fails, add keytag/ns to `DS02_NO_MATCH_DS_DNSKEY`.
     - If DNSKEY has no ZONE flag, add keytag/ns to `DS02_DNSKEY_NOT_FOR_ZONE_SIGNING` and stop processing that DS.
     - If DNSKEY has no SEP flag, add keytag/ns to `DS02_DNSKEY_NOT_SEP`.
     - Track DNSKEY as DS-matching candidate for signature checks.
   - For each DS-matching DNSKEY:
     - Find DNSKEY-covering RRSIG by keytag and algorithm and verify against DNSKEY.
     - Missing/invalid match contributes `DS02_NO_MATCHING_DNSKEY_RRSIG`.
     - Unsupported verification algorithm contributes `DS02_ALGO_NOT_SUPPORTED_BY_ZM`. The key is then indeterminate and does not contribute `DS02_NO_MATCHING_DNSKEY_RRSIG`, unless another RRSIG by it is invalid.
     - Signature verification failure contributes `DS02_RRSIG_NOT_VALID_BY_DNSKEY`.
     - Successful verification marks nameserver as having an RRSIG match for DS.
6. Emit accumulated per-keytag findings (`DS02_*`) with merged `addresses`.
7. Emit per-nameserver summary:
   - `DS02_NO_VALID_DNSKEY_FOR_ANY_DS` for responding nameservers with no DS-matching DNSKEY.
   - Else `DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS` for responding nameservers with DS-matching DNSKEY but no validating RRSIG from those keys, except where every key without one is indeterminate.
8. For each DS-linked DNSKEY keytag whose RRSIG validated, emit `DS02_MATCH_DS_DNSKEY` with that keytag and the IPs where it validated. A keytag that failed on every nameserver is never reported as a match.
9. Emit `TEST_CASE_END`.

### Parent DS Collection (steps 2-4)

{{% expand "Show diagram" %}}
```
parentNS = ParentNameservers

For each unique parent NS IP (parallel; fan-out = resolver.defaults.parallel):

   transport disabled for DS    -> IPV4_DISABLED / IPV6_DISABLED, skip
   query DS at z.Name, DNSSEC=on
    +- resp.Msg == nil / RCODE != NOERROR / no EDNS / !DO / !AA  -> skip
    +- no DS records for z.Name in answer                        -> skip
    +- otherwise                                                 -> add DS rdata
                                                                    to dsRecords
                                                                    (dedupe by rdata)

After all tasks:
  len(dsRecords) == 0 -> emit TEST_CASE_END and stop
                         (no further DS02_* findings)
```
{{% /expand %}}

### Per-Child DNSKEY Match and RRSIG Verify (steps 5-8)

{{% expand "Show diagram" %}}
```
child set = GlueNameservers ++ ApexNameservers; dedupe by ns.String(), then by IP

For each unique child NS IP (parallel; fan-out = resolver.defaults.parallel):

   transport disabled for DNSKEY -> IPV4_DISABLED / IPV6_DISABLED, skip
   query DNSKEY at z.Name, DNSSEC=on
    +- resp.Msg == nil / RCODE != NOERROR / no EDNS / !DO / !AA  -> skip
    +- TC set (over UDP or TCP)                                  -> skip
    +- no DNSKEY at z.Name in answer                             -> skip
    +- no records parse as *dns.DNSKEY                           -> skip
    +- otherwise                                                 -> mark responding

   For each DS in dsRecords:
     matchingKeytagDNSKEYs = DNSKEYs with key.KeyTag() == ds.KeyTag
     scan matchingKeytagDNSKEYs:
        ds.Algorithm != key.Algorithm
           -> dsAlgoMismatch[ds.KeyTag][ds.Algorithm/key.Algorithm], skip candidate
        digest supported AND key.ToDS(ds.DigestType).Digest == ds.Digest
           -> matchingDNSKEY, matchDSDNSKEY = true
        digest unsupported
           -> matchingDNSKEY, matchDSDNSKEY = true
     no match found but matchingKeytagDNSKEYs non-empty
        -> matchingDNSKEY = matchingKeytagDNSKEYs[0]

     matchingDNSKEY == nil                          -> noDNSKEYForDS[ds.KeyTag]
                                                      continue to next DS
     !matchDSDNSKEY                                 -> noMatchDSDNSKEY[ds.KeyTag]
     !FlagZONE                                      -> dnskeyNotForZoneSigning[ds.KeyTag]
                                                      continue to next DS
     !FlagSEP                                       -> dnskeyNotSEP[ds.KeyTag]
     mark hasDNSKEYMatchDS for this NS;
     record dnskey keytag for RRSIG checks

   For each DNSKEY in dnskeyMatchingDS (keytag from key.KeyTag()):
     matchingRRSIG = RRSIGs over DNSKEY rrset with same keytag and algorithm
     verify each; classify:
       err == ErrAlg  -> algoNotSupportedByZM[keytag][algo]
       other error    -> rrsigNotValidByDNSKEY[keytag, reason]
       success        -> foundMatch
     success           -> rrsigMatchDS[keytag] for this NS
     only ErrAlg or an unsupported RSA exponent
                       -> indeterminate, no failure for this key
     otherwise         -> noMatchingDNSKEYRRSIG[keytag]

Aggregation:
  per keytag per category, emit a tag with merged child NS IP list:
    DS02_NO_DNSKEY_FOR_DS, DS02_NO_MATCH_DS_DNSKEY,
    DS02_DNSKEY_NOT_FOR_ZONE_SIGNING, DS02_DNSKEY_NOT_SEP,
    DS02_NO_MATCHING_DNSKEY_RRSIG
  per (keytag, reason):
    DS02_RRSIG_NOT_VALID_BY_DNSKEY (keytag, reason, addresses)
  per (keytag, algo):
    DS02_ALGO_NOT_SUPPORTED_BY_ZM (algo_num, algo_mnemo)
  per (keytag, ds algo, dnskey algo):
    DS02_DS_ALGO_DNSKEY_MISMATCH (keytag, ds_key_algo_num, ds_key_algo_mnemo,
                                  algo_num, algo_mnemo, addresses)

  nsDNSKEY  = responding child NS without DS-matching DNSKEY
  nsRRSIG   = responding child NS without RRSIG match for any DS-matching DNSKEY,
              not counting NS where every such DNSKEY is indeterminate
  nsDNSKEY non-empty -> DS02_NO_VALID_DNSKEY_FOR_ANY_DS (addresses)
  else nsRRSIG non-empty -> DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS (addresses)

  per keytag in rrsigMatchDS -> DS02_MATCH_DS_DNSKEY (keytag, addresses)

emit TEST_CASE_END
```
{{% /expand %}}

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `DS02_ALGO_NOT_SUPPORTED_BY_ZM` | DNSKEY RRSIG verification requires an unsupported algorithm for this build/runtime. |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | A DNSKEY matches the DS keytag but the DS algorithm field differs from the DNSKEY algorithm; validating resolvers ignore such a DS record. |
| `DS02_MATCH_DS_DNSKEY` | A DS-matching DNSKEY validates the DNSKEY RRset; emitted once per such keytag. |
| `DS02_DNSKEY_NOT_FOR_ZONE_SIGNING` | DS-matching DNSKEY is found but lacks ZONE flag (RFC 4034 section 5.2). |
| `DS02_DNSKEY_NOT_SEP` | DS-matching DNSKEY is found but lacks SEP flag (RFC 6781 section 3.2.3). |
| `DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS` | Nameserver has DS-matching DNSKEY(s), but no validating DNSKEY RRSIG from those keys (RFC 4035 section 5.2). |
| `DS02_NO_DNSKEY_FOR_DS` | No DNSKEY with matching keytag exists for DS record (RFC 4035 section 2.4). |
| `DS02_NO_MATCHING_DNSKEY_RRSIG` | No valid DNSKEY-covering RRSIG could be matched to a DS-matching DNSKEY (RFC 4035 section 2.4). |
| `DS02_NO_MATCH_DS_DNSKEY` | DNSKEY keytag match exists but DS digest/algorithm does not match DNSKEY data (RFC 4034 section 5.1.4). |
| `DS02_NO_VALID_DNSKEY_FOR_ANY_DS` | Responding child nameserver has no valid DS-matching DNSKEY for any DS (RFC 4035 section 5.2). |
| `DS02_RRSIG_NOT_VALID_BY_DNSKEY` | Candidate DNSKEY RRSIG was present but failed verification with matching DNSKEY (RFC 4035 section 5.3.3). |
| `DS02_RSA_EXPONENT_UNSUPPORTED` | Candidate DNSKEY RRSIG could not be checked only because the matching DS-linked DNSKEY is an RSA key whose public exponent exceeds what the local verifier supports (more than 64 bits). |
| `IPV4_DISABLED` | IPv4 transport is disabled for a queried nameserver (`DS` or `DNSKEY`). |
| `IPV6_DISABLED` | IPv6 transport is disabled for a queried nameserver (`DS` or `DNSKEY`). |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `DS02_ALGO_NOT_SUPPORTED_BY_ZM` | `keytag` | `int` | DNSKEY keytag associated with unsupported signature algorithm. |
| `DS02_ALGO_NOT_SUPPORTED_BY_ZM` | `algo_num` | `int` | DNSSEC algorithm number that verification cannot process. |
| `DS02_ALGO_NOT_SUPPORTED_BY_ZM` | `algo_mnemo` | `string` | DNSSEC algorithm mnemonic string. |
| `DS02_ALGO_NOT_SUPPORTED_BY_ZM` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | `keytag` | `int` | DS keytag whose DS algorithm field disagrees with the DNSKEY algorithm. |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | `ds_key_algo_num` | `int` | Algorithm field value from the DS RDATA. |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | `ds_key_algo_mnemo` | `string` | DNSSEC algorithm mnemonic for the DS algorithm field value. |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | `algo_num` | `int` | Algorithm of the keytag-matching DNSKEY record. |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | `algo_mnemo` | `string` | DNSSEC algorithm mnemonic for the DNSKEY algorithm. |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_DNSKEY_NOT_FOR_ZONE_SIGNING` | `keytag` | `int` | DS/DNSKEY keytag lacking ZONE bit. |
| `DS02_DNSKEY_NOT_FOR_ZONE_SIGNING` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_DNSKEY_NOT_SEP` | `keytag` | `int` | DS/DNSKEY keytag lacking SEP bit. |
| `DS02_DNSKEY_NOT_SEP` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_MATCH_DS_DNSKEY` | `keytag` | `int` | DS-matching DNSKEY keytag whose RRSIG over the DNSKEY RRset validates. |
| `DS02_MATCH_DS_DNSKEY` | `addresses` | `array<string>` | Structured child nameserver IP list with DS-matching DNSKEY and valid RRSIG. |
| `DS02_NO_DNSKEY_FOR_DS` | `keytag` | `int` | DS keytag for which no DNSKEY was found. |
| `DS02_NO_DNSKEY_FOR_DS` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_NO_MATCHING_DNSKEY_RRSIG` | `keytag` | `int` | DS-matching DNSKEY keytag lacking a validating DNSKEY RRSIG. |
| `DS02_NO_MATCHING_DNSKEY_RRSIG` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_NO_MATCH_DS_DNSKEY` | `keytag` | `int` | DS keytag whose DS digest/algorithm did not match DNSKEY data. |
| `DS02_NO_MATCH_DS_DNSKEY` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_NO_VALID_DNSKEY_FOR_ANY_DS` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_RRSIG_NOT_VALID_BY_DNSKEY` | `keytag` | `int` | Keytag from DNSKEY RRSIG verification failure. |
| `DS02_RRSIG_NOT_VALID_BY_DNSKEY` | `reason` | `string` | `labels` when the Labels field does not fit the owner and Signer's Name, `signature` otherwise (Implementation Notes). |
| `DS02_RRSIG_NOT_VALID_BY_DNSKEY` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS02_RSA_EXPONENT_UNSUPPORTED` | `keytag` | `int` | DS-linked DNSKEY keytag whose RSA public exponent the local verifier cannot use. |
| `DS02_RSA_EXPONENT_UNSUPPORTED` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `IPV4_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv4. |
| `IPV4_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV4_DISABLED` | `query_type` | `string` | Query type skipped (`DS` or `DNSKEY`). |
| `IPV6_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv6. |
| `IPV6_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV6_DISABLED` | `query_type` | `string` | Query type skipped (`DS` or `DNSKEY`). |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`DNSSEC02`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`DNSSEC02`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `DS02_ALGO_NOT_SUPPORTED_BY_ZM` | `NOTICE` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_DS_ALGO_DNSKEY_MISMATCH` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_DNSKEY_NOT_FOR_ZONE_SIGNING` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_DNSKEY_NOT_SEP` | `NOTICE` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_MATCH_DS_DNSKEY` | `INFO` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_NO_DNSKEY_FOR_DS` | `WARNING` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_NO_MATCHING_DNSKEY_RRSIG` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_NO_MATCH_DS_DNSKEY` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_NO_VALID_DNSKEY_FOR_ANY_DS` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_RRSIG_NOT_VALID_BY_DNSKEY` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS02_RSA_EXPONENT_UNSUPPORTED` | `NOTICE` | Default from `share/profile.json` (`test_levels.DNSSEC`); carries zero score penalty (`scoring` `TagPenalties`). |
| `IPV4_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `IPV6_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.DNSSEC`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: explicitly describes a dedicated undelegated DS input branch in testcase flow. Gonemaster: `DNSSEC02` implementation uses parent DS discovery path directly and has no separate testcase-local undelegated DS branch.
  - Upstream: does not explicitly specify testcase boundary and per-query transport debug emissions in this testcase summary. Gonemaster: emits `TEST_CASE_START`, `TEST_CASE_END`, `IPV4_DISABLED`, and `IPV6_DISABLED`.
  - Upstream: emits `DS02_MATCH_DS_DNSKEY` once for the zone, without naming a key. Gonemaster: emits it once per DS-linked keytag whose RRSIG validates and names that keytag, so a zone where one DS names a validating key and another names a key that signs nothing does not read as an all-clear.
  - Upstream: emits `DS02_NO_MATCHING_DNSKEY_RRSIG` at `WARNING`. Gonemaster: emits it at `ERROR`, because RFC 4035 section 2.2 requires the apex DNSKEY RRset to be signed by each algorithm in the parent DS RRset, and a validator that implements the referenced algorithm answers SERVFAIL for a zone that omits those signatures. See `DIV-DS02-RRSIG-SEVERITY`.
- Potential upstream report:
  - `yes`

## Edge Cases And Limitations
- If parent DS discovery yields no DS records, testcase stops after boundary tags and emits no DS02 findings.
- Child nameservers are deduplicated by IP before DNSKEY checks, so repeated names on one IP collapse into one probe context.
- A DNSKEY answer with the TC flag set is skipped, including one received over TCP after the transport fell back from a truncated UDP answer. The nameserver is not marked responding and contributes to no `DS02_*` finding, so a missing RRSIG in a partial RRset is never reported as `DS02_NO_MATCHING_DNSKEY_RRSIG`. Connectivity05 reports the truncated TCP answer as `CN05_TCP_ANSWER_TRUNCATED`.
- `DS02_NO_VALID_DNSKEY_FOR_ANY_DS` and `DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS` are mutually exclusive by implementation (`else if` branch).
- A zone whose DS RRset names one key that signs the DNSKEY RRset and one that does not gets `DS02_NO_MATCHING_DNSKEY_RRSIG` for the second keytag and `DS02_MATCH_DS_DNSKEY` for the first. The two findings name different keytags and both hold.
- DS algorithm field mismatch: a DS whose algorithm field differs from the keytag-matching DNSKEY algorithm never counts as a match. A zone whose only DS has a mismatched algorithm therefore gets both `DS02_DS_ALGO_DNSKEY_MISMATCH` and the summary `DS02_NO_VALID_DNSKEY_FOR_ANY_DS`; a zone with an additional correct DS keeps `DS02_MATCH_DS_DNSKEY` alongside the mismatch tag. The keytag-fallback selection of the candidate for the ZONE/SEP flag checks is unaffected.
- Large RSA public exponent handling: an RSA DNSKEY the DNS library refuses (an exponent of more than 4 bytes or greater than 2^31-1, as with the `.lv` KSK and its exponent of 2^32+1, which RFC 3110 section 2 permits up to 4096 bits, or a leading zero byte in the exponent or modulus, which RFC 3110 section 2 prohibits) is verified by gonemaster's own RSA path instead, so its RRSIGs pass or fail like any other. Only when the exponent exceeds 64 bits, a ceiling most validators share, is the finding reclassified from the `ERROR` `DS02_RRSIG_NOT_VALID_BY_DNSKEY` to the `NOTICE` `DS02_RSA_EXPONENT_UNSUPPORTED`. Such a key is treated as indeterminate rather than failed: it does not raise `DS02_NO_MATCHING_DNSKEY_RRSIG`, and when it is the sole reason a nameserver has no validating DS-linked key, `DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS` is suppressed.
- An algorithm the engine cannot verify (`DS02_ALGO_NOT_SUPPORTED_BY_ZM`) leaves the key indeterminate in the same way: the signature was not checked, so neither `DS02_NO_MATCHING_DNSKEY_RRSIG` nor `DS02_DNSKEY_NOT_SIGNED_BY_ANY_DS` is raised for it. An RRSIG outside its validity period is still `DS02_RRSIG_NOT_VALID_BY_DNSKEY`. DNSSEC05 reports the algorithm itself.
- The key tag of an algorithm 1 (RSA/MD5) DNSKEY is taken from the modulus (RFC 4034 Appendix B.1).
- An RRSIG past the first 8 over its RRset is not considered, and a DNSKEY past the first 4 with the key tag and algorithm of an RRSIG is not tried. A zone whose only valid signature or only verifying key lies past a cut is reported from what was considered: a DS-matched DNSKEY without a verifying RRSIG yields `DS02_NO_MATCHING_DNSKEY_RRSIG`, and an RRSIG that fails `DS02_RRSIG_NOT_VALID_BY_DNSKEY`.

## Implementation Notes
- RRSIG verification is bounded: at most 8 RRSIGs over one RRset are considered, and at most 4 DNSKEYs with the key tag and algorithm of an RRSIG are tried for it, each in response order. RFC 4035 section 5.3.1 requires trying every DNSKEY that matches an RRSIG; a key tag is not a unique identifier (RFC 4034 Appendix B), so a zone chooses how many keys match, and the caps depart from that requirement. A cut logs `LIMIT_REACHED` with `bound` `rrsigs_per_rrset` or `keys_per_tag`, once per testcase ([DNSSEC Limits](../../nameserver-resolution.md#dnssec-limits)). Each RRSIG is verified over one copy of the RRset, with the Signer's Name in canonical form (RFC 4034 section 3.1.8.1). An RRSIG does not verify when its Labels field exceeds the label count of the RRset owner (RFC 4035 section 5.3.1). It also fails when the owner name rebuilt from that field (RFC 4035 section 5.3.2) is not at or below the Signer's Name, or is the Signer's Name but differs from the RRset owner. `DS02_RRSIG_NOT_VALID_BY_DNSKEY` carries `reason` `labels` for such an RRSIG and `signature` for any other failure, one finding per key tag and reason.
