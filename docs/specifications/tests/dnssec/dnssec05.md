# DNSSEC05

Status: Final

## Purpose
- Validate DNSKEY algorithm classes used by child-zone nameservers and report deprecated, reserved, private, unassigned, non-zone-signing, unrecommended, and acceptable algorithm usage.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - Nameserver name/IP items from [`DelegationNameservers`](../../nameserver-resolution.md#delegationnameservers) and [`ZoneNameservers`](../../nameserver-resolution.md#zonenameservers).
  - DNSKEY query responses for child apex from the collected nameservers.
- Profile/config knobs that affect behavior:
  - `net.ipv4` and `net.ipv6`: disabled transports are skipped with transport debug tags.
  - `resolver.defaults.parallel`: parallel DNSKEY-query execution fanout.

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Build nameserver set from delegation+zone NS items, grouped by IP.
3. For each unique nameserver IP (parallelized):
   - If transport is disabled, emit `IPV4_DISABLED` or `IPV6_DISABLED` for query type `DNSKEY` and skip.
   - Query child apex `DNSKEY` with DNSSEC enabled.
   - If response is absent, non-`NOERROR`, or non-`AA`, classify nameserver as ignored.
   - If no apex DNSKEY records are present, classify nameserver as `Responds Without DNSKEY`.
   - Else classify nameserver as `Responds With DNSKEY`, and for each DNSKEY:
     - Compute keytag.
     - Classify `Algorithm` value (RFC 4034 section 2.1.3) with `dnssec05TagForAlgorithm`, against the IANA DNS Security Algorithm Numbers registry as updated on 2026-12-03: every algorithm the registry marks `MUST NOT` for signing maps to `DS05_ALGO_DEPRECATED`; `NOT RECOMMENDED` maps to `DS05_ALGO_NOT_RECOMMENDED`; every other value follows the registry status (RFC 9904).
     - Store `(tag, algo, keytag, ns)` tuple.
4. Emit all `DS05_ALGO_*` tags grouped by `(algo, keytag)` with merged `servers`, including `algo_descr` and `algo_mnemo`.
5. If both `Responds Without DNSKEY` and `Responds With DNSKEY` are empty, emit `DS05_NO_RESPONSE` for ignored nameservers.
6. If `Responds Without DNSKEY` is non-empty:
   - Emit `DS05_ZONE_NO_DNSSEC` if `Responds With DNSKEY` is empty.
   - Otherwise emit `DS05_SERVER_NO_DNSSEC`.
7. Emit `TEST_CASE_END`.

### Per-NS DNSKEY Algorithm Classification (steps 2-7)

{{% expand "Show diagram" %}}
```
nss = DelegationNameservers ++ ZoneNameservers;
      group by IP

For each unique nameserver IP (parallel; fan-out = resolver.defaults.parallel):

   transport disabled for DNSKEY -> IPV4_DISABLED / IPV6_DISABLED, skip
   query DNSKEY at z.Name, DNSSEC=on
    +- resp.Msg == nil / RCODE != NOERROR / !AA  -> classify as ignored
    +- no apex DNSKEY records in answer          -> respondsWithoutDNSKEY
    +- otherwise                                 -> respondsWithDNSKEY
        for each DNSKEY in answer:
          keytag = key.KeyTag()
          tag    = dnssec05TagForAlgorithm(key.Algorithm)
                   (DS05_ALGO_{DEPRECATED, NOT_RECOMMENDED, NOT_ZONE_SIGN,
                              PRIVATE, RESERVED, UNASSIGNED, OK})
          record (tag, algo, keytag, ns/ip)

Emit DS05_ALGO_* tags grouped by (algo, keytag), one per non-empty entry:
   <tag> (servers, keytag, algo_num, algo_descr, algo_mnemo)

respondsWithDNSKEY empty AND respondsWithoutDNSKEY empty AND ignored non-empty
   -> DS05_NO_RESPONSE (servers = ignored)

respondsWithoutDNSKEY non-empty:
   respondsWithDNSKEY empty -> DS05_ZONE_NO_DNSSEC   (servers = respondsWithoutDNSKEY)
   otherwise                -> DS05_SERVER_NO_DNSSEC (servers = respondsWithoutDNSKEY)

emit TEST_CASE_END
```
{{% /expand %}}

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `DS05_ALGO_DEPRECATED` | At least one DNSKEY algorithm maps to deprecated class. |
| `DS05_ALGO_NOT_RECOMMENDED` | At least one DNSKEY algorithm maps to not-recommended class. |
| `DS05_ALGO_NOT_ZONE_SIGN` | At least one DNSKEY algorithm maps to not-for-zone-signing class (RFC 4034 appendix A.1). |
| `DS05_ALGO_OK` | At least one DNSKEY algorithm maps to acceptable class. |
| `DS05_ALGO_PRIVATE` | At least one DNSKEY algorithm maps to private-use class (RFC 4034 appendix A.1.1). |
| `DS05_ALGO_RESERVED` | At least one DNSKEY algorithm maps to reserved class. |
| `DS05_ALGO_UNASSIGNED` | At least one DNSKEY algorithm maps to unassigned class. |
| `DS05_NO_RESPONSE` | No nameserver produced usable DNSKEY/no-DNSKEY outcome and at least one nameserver was ignored due to invalid/no response shape. |
| `DS05_SERVER_NO_DNSSEC` | At least one nameserver returned a usable DNSKEY and at least one nameserver returned no usable DNSKEY. |
| `DS05_ZONE_NO_DNSSEC` | No nameserver returned usable DNSKEY and at least one returned no usable DNSKEY. |
| `IPV4_DISABLED` | IPv4 transport is disabled for a queried nameserver (`DNSKEY`). |
| `IPV6_DISABLED` | IPv6 transport is disabled for a queried nameserver (`DNSKEY`). |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `DS05_ALGO_DEPRECATED` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) for this `(algo,keytag)` class entry. |
| `DS05_ALGO_DEPRECATED` | `keytag` | `int` | DNSKEY keytag. |
| `DS05_ALGO_DEPRECATED` | `algo_num` | `int` | DNSKEY algorithm number. |
| `DS05_ALGO_DEPRECATED` | `algo_descr` | `string` | DNSKEY algorithm description. |
| `DS05_ALGO_DEPRECATED` | `algo_mnemo` | `string` | DNSKEY algorithm mnemonic. |
| `DS05_ALGO_NOT_RECOMMENDED` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) for this `(algo,keytag)` class entry. |
| `DS05_ALGO_NOT_RECOMMENDED` | `keytag` | `int` | DNSKEY keytag. |
| `DS05_ALGO_NOT_RECOMMENDED` | `algo_num` | `int` | DNSKEY algorithm number. |
| `DS05_ALGO_NOT_RECOMMENDED` | `algo_descr` | `string` | DNSKEY algorithm description. |
| `DS05_ALGO_NOT_RECOMMENDED` | `algo_mnemo` | `string` | DNSKEY algorithm mnemonic. |
| `DS05_ALGO_NOT_ZONE_SIGN` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) for this `(algo,keytag)` class entry. |
| `DS05_ALGO_NOT_ZONE_SIGN` | `keytag` | `int` | DNSKEY keytag. |
| `DS05_ALGO_NOT_ZONE_SIGN` | `algo_num` | `int` | DNSKEY algorithm number. |
| `DS05_ALGO_NOT_ZONE_SIGN` | `algo_descr` | `string` | DNSKEY algorithm description. |
| `DS05_ALGO_NOT_ZONE_SIGN` | `algo_mnemo` | `string` | DNSKEY algorithm mnemonic. |
| `DS05_ALGO_OK` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) for this `(algo,keytag)` class entry. |
| `DS05_ALGO_OK` | `keytag` | `int` | DNSKEY keytag. |
| `DS05_ALGO_OK` | `algo_num` | `int` | DNSKEY algorithm number. |
| `DS05_ALGO_OK` | `algo_descr` | `string` | DNSKEY algorithm description. |
| `DS05_ALGO_OK` | `algo_mnemo` | `string` | DNSKEY algorithm mnemonic. |
| `DS05_ALGO_PRIVATE` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) for this `(algo,keytag)` class entry. |
| `DS05_ALGO_PRIVATE` | `keytag` | `int` | DNSKEY keytag. |
| `DS05_ALGO_PRIVATE` | `algo_num` | `int` | DNSKEY algorithm number. |
| `DS05_ALGO_PRIVATE` | `algo_descr` | `string` | DNSKEY algorithm description. |
| `DS05_ALGO_PRIVATE` | `algo_mnemo` | `string` | DNSKEY algorithm mnemonic. |
| `DS05_ALGO_RESERVED` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) for this `(algo,keytag)` class entry. |
| `DS05_ALGO_RESERVED` | `keytag` | `int` | DNSKEY keytag. |
| `DS05_ALGO_RESERVED` | `algo_num` | `int` | DNSKEY algorithm number. |
| `DS05_ALGO_RESERVED` | `algo_descr` | `string` | DNSKEY algorithm description. |
| `DS05_ALGO_RESERVED` | `algo_mnemo` | `string` | DNSKEY algorithm mnemonic. |
| `DS05_ALGO_UNASSIGNED` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) for this `(algo,keytag)` class entry. |
| `DS05_ALGO_UNASSIGNED` | `keytag` | `int` | DNSKEY keytag. |
| `DS05_ALGO_UNASSIGNED` | `algo_num` | `int` | DNSKEY algorithm number. |
| `DS05_ALGO_UNASSIGNED` | `algo_descr` | `string` | DNSKEY algorithm description. |
| `DS05_ALGO_UNASSIGNED` | `algo_mnemo` | `string` | DNSKEY algorithm mnemonic. |
| `DS05_NO_RESPONSE` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) ignored due to invalid/no response shape. |
| `DS05_SERVER_NO_DNSSEC` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) returning no usable DNSKEY while other nameservers did. |
| `DS05_ZONE_NO_DNSSEC` | `servers` | `array<object>` | Structured nameserver identities (`{ns,address}` object) returning no usable DNSKEY. |
| `IPV4_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv4. |
| `IPV4_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV4_DISABLED` | `query_type` | `string` | Query type skipped (`DNSKEY`). |
| `IPV6_DISABLED` | `ns` | `string` | Nameserver identity (`ns` name only; use `address` for IP) skipped on IPv6. |
| `IPV6_DISABLED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `IPV6_DISABLED` | `query_type` | `string` | Query type skipped (`DNSKEY`). |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`DNSSEC05`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`DNSSEC05`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `DS05_ALGO_DEPRECATED` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_ALGO_NOT_RECOMMENDED` | `WARNING` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_ALGO_NOT_ZONE_SIGN` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_ALGO_OK` | `INFO` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_ALGO_PRIVATE` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_ALGO_RESERVED` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_ALGO_UNASSIGNED` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_NO_RESPONSE` | `WARNING` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_SERVER_NO_DNSSEC` | `ERROR` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `DS05_ZONE_NO_DNSSEC` | `NOTICE` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `IPV4_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `IPV6_DISABLED` | `DEBUG2` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.DNSSEC`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.DNSSEC`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: summary argument list omits `algo_descr` and `algo_mnemo` for some DS05 tags. Gonemaster: emits both `algo_descr` and `algo_mnemo` for all emitted `DS05_ALGO_*` tags.
  - Upstream: does not explicitly specify testcase boundary and per-query transport debug emissions in this testcase summary. Gonemaster: emits `TEST_CASE_START`, `TEST_CASE_END`, `IPV4_DISABLED`, and `IPV6_DISABLED`.
- Potential upstream report:
  - `no`

## Edge Cases And Limitations
- Nameserver evaluation is deduplicated by IP; multiple names mapped to one IP are merged into one query outcome and expanded in `servers`.
- Algorithms 5 and 7 sign with SHA-1. RFC 9905 section 2 makes both `MUST NOT` for signing, and this testcase maps them to `DS05_ALGO_DEPRECATED` at `ERROR`.
- Nameservers with non-`NOERROR` or non-`AA` DNSKEY responses are treated as ignored for DS05 classification and can only contribute to `DS05_NO_RESPONSE`.
- If a DNSKEY algorithm maps outside explicit switch cases, Gonemaster classifies it as `DS05_ALGO_UNASSIGNED`.
- Algorithm 19 (MTL-ML-DSA-44, draft-kaizer-dnsop-ml-dsa-mtl-dnssec-05) maps to `DS05_ALGO_OK`, and 20 to 22 map to `DS05_ALGO_UNASSIGNED`.
