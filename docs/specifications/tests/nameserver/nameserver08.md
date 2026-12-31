# Nameserver08

Status: Final

## Purpose
- Check whether nameservers preserve or alter query-name case in the echoed question section.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - Nameserver addresses from [`ZoneNameservers`](../../nameserver-resolution.md#zonenameservers).
  - SOA response question sections for randomized-case `www.<zone>` query names.
- Profile/config knobs that affect behavior:
  - `net.ipv4` and `net.ipv6`: disabled transports are skipped with transport debug tags.
  - `resolver.defaults.parallel`: parallel nameserver query fanout.

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Build `original = "www." + <zone>` (trailing dot removed).
3. Generate `randomized` by scrambling letter case until it differs from `original`.
4. Read nameserver list from [`ZoneNameservers`](../../nameserver-resolution.md#zonenameservers), deduplicate by `name/ip`, preserving first-seen order.
5. For each deduplicated nameserver (parallelized, input-order merged logs):
   - If transport is disabled, emit `IPV4_DISABLED` or `IPV6_DISABLED` for query type `SOA`, then skip.
   - Query `randomized` with rrtype `SOA`.
   - If response exists and question section is non-empty:
     - Compare first question name (trim trailing dot) to `randomized`.
     - If equal, record server as case-sensitive.
     - Else, record server as case-insensitive.
6. After all parallel tasks, emit a single consolidated `QNAME_CASE_SENSITIVE` with `servers` and `domain` (if any), and a single consolidated `QNAME_CASE_INSENSITIVE` with `servers` and `domain` (if any).
7. Emit `TEST_CASE_END`.

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `IPV4_DISABLED` | IPv4 nameserver evaluation is skipped because IPv4 is disabled. |
| `IPV6_DISABLED` | IPv6 nameserver evaluation is skipped because IPv6 is disabled. |
| `QNAME_CASE_INSENSITIVE` | Response question name does not preserve the randomized query case exactly (RFC 1034 section 3.1, RFC 4343 section 4). |
| `QNAME_CASE_SENSITIVE` | Response question name preserves the randomized query case exactly. |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `IPV4_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv4. |
| `IPV4_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV4_DISABLED` | `query_type` | `string` | Query type skipped (`SOA`). |
| `IPV6_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv6. |
| `IPV6_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV6_DISABLED` | `query_type` | `string` | Query type skipped (`SOA`). |
| `QNAME_CASE_INSENSITIVE` | `servers` | `array<object>` | Structured sorted list of nameservers with case-insensitive echo behavior (`{ns}`, `{address}` items). |
| `QNAME_CASE_INSENSITIVE` | `domain` | `string` | Randomized query name used for check. |
| `QNAME_CASE_SENSITIVE` | `servers` | `array<object>` | Structured sorted list of nameservers with case-preserving echo behavior (`{ns}`, `{address}` items). |
| `QNAME_CASE_SENSITIVE` | `domain` | `string` | Randomized query name used for check. |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`Nameserver08`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`Nameserver08`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `IPV4_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `IPV6_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `QNAME_CASE_INSENSITIVE` | `WARNING` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `QNAME_CASE_SENSITIVE` | `INFO` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: describes a failure condition; messaging detail is not defined. Gonemaster: emits consolidated `QNAME_CASE_SENSITIVE` and `QNAME_CASE_INSENSITIVE` tags with server lists.
  - Upstream: describes querying unique nameserver IPs. Gonemaster: deduplicates by `name/ip` and then queries.
  - Upstream: does not explicitly describe testcase boundary and transport-disabled debug emissions. Gonemaster: emits `TEST_CASE_START`, `TEST_CASE_END`, `IPV4_DISABLED`, and `IPV6_DISABLED`.
- Potential upstream report:
  - `no`

## Implementation Notes

- **Seeded case pattern**: a run seed (`RunRequest.Seed`) fixes the case pattern, so a replay of a saved cache sends the same query name as the saved run. Without a seed, the pattern is random per run.

## Edge Cases And Limitations
- If response is missing or question section is empty, no case-behavior tag is emitted for that nameserver.
- A reply whose question differs from the query in name, ignoring ASCII case, or in type or class is invalid (RFC 5452 section 9.1) and counts as a missing response.
- Only the first question entry in the response is evaluated.
- Classification is based on exact string comparison against the randomized query name.
