# DNSSEC09

Status: Final

## Purpose
- Verify that SOA responses are signed and that SOA RRSIG records are time-valid, algorithm-supported, and cryptographically matched by DNSKEY records from the same nameserver.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - Child nameserver sets from [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers) and [`ApexNameservers`](../../nameserver-resolution.md#apexnameservers).
  - DNSKEY and SOA responses with DNSSEC enabled from child nameservers.
- Profile/config knobs that affect behavior:
  - `net.ipv4` and `net.ipv6`: disabled transports are skipped with transport debug tags.
  - `resolver.defaults.parallel`: parallel nameserver execution fanout.

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Build nameserver set from the union of [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers) and [`ApexNameservers`](../../nameserver-resolution.md#apexnameservers) (deduplicated by `ns.String()`), then deduplicate by IP.
3. For each unique nameserver IP (parallelized):
   - If transport is disabled, emit `IPV4_DISABLED` or `IPV6_DISABLED` for query type `DNSKEY` and skip.
   - Query `DNSKEY` at child apex with DNSSEC enabled.
   - Skip nameserver if response is absent, non-`NOERROR`, non-`AA`, or has no apex DNSKEY records.
   - Query `SOA` at child apex with DNSSEC enabled over UDP (`UseVC=false`).
   - Skip nameserver if response is absent, non-`NOERROR`, non-`AA`, or has no apex SOA records.
   - If answer section has no `RRSIG`, mark nameserver for `DS09_MISSING_RRSIG_IN_RESPONSE`.
   - Else, for each answer-section RRSIG:
     - If inception is after test time, mark `DS09_SOA_RRSIG_NOT_YET_VALID` by keytag.
     - Else if expiration is before test time, mark `DS09_SOA_RRSIG_EXPIRED` by keytag.
     - Else if algorithm is unsupported, mark `DS09_ALGO_NOT_SUPPORTED_BY_ZM` by keytag+algo.
     - Else find DNSKEY records matching the RRSIG keytag and algorithm:
       - If none found, mark `DS09_NO_MATCHING_DNSKEY`.
       - Else verify signature over SOA RRset; if no candidate validates, mark `DS09_RRSIG_NOT_VALID_BY_DNSKEY`.
4. Emit accumulated DS09 findings grouped by keytag/algo as applicable.
5. Collect nameserver IPs that had RRSIGs and emitted no DS09 failure; if non-empty emit `DS09_SOA_RRSIG_VALID`.
6. Emit `TEST_CASE_END`.

### Per-NS SOA RRSIG Verification (steps 2-6)

{{% expand "Show diagram" %}}
```
child set = GlueNameservers ++ ApexNameservers; dedupe by IP

For each unique child NS IP (parallel; fan-out = resolver.defaults.parallel):

   transport disabled for DNSKEY -> IPV4_DISABLED / IPV6_DISABLED, skip
   query DNSKEY at z.Name, DNSSEC=on
    +- resp.Msg == nil / RCODE != NOERROR / !AA  -> skip
    +- no apex DNSKEY in answer                  -> skip
   query SOA at z.Name, DNSSEC=on, UseVC=false
    +- resp.Msg == nil / RCODE != NOERROR / !AA  -> skip
    +- no apex SOA in answer                     -> skip
    +- no RRSIG records in SOA answer            -> missingRRSIG[ns]
    +- otherwise, for each RRSIG in SOA answer
      (now = packetTime(dnskeyResp); per-sig keyed by sig.KeyTag):
         sig.Inception > now    -> soaRRSIGNotYetValid[keytag][ns]
         sig.Expiration < now   -> soaRRSIGExpired[keytag][ns]
         algorithm unsupported  -> algoNotSupportedByZM[keytag][algo][ns]
         no DNSKEY with that keytag and algorithm in answer
                                -> noMatchingDNSKEY[keytag][ns]
         verify over SOA rrset against matching DNSKEYs:
            no candidate validates -> rrsigNotValidByDNSKEY[keytag, reason][ns]
            success                -> mark ns as having at least one valid RRSIG

Emit per category:
  missingRRSIG IPs                  -> DS09_MISSING_RRSIG_IN_RESPONSE  (addresses)
  per keytag soaRRSIGNotYetValid    -> DS09_SOA_RRSIG_NOT_YET_VALID    (keytag, addresses)
  per keytag soaRRSIGExpired        -> DS09_SOA_RRSIG_EXPIRED          (keytag, addresses)
  per keytag noMatchingDNSKEY       -> DS09_NO_MATCHING_DNSKEY         (keytag, addresses)
  per (keytag, reason) rrsigNotValidByDNSKEY
                                    -> DS09_RRSIG_NOT_VALID_BY_DNSKEY  (keytag, reason,
                                                                       addresses)
  per (keytag, algo) algoNotSupportedByZM
                                    -> DS09_ALGO_NOT_SUPPORTED_BY_ZM  (keytag, algo_num,
                                                                       algo_mnemo, addresses)

  IPs that had any RRSIG AND no DS09 failure
                                    -> DS09_SOA_RRSIG_VALID            (addresses)

emit TEST_CASE_END
```
{{% /expand %}}

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `DS09_ALGO_NOT_SUPPORTED_BY_ZM` | RRSIG verification requires an unsupported algorithm. |
| `DS09_SOA_RRSIG_VALID` | At least one nameserver returned SOA with RRSIG and all RRSIG checks passed. |
| `DS09_MISSING_RRSIG_IN_RESPONSE` | SOA response has no answer-section RRSIG records (RFC 4035 sections 2.2 and 3.1.1). |
| `DS09_NO_MATCHING_DNSKEY` | No DNSKEY matches the RRSIG keytag and algorithm (RFC 4035 section 5.3.1). |
| `DS09_RRSIG_NOT_VALID_BY_DNSKEY` | Matching DNSKEY candidates exist but none verify the SOA signature (RFC 4035 section 5.3.3). |
| `DS09_RSA_EXPONENT_UNSUPPORTED` | SOA RRSIG could not be checked only because the matching DNSKEY is an RSA key whose public exponent exceeds what the local verifier supports (more than 64 bits). |
| `DS09_SOA_RRSIG_EXPIRED` | SOA-related RRSIG expiration is before test time (RFC 4034 section 3.1.5). |
| `DS09_SOA_RRSIG_NOT_YET_VALID` | SOA-related RRSIG inception is after test time (RFC 4034 section 3.1.5). |
| `IPV4_DISABLED` | IPv4 transport is disabled for a queried nameserver (`DNSKEY`). |
| `IPV6_DISABLED` | IPv6 transport is disabled for a queried nameserver (`DNSKEY`). |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `DS09_ALGO_NOT_SUPPORTED_BY_ZM` | `keytag` | `int` | RRSIG keytag associated with unsupported algorithm. |
| `DS09_ALGO_NOT_SUPPORTED_BY_ZM` | `algo_num` | `int` | Unsupported DNSSEC algorithm number. |
| `DS09_ALGO_NOT_SUPPORTED_BY_ZM` | `algo_mnemo` | `string` | Unsupported DNSSEC algorithm mnemonic. |
| `DS09_ALGO_NOT_SUPPORTED_BY_ZM` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS09_MISSING_RRSIG_IN_RESPONSE` | `addresses` | `array<string>` | Structured child nameserver IP list lacking SOA RRSIG. |
| `DS09_NO_MATCHING_DNSKEY` | `keytag` | `int` | RRSIG keytag with no DNSKEY of that keytag and algorithm. |
| `DS09_NO_MATCHING_DNSKEY` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS09_RRSIG_NOT_VALID_BY_DNSKEY` | `keytag` | `int` | RRSIG keytag that failed DNSKEY verification. |
| `DS09_RRSIG_NOT_VALID_BY_DNSKEY` | `reason` | `string` | `labels` when the Labels field does not fit the owner and Signer's Name, `signature` otherwise (Implementation Notes). |
| `DS09_RRSIG_NOT_VALID_BY_DNSKEY` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS09_RSA_EXPONENT_UNSUPPORTED` | `keytag` | `int` | RRSIG keytag whose matching DNSKEY RSA public exponent the local verifier cannot use. |
| `DS09_RSA_EXPONENT_UNSUPPORTED` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS09_SOA_RRSIG_EXPIRED` | `keytag` | `int` | RRSIG keytag with expired validity window. |
| `DS09_SOA_RRSIG_EXPIRED` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS09_SOA_RRSIG_NOT_YET_VALID` | `keytag` | `int` | RRSIG keytag with not-yet-valid validity window. |
| `DS09_SOA_RRSIG_NOT_YET_VALID` | `addresses` | `array<string>` | Structured child nameserver IP list. |
| `DS09_SOA_RRSIG_VALID` | `addresses` | `array<string>` | Structured child nameserver IP list where all SOA RRSIG checks passed. |
| `IPV4_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv4. |
| `IPV4_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV4_DISABLED` | `query_type` | `string` | Query type skipped (`DNSKEY`). |
| `IPV6_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv6. |
| `IPV6_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV6_DISABLED` | `query_type` | `string` | Query type skipped (`DNSKEY`). |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`DNSSEC09`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`DNSSEC09`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `DS09_ALGO_NOT_SUPPORTED_BY_ZM` | `NOTICE` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS09_MISSING_RRSIG_IN_RESPONSE` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS09_NO_MATCHING_DNSKEY` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS09_RRSIG_NOT_VALID_BY_DNSKEY` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS09_RSA_EXPONENT_UNSUPPORTED` | `NOTICE` | Default from `share/profile.json` (`test_levels.DNSSEC`); carries zero score penalty (`scoring` `TagPenalties`). |
| `DS09_SOA_RRSIG_EXPIRED` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS09_SOA_RRSIG_NOT_YET_VALID` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS09_SOA_RRSIG_VALID` | `INFO` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `IPV4_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `IPV6_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.DNSSEC`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: procedure text describes evaluating SOA RRSIG records. Gonemaster: iterates all answer-section RRSIG records and does not explicitly filter by `TypeCovered == SOA` before DS09 classification.
  - Upstream: describes validity checks against test execution time. Gonemaster: uses the DNSKEY response packet timestamp (`packetTime(dnskeyResp)`) as the reference time.
  - Upstream: does not explicitly specify testcase boundary and per-query transport debug emissions in this testcase summary. Gonemaster: emits `TEST_CASE_START`, `TEST_CASE_END`, `IPV4_DISABLED`, and `IPV6_DISABLED`.
- Potential upstream report:
  - `no`

## Edge Cases And Limitations
- Nameserver evaluation is deduplicated by IP; repeated names on one IP share one DS09 outcome.
- Nameservers failing response-shape checks (`Msg`, `NOERROR`, `AA`, apex owner match) are skipped for DS09 findings.
- If no usable DNSKEY records are found for a nameserver, SOA signing checks are skipped for that nameserver.
- Large RSA public exponent handling: an RSA DNSKEY the DNS library refuses (an exponent of more than 4 bytes or greater than 2^31-1, which RFC 3110 section 2 permits up to 4096 bits, or a leading zero byte in the exponent or modulus, which RFC 3110 section 2 prohibits) is verified by gonemaster's own RSA path instead, so the SOA RRSIG passes or fails like any other. Only when the exponent exceeds 64 bits is the finding reclassified from the `ERROR` `DS09_RRSIG_NOT_VALID_BY_DNSKEY` to the `NOTICE` `DS09_RSA_EXPONENT_UNSUPPORTED`. Such a nameserver is treated as indeterminate and is not counted as a `DS09_SOA_RRSIG_VALID` pass.
- An RRSIG past the first 8 over its RRset is not considered, and a DNSKEY past the first 4 with the key tag and algorithm of an RRSIG is not tried. A zone whose only valid signature or only verifying key lies past a cut is reported from what was considered: an RRSIG that no considered key verifies yields `DS09_RRSIG_NOT_VALID_BY_DNSKEY`.

## Implementation Notes
- RRSIG verification is bounded: at most 8 RRSIGs over one RRset are considered, and at most 4 DNSKEYs with the key tag and algorithm of an RRSIG are tried for it, each in response order. RFC 4035 section 5.3.1 requires trying every DNSKEY that matches an RRSIG; a key tag is not a unique identifier (RFC 4034 Appendix B), so a zone chooses how many keys match, and the caps depart from that requirement. A cut logs `LIMIT_REACHED` with `bound` `rrsigs_per_rrset` or `keys_per_tag`, once per testcase ([DNSSEC Limits](../../nameserver-resolution.md#dnssec-limits)). Each RRSIG is verified over one copy of the RRset, with the Signer's Name in canonical form (RFC 4034 section 3.1.8.1). An RRSIG does not verify when its Labels field exceeds the label count of the RRset owner (RFC 4035 section 5.3.1). It also fails when the owner name rebuilt from that field (RFC 4035 section 5.3.2) is not at or below the Signer's Name, or is the Signer's Name but differs from the RRset owner. `DS09_RRSIG_NOT_VALID_BY_DNSKEY` carries `reason` `labels` for such an RRSIG and `signature` for any other failure, one finding per key tag and reason.
