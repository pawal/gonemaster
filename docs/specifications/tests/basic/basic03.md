# Basic03

Status: Final

## Purpose
- Detect a zone that fails `Basic02` while its delegation nameservers still answer an `A` query for `www.<child-zone>`.
- Report per nameserver whether the answer holds an `A` record for that name.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` is provided.
  - Recursor and nameserver query path are available.
- Required inputs:
  - Child zone name (`z.Name`).
  - Query name: the label `www` prepended to the child zone name. The root zone has no query name.
  - Delegation NS names from [`z.GlueNames(ctx)`](../../nameserver-resolution.md#gluenames).
  - Delegation NS addresses from [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers) and the referral glue fallback of [`Basic02`](basic02.md).
- Profile/config knobs that affect behavior:
  - `net.ipv4`: enables or disables IPv4 `A` probes.
  - `net.ipv6`: enables or disables IPv6 `A` probes.
  - `resolver.defaults.parallel`: controls per-test parallel nameserver probing.

## Algorithm And Decision Flow
1. In module orchestration (`basic.All`):
   - If `Basic01` ran and did not emit `B01_CHILD_FOUND`, the module ends before `Basic03` and nothing is emitted for it.
   - If `Basic02` emitted `B02_AUTH_RESPONSE_SOA`, the `Basic03` function is skipped and `HAS_NAMESERVER_NO_WWW_A_TEST` is emitted, without `TEST_CASE_START` and `TEST_CASE_END`.
   - Otherwise, also when `Basic02` is excluded, the `Basic03` function runs.
2. The `Basic03` function emits `TEST_CASE_START`.
3. If the child zone is the root zone, emit `TEST_CASE_END` and return: no query is sent.
4. Build the query name by prepending the label `www` to the child zone name.
5. Build the nameserver set of `Basic02`: the address objects of [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers), and for every NS name of [`z.GlueNames`](../../nameserver-resolution.md#gluenames) without an address object, the address records the parent's referral holds for that name (`z.GlueAddresses`), cut at `addresses_per_ns`.
6. Probe each nameserver of the set in parallel:
   - Emit the transport tag (`IPV4_*`, `IPV6_*`) for query type `A`; a nameserver on a disabled transport is not queried.
   - Send an `A` query for the query name.
   - A query error or an absent response packet emits nothing for that nameserver.
   - If the answer section holds an `A` record owned by the query name, or by the name a CNAME chain in the answer section leads to from the query name (RFC 1034 section 3.6.2), emit `HAS_A_RECORDS`; otherwise emit `NO_A_RECORDS`. The RCODE and the AA bit are not considered.
7. If the set is not empty and no nameserver returned a response packet, emit `A_QUERY_NO_RESPONSES`.
8. Emit `TEST_CASE_END`.

### Orchestration and Per-NS Probe (steps 1-8)

{{% expand "Show diagram" %}}
```
basic.All
 +- Basic01 ran, no B01_CHILD_FOUND   -> module ends, nothing for Basic03
 +- Basic02 emitted B02_AUTH_RESPONSE_SOA
 |                                    -> HAS_NAMESERVER_NO_WWW_A_TEST (zname), no markers
 +- otherwise                         -> Basic03 function

Basic03 function
 TEST_CASE_START
 z.Name is the root zone              -> TEST_CASE_END, no query
 query name = "www" prepended to z.Name
 nameserver set = GlueNameservers addresses
      +- per NS name without an address -> add nameserver for each glue addr of that name
                                          (z.GlueAddresses, cut at addresses_per_ns)

 For each nameserver (parallel; fan-out = resolver.defaults.parallel):

   transport check for A
    +- IPv6 + Net.IPv6 disabled       -> IPV6_DISABLED, not queried
    +- IPv4 + Net.IPv4 disabled       -> IPV4_DISABLED, not queried
    +- enabled                        -> IPV4_ENABLED / IPV6_ENABLED

   query A at the query name
    +- error or resp.Msg absent        -> nothing
    +- answer holds A for the query name,
    |  or for the end of its CNAME chain -> HAS_A_RECORDS (ns, address, domain)
    +- otherwise                       -> NO_A_RECORDS (ns, address, domain)

 set not empty and no response packet -> A_QUERY_NO_RESPONSES
 TEST_CASE_END
```
{{% /expand %}}

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `A_QUERY_NO_RESPONSES` | The nameserver set is not empty and no nameserver returned a response packet for the `A` query. |
| `HAS_A_RECORDS` | The answer section of a nameserver's response holds an `A` record for the query name, directly or at the end of a CNAME chain in the same answer section. |
| `HAS_NAMESERVER_NO_WWW_A_TEST` | Module orchestration skipped the `Basic03` function because `Basic02` emitted `B02_AUTH_RESPONSE_SOA`. |
| `IPV4_DISABLED` | IPv4 transport is disabled for `A` probe. |
| `IPV4_ENABLED` | IPv4 transport is enabled for `A` probe. |
| `IPV6_DISABLED` | IPv6 transport is disabled for `A` probe. |
| `IPV6_ENABLED` | IPv6 transport is enabled for `A` probe. |
| `NO_A_RECORDS` | A nameserver returned a response packet whose answer section holds no such `A` record. |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `A_QUERY_NO_RESPONSES` | `-` | `-` | No arguments. |
| `HAS_A_RECORDS` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) that returned `A` records. |
| `HAS_A_RECORDS` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `HAS_A_RECORDS` | `domain` | `string` | Query name (`www.<child-zone>`). |
| `HAS_NAMESERVER_NO_WWW_A_TEST` | `zname` | `string` | Child zone name whose `A` probe is skipped. |
| `IPV4_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP). |
| `IPV4_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV4_DISABLED` | `query_type` | `string` | Query type skipped (`A`). |
| `IPV4_ENABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP). |
| `IPV4_ENABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV4_ENABLED` | `query_type` | `string` | Query type sent (`A`). |
| `IPV6_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP). |
| `IPV6_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV6_DISABLED` | `query_type` | `string` | Query type skipped (`A`). |
| `IPV6_ENABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP). |
| `IPV6_ENABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV6_ENABLED` | `query_type` | `string` | Query type sent (`A`). |
| `NO_A_RECORDS` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) with no matching `A` data. |
| `NO_A_RECORDS` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `NO_A_RECORDS` | `domain` | `string` | Query name (`www.<child-zone>`). |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`Basic03`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`Basic03`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `A_QUERY_NO_RESPONSES` | `INFO` | Default from `share/profile.json`. |
| `HAS_A_RECORDS` | `ERROR` | Default from `share/profile.json`. |
| `HAS_NAMESERVER_NO_WWW_A_TEST` | `INFO` | Default from `share/profile.json`. |
| `IPV4_DISABLED` | `DEBUG2` | Default from `share/profile.json`. |
| `IPV4_ENABLED` | `DEBUG2` | Default from `share/profile.json`. |
| `IPV6_DISABLED` | `DEBUG2` | Default from `share/profile.json`. |
| `IPV6_ENABLED` | `DEBUG2` | Default from `share/profile.json`. |
| `NO_A_RECORDS` | `DEBUG` | Default from `share/profile.json`. |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json`. |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json`. |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: probes the names a recursive lookup resolves. Gonemaster: also probes a name left without an address at its referral glue, as `Basic02` does.
  - Upstream: counts an `A` record owned by the query name in any section. Gonemaster: counts the answer section only, and follows a CNAME chain in it.
  - Upstream: queries `www..` for the root zone. Gonemaster: sends no query for the root zone.
  - Upstream: `ns` holds name and address joined by `/`. Gonemaster: `ns` holds the name, `address` the address.
  - Upstream: probes in sequence. Gonemaster: probes in parallel, output in task index order.
  - Upstream: follows every NS name and address. Gonemaster: applies the fan-out limits of `Basic02`.
- Potential upstream report:
  - `no`

## Edge Cases And Limitations
- An empty nameserver set emits only the testcase markers.
- The root zone emits only the testcase markers.
- A nameserver on a disabled transport counts as returning no response packet: when every nameserver of the set is skipped, `A_QUERY_NO_RESPONSES` is emitted.
- A response with any RCODE is a response packet: `REFUSED` or `SERVFAIL` without an `A` record emits `NO_A_RECORDS`, not `A_QUERY_NO_RESPONSES`.
- An `A` record in the authority or additional section is not counted.
- A CNAME chain is followed only inside the answer section of the one response; a chain that ends at a name without an `A` record in that section emits `NO_A_RECORDS`, and no query is sent for the target.
- A direct run of the testcase (`--testcase basic03`) calls the `Basic03` function without the orchestration of step 1, so the probe runs whatever `Basic02` would report.
- The nameserver set is subject to the fan-out limits of [`Basic02`](basic02.md); a cut logs `LIMIT_REACHED`.
- Output ordering is deterministic: probe entries are merged in task index order.
