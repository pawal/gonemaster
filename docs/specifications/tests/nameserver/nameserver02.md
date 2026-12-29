# Nameserver02

Status: Final

## Purpose
- Validate EDNS(0) handling on authoritative nameservers.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - Nameserver addresses from [`ZoneNameservers`](../../nameserver-resolution.md#zonenameservers).
  - SOA responses to queries with and without EDNS.
- Profile/config knobs that affect behavior:
  - `net.ipv4` and `net.ipv6`: disabled transports are skipped with transport debug tags.
  - `resolver.defaults.parallel`: parallel nameserver query fanout.

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Read nameserver list from [`ZoneNameservers`](../../nameserver-resolution.md#zonenameservers), deduplicate by `name/ip`, preserving first-seen order.
3. For each deduplicated nameserver (parallelized, input-order merged logs):
   - If transport is disabled, emit `IPV4_DISABLED` or `IPV6_DISABLED` for query type `SOA`, mark not included in summary, and skip.
   - Mark nameserver as included in summary.
   - Send SOA query with EDNS version `0`.
   - If the response has more than one OPT RR, emit `EDNS_MULTIPLE_OPT` and send no fallback query.
   - Else if response exists:
     - If `RCODE=FORMERR` and response has no OPT, emit `NO_EDNS_SUPPORT`.
     - Else if `RCODE=NOERROR`, `EdnsRcode=0`, answer contains SOA, and `EdnsVersion=0`, treat as compliant and emit no per-server error tag.
     - Else if `RCODE=NOERROR` and response has no OPT, emit `EDNS_RESPONSE_WITHOUT_EDNS`.
     - Else if `RCODE=NOERROR`, response has OPT, and `EdnsVersion!=0`, emit `EDNS_VERSION_ERROR`.
     - Else emit `NS_ERROR`.
   - Else if response is missing or query failed:
     - Send fallback SOA query without EDNS.
     - If fallback responds, emit `BREAKS_ON_EDNS`.
     - Else emit `NO_RESPONSE` and mark the nameserver not included in summary.
4. Count included nameservers and included nameservers with errors.
5. If at least one nameserver was included and none had errors, emit `EDNS0_SUPPORT` with sorted included `name/ip` list.
6. Emit `TEST_CASE_END`.

### Per-NS EDNS Probe and Aggregation (steps 2-6)

{{% expand "Show diagram" %}}
```
ns list = ZoneNameservers; dedupe by ns.String() ("name/ip"), preserve first-seen order

For each nameserver (parallel; fan-out = resolver.defaults.parallel):

   transport disabled for SOA -> IPV4_DISABLED / IPV6_DISABLED;
                                 not included in summary; skip
   mark included

   query SOA at z.Name with EDNS version 0
    +- resp has more than one OPT RR
                                  -> EDNS_MULTIPLE_OPT (ns, domain); no fallback query
    +- resp present:
       RCODE == FORMERR AND no OPT
                                  -> NO_EDNS_SUPPORT (ns) (one error)
       RCODE == NOERROR AND EdnsRcode == 0 AND SOA in answer AND EdnsVersion == 0
                                  -> compliant (no error)
       RCODE == NOERROR AND no OPT
                                  -> EDNS_RESPONSE_WITHOUT_EDNS (ns, domain)
       RCODE == NOERROR AND has OPT AND EdnsVersion != 0
                                  -> EDNS_VERSION_ERROR (ns, domain)
       otherwise                  -> NS_ERROR (ns)
    +- resp missing / other query error:
       fallback query SOA without EDNS
         response present         -> BREAKS_ON_EDNS (ns, domain)
         no response              -> NO_RESPONSE (ns, domain); not included

After all tasks:
  included > 0 AND no included ns had any error tag
     -> EDNS0_SUPPORT (servers = sorted included)

emit TEST_CASE_END
```
{{% /expand %}}

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `BREAKS_ON_EDNS` | Query with EDNS failed, but fallback query without EDNS got a response (RFC 6891 section 7, RFC 8906 section 3.2.1). |
| `EDNS0_SUPPORT` | At least one included nameserver was evaluated and none produced EDNS error findings. |
| `EDNS_MULTIPLE_OPT` | The response to the EDNS query has more than one OPT RR; an OPT RR MUST be the only one in a message (RFC 6891 section 6.1.1). |
| `EDNS_RESPONSE_WITHOUT_EDNS` | `NOERROR` response to EDNS query omitted OPT record (RFC 6891 section 6.1.1). |
| `EDNS_VERSION_ERROR` | `NOERROR` response to EDNS query returned OPT version other than `0` (RFC 6891 section 6.1.3, RFC 8906 section 8.2.1). |
| `IPV4_DISABLED` | IPv4 nameserver evaluation is skipped because IPv4 is disabled. |
| `IPV6_DISABLED` | IPv6 nameserver evaluation is skipped because IPv6 is disabled. |
| `NO_EDNS_SUPPORT` | EDNS query returned `FORMERR` without OPT record, the response of a responder that does not implement EDNS (RFC 6891 section 7). |
| `NO_RESPONSE` | Neither EDNS query nor fallback non-EDNS query returned a DNS message that can be parsed. |
| `NS_ERROR` | Response did not match the recognized EDNS compliance/error branches. |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `BREAKS_ON_EDNS` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) failing on EDNS query. |
| `BREAKS_ON_EDNS` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `BREAKS_ON_EDNS` | `domain` | `string` | Tested zone name. |
| `EDNS0_SUPPORT` | `servers` | `array<object>` | Structured sorted included nameserver identities (`{ns,address}` object). |
| `EDNS_MULTIPLE_OPT` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) with more than one OPT RR in the response. |
| `EDNS_MULTIPLE_OPT` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `EDNS_MULTIPLE_OPT` | `domain` | `string` | Tested zone name. |
| `EDNS_RESPONSE_WITHOUT_EDNS` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) with missing OPT in EDNS response. |
| `EDNS_RESPONSE_WITHOUT_EDNS` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `EDNS_RESPONSE_WITHOUT_EDNS` | `domain` | `string` | Tested zone name. |
| `EDNS_VERSION_ERROR` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) with unexpected EDNS version. |
| `EDNS_VERSION_ERROR` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `EDNS_VERSION_ERROR` | `domain` | `string` | Tested zone name. |
| `IPV4_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv4. |
| `IPV4_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV4_DISABLED` | `query_type` | `string` | Query type skipped (`SOA`). |
| `IPV6_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv6. |
| `IPV6_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV6_DISABLED` | `query_type` | `string` | Query type skipped (`SOA`). |
| `NO_EDNS_SUPPORT` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) not supporting EDNS as tested. |
| `NO_EDNS_SUPPORT` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `NO_RESPONSE` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) with no response in EDNS/non-EDNS fallback path. |
| `NO_RESPONSE` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `NO_RESPONSE` | `domain` | `string` | Tested zone name. |
| `NS_ERROR` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) with unexpected EDNS response behavior. |
| `NS_ERROR` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`Nameserver02`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`Nameserver02`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `BREAKS_ON_EDNS` | `ERROR` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `EDNS0_SUPPORT` | `INFO` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `EDNS_MULTIPLE_OPT` | `ERROR` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `EDNS_RESPONSE_WITHOUT_EDNS` | `ERROR` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `EDNS_VERSION_ERROR` | `ERROR` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `IPV4_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `IPV6_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `NO_EDNS_SUPPORT` | `WARNING` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `NO_RESPONSE` | `DEBUG` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `NS_ERROR` | `WARNING` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: outcome table focuses on per-server error findings. Gonemaster: emits additional summary tag `EDNS0_SUPPORT` when all included nameservers pass; a nameserver without any response is not included.
  - Upstream: describes iterating the nameserver IP set. Gonemaster: deduplicates nameservers by `name/ip` before evaluation.
  - Upstream: does not explicitly describe testcase boundary and transport-disabled debug emissions. Gonemaster: emits `TEST_CASE_START`, `TEST_CASE_END`, `IPV4_DISABLED`, and `IPV6_DISABLED`.
  - Upstream: has no outcome for a response with more than one OPT RR. Gonemaster: emits `EDNS_MULTIPLE_OPT`.
- Potential upstream report:
  - `no`

## Edge Cases And Limitations
- A nameserver emits at most one per-server error tag in this testcase due early-return branch logic.
- `EDNS0_SUPPORT` is not emitted if every nameserver is skipped for a disabled transport or returns no response.
- A response that cannot be parsed for another reason is a failed query: the fallback query decides between `BREAKS_ON_EDNS` and `NO_RESPONSE`, and `MALFORMED_RESPONSE` of the `SYSTEM` module names the reason.
- The testcase relies on generic query defaults for EDNS payload size and DO bit when those fields are not explicitly set in testcase logic.
