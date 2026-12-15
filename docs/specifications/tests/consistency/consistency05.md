# Consistency05

Status: Final

## Purpose
- Compare the delegation NS name set served by each responding parent nameserver.
- Compare delegation glue addresses against child authoritative address data for in-domain nameservers.
- Compare not-in-domain glue addresses against recursive public lookup results.
- List the sibling glue the parent referrals include.
- Report each parent nameserver whose referral lacks glue that another parent nameserver's referral includes.
- Report sibling domain name servers without glue whose address lookup fails on a loop (RFC 9471 section 3.2).
- Report a zone and a sibling zone that resolve only through sibling glue (RFC 9471 section 3.2).

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - Parent-side NS responses via `queryParentAll`; NS records and glue A and AAAA records are read only from responses that qualify as usable referrals (step 3).
  - Child-side nameserver names via [`AllNSNames`](../../nameserver-resolution.md#allnsnames).
  - Child-side nameserver servers via [`AllNameservers`](../../nameserver-resolution.md#allnameservers).
  - Recursive lookup results via `recurse` for not-in-domain checks and referral fallbacks.
  - The parent zone name, memoized by the parent lookup behind `queryParentAll`.
  - The source address of each parent response (`AnswerFrom`). A response does not record the name of the parent nameserver that sent it.
  - The [address outcome](../../nameserver-resolution.md#address-outcomes) of each sibling domain name server via `AddressOutcome`. Reading it sends no query.
  - The parent nameservers, memoized by the parent lookup behind `queryParentAll`, and the responses in their per-run query cache. The cache is read with `no_network` set: a response not in the cache returns an error and sends no query.
- Profile/config knobs that affect behavior:
  - `net.ipv4` and `net.ipv6`: filter which child nameserver addresses are queried.

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Query parent for child-zone NS records.
3. Classify each parent response. A response is a **usable referral** when all of the following hold:
   - TC is clear,
   - RCODE is NOERROR,
   - the answer section is empty,
   - the authority section holds NS records owned by the child zone.

   A response failing any condition contributes neither NS names nor glue. AA is not consulted, since parents that set AA on referrals are still serving a referral.
4. Collect unique child NS names from the authority section of the usable referrals.
5. Read glue items `owner/ip` from the additional section of each usable referral, keeping only owners present in the authority NS set of that same response. Glue is never taken from separate address queries to the parent, so a parent that answers out-of-domain names directly cannot contribute bogus glue. The union of these items over all usable referrals is the glue union. Each usable referral also keeps its own glue items, its source address and its wire length.
6. Group usable referrals by the delegation NS name set they carry:
   - The per-parent key is the sorted set of lowercased NS names from that response's authority section. Glue addresses and TTLs are not part of the key.
   - A parent server that does not respond, or whose response is not a usable referral, contributes no set and is excluded from the comparison.
   - With more than one distinct set, emit `MULTIPLE_DELEGATION_NS_SET` with the distinct-set count and `ns_names`, the NS names not served by every parent (the union of all sets minus their intersection), and one `DELEGATION_NS_SET` per distinct set naming the set elements and the parent servers that served it.
   - With zero or one distinct set, emit nothing. More than one distinct set implies a non-empty `ns_names`, since sets that differ must differ by at least one name.
7. Split parent glue into:
   - in-domain strict glue (`strictGlue`),
   - not-in-domain extended glue (`extendedGlue` grouped by NS name).

   Unless the input is undelegated, and when the parent zone name is known, collect every extended glue item whose owner name is at or below the parent zone name. Their owner names are sibling domain name servers (RFC 9499 section 7). If any exist, emit `SIBLING_GLUE_PRESENT` with `servers`.

   Unless the input is undelegated, compare each usable referral with the glue union. Its omitted items are the glue union items whose owner name is in the authority NS set of that response and that its additional section does not contain. Glue union items for a name outside that NS set are not compared. An omitted item whose owner name is at or below the child zone name is in-domain. When the parent zone name is known, an omitted item whose owner name is at or below the parent zone name and not at or below the child zone name is sibling. Other omitted items are not reported. Per source address, in response order and once per address, emit `IN_DOMAIN_GLUE_OMITTED` when in-domain items were omitted (RFC 9471 section 3.1), then `SIBLING_GLUE_OMITTED` when sibling items were omitted (RFC 9471 section 3.2), each with `address`, `servers` and `size`.
8. Build in-domain NS name set from [`AllNSNames`](../../nameserver-resolution.md#allnsnames), and in-domain child NS servers from [`AllNameservers`](../../nameserver-resolution.md#allnameservers) (respecting enabled IP versions). `AllNameservers` resolves every NS name of the delegation through `GetAddressesFor`, which records the address outcome of a name without an address, and whose walk asks a parent nameserver for the A and AAAA records of a sibling domain name server.
9. Unless the input is undelegated, and when the parent zone name is known, collect each NS name of the usable referrals that is a sibling domain name server (at or below the parent zone name and not at or below the child zone name), has no address in the glue union, and has an address outcome with reason `loop`. If any exist and step 10 emits no `SIBLING_GLUE_DEPENDENCY`, emit `SIBLING_GLUE_CYCLE` with `servers` (RFC 9471 section 3.2: a domain with cyclically dependent sibling name servers fails to resolve when the referral omits their glue).
10. Unless the input is undelegated, and when the parent zone name is known, test whether the child zone Z and a sibling zone S resolve only through sibling glue (RFC 9471 section 3.2). Each check below that fails ends the step with no emission.
    - Every NS name of the usable referrals is at or below Z or is a sibling domain name server, and at least one is a sibling domain name server.
    - No NS name of the usable referrals at or below Z has an address in the glue union.
    - Read the parent referral for S from the query cache of the parent nameservers. For each sibling domain name server in sorted order, for query type A and then AAAA, ask each parent nameserver in order for the name with class IN and no other query option, as the recursor asks, under `no_network`. The referral for S is the first response that meets all of the following: TC is clear, RCODE is NOERROR, the answer section is empty, the authority section contains NS records, S, the owner name of the first of them, is below the parent zone name, the sibling domain name server is at or below S, S is not at or below Z, and Z is not at or below S. The NS names of S are the NS records owned by S in the authority section; the glue of S is the A and AAAA records in the additional section owned by those names.
    - Every NS name of Z is at or below Z or S.
    - Every NS name of S is at or below Z or S, and at least one is at or below Z.
    - No NS name of S at or below S has glue in the referral for S.
    - The sibling glue the zones rely on is the glue union items whose owner name is at or below S, and the glue of S whose owner name is at or below Z. If it is not empty, emit `SIBLING_GLUE_DEPENDENCY` with `domain`, `zone` and `servers`.
11. If [`AllNameservers`](../../nameserver-resolution.md#allnameservers) yields no usable in-domain child NS servers:
   - Materialize child NS server endpoints from in-domain strict glue, respecting enabled IP versions.
   - Query those endpoints for the child-zone NS set and merge any in-domain names into the in-domain NS name set.
12. For each in-domain NS name:
   - Query every in-domain child NS server for A and AAAA with RD off (`getAddrRRs`).
   - `getAddrRRs` emits `NO_RESPONSE` on no response and `CHILD_NS_FAILED` on unusable non-referral/non-NXDOMAIN authoritative behavior.
   - Referral responses trigger recursive fallback lookup and use resulting answer data if available.
   - Otherwise accumulate child authoritative `owner/ip` pairs.
13. If no in-domain address lookup path was usable for any in-domain NS name, emit `CHILD_ZONE_LAME`, emit `TEST_CASE_END`, and return.
14. Compare in-domain glue against child address data (RFC 1034 section 4.2.2), per NS name. Only names carrying at least one glue address take part; a name with no glue anywhere in the union is not compared, and is reported as missing glue by Delegation01 instead. For each such name, in sorted order:
   - Child serves no address record for the name -> emit `MISSING_ADDRESS_CHILD` with `ns`, and compare nothing further for that name.
   - Otherwise, glue addresses the child does not serve -> emit `IN_DOMAIN_ADDR_MISMATCH` with `ns`, `parent_servers` holding only those unconfirmed glue addresses, and `zone_servers` holding the child addresses for that name.
   - Otherwise, child addresses absent from that name's glue accumulate into the aggregate `EXTRA_ADDRESS_CHILD`. A name with an in-domain mismatch contributes nothing, since its `zone_servers` already lists the child addresses.
15. For each not-in-domain NS name in extended glue:
   - Recurse A and AAAA, build child/public `owner/ip` set.
   - A lookup is settled when it returns NOERROR with answer records, or NXDOMAIN or NODATA with AA set. Glue addresses of a family whose lookup is not settled are not compared.
   - If any compared parent glue item for that name is missing from child/public set, emit `NOT_IN_DOMAIN_ADDR_MISMATCH` (RFC 1034 section 4.2.2).
16. If no address fault was found, emit `ADDRESSES_MATCH`. A delegation carrying no glue at all reaches this point with nothing to disagree about and is reported as matching. The delegation NS-set tags from step 6 do not affect this guard.
17. Emit `TEST_CASE_END`.

### Parent Glue and Child Address Lookup (steps 2-12)

{{% expand "Show diagram" %}}
```
queryParentAll(z, "NS")
 +- usable referral test, per response:
      resp.Msg != nil AND NOT resp.TC() AND rcode NOERROR
      AND answer section empty
      AND NS records owned by z in the authority section
      (AA is not consulted)
 +- collect distinct child NS names from the authority section
      of usable referrals
 +- read glue (A / AAAA) from the additional section of the same
      usable referral, keeping only owners in that response's
      authority NS set
      -> (owner lower / addr) glue items

group usable referrals by delegation NS name set (per response):
   resp that is not a usable referral -> not part of any set
   key = sorted lowercased NS names joined by ";" (no glue, no TTL)
   setServers[key] += resp.AnswerFrom (first-seen key order kept)
   >1 distinct key -> ns_names = union(keys) minus intersection(keys)
                      MULTIPLE_DELEGATION_NS_SET (count, ns_names)
                      DELEGATION_NS_SET per key (ns_set_servers, servers)
   0 or 1 distinct key -> no emission

split parent glue by domain relation:
   z.Name.IsInBailiwick(nsName) -> strictGlue[owner/ip]
   otherwise                    -> extendedGlue[nsName] += "owner/ip"

sibling glue (skipped for undelegated input or an unknown parent name):
   extendedGlue items with parentName.IsInBailiwick(nsName)
   non-empty -> SIBLING_GLUE_PRESENT (servers, sorted)

omitted glue (skipped for undelegated input), per usable referral,
once per AnswerFrom, in response order:
   omitted = glue union items for names in this response's NS set
             minus this response's glue items
   z.Name.IsInBailiwick(nsName)                  -> in-domain
   parentName.IsInBailiwick(nsName), name known  -> sibling
   otherwise                                     -> not reported
   in-domain non-empty -> IN_DOMAIN_GLUE_OMITTED (address, servers, size)
   sibling non-empty   -> SIBLING_GLUE_OMITTED (address, servers, size)

build in-domain name set + NS server set:
   inBailiwickNames  = AllNSNames names filtered by IsInBailiwick
   inBailiwickServers = AllNameservers filtered by Net.IPv4 / Net.IPv6 enable
   inBailiwickServers empty AND strict glue available:
       fall back to strictGlue endpoints (filtered by Net.IPv4/IPv6)
       extend inBailiwickNames with names learned from those endpoints

sibling cycle (skipped for undelegated input or an unknown parent name):
   referral NS names with parentName.IsInBailiwick(nsName)
   AND NOT z.Name.IsInBailiwick(nsName)
   AND no glue union item for nsName
   AND AddressOutcome(nsName).Reason == "loop"
   non-empty AND no SIBLING_GLUE_DEPENDENCY
             -> SIBLING_GLUE_CYCLE (servers: ns, loop_name)

sibling dependency (skipped for undelegated input or an unknown parent name):
   every referral NS name in Z or sibling, at least one sibling,
   no in-domain NS name with glue in the union
   cache-only read, no_network set:
      for sibling name (sorted), qtype A then AAAA, parent server:
         first usable referral below parentName to S containing the name
   none cached                                   -> no emission
   NS names of Z all in Z or S
   NS names of S all in Z or S, at least one in Z,
   no NS name of S in S with glue in that referral
   glue = union items owned in S + S referral glue owned in Z
   non-empty -> SIBLING_GLUE_DEPENDENCY (domain, zone, servers)

For each in-domain NS name:
   for each in-domain child NS server:
     getAddrRRs(ns, name, "A")    \
     getAddrRRs(ns, name, "AAAA") /  per qtype:
        +- error / no resp.Msg          -> NO_RESPONSE (child ns), no records
        +- IsRedirect                   -> recurse(z, name, qtype); use answer
        +- AA + NOERROR                 -> use answer records
        +- AA + NXDOMAIN                -> no records (treated as success)
        +- otherwise                    -> CHILD_NS_FAILED (child ns), no records

     records found accumulate into childIBStrings (owner/ip set)
     a child NS attempt is "successful" if neither qtype emitted NO_RESPONSE
     a name's lookups "failed" only if every server failed for both qtypes
     overall "all failed" only if every in-domain name had all-failed lookups
```
{{% /expand %}}

### Domain-Relation Comparison and Final Emission (steps 13-17)

{{% expand "Show diagram" %}}
```
all in-domain lookups failed                -> CHILD_ZONE_LAME
                                                  emit TEST_CASE_END and return

compare in-domain glue per NS name (sorted, only names with glue):
  glueAddrs  = strict glue addresses for the name
  childAddrs = child authoritative addresses for the name
  childAddrs empty -> MISSING_ADDRESS_CHILD (ns); next name
  unconfirmed = glueAddrs NOT in childAddrs
     non-empty -> IN_DOMAIN_ADDR_MISMATCH (ns, parent_servers=unconfirmed,
                                              zone_servers=childAddrs); next name
  ibExtraChild += childAddrs NOT in glueAddrs
  ibExtraChild non-empty -> EXTRA_ADDRESS_CHILD (addresses)

  names with no glue at all are skipped: trimming cannot be told from a
  parent that never had glue, and Delegation01 reports missing glue

not-in-domain (per nsName in extendedGlue, sorted):
  recurse(z, nsName, "A");    add answers to childOOB
  recurse(z, nsName, "AAAA"); add answers to childOOB
  settled = NOERROR with answers, or AA NXDOMAIN / AA NODATA
  for each parent glue string at nsName whose family is settled
  and that is missing from childOOB:
     append to mismatchForGlue and oobMismatch
  mismatchForGlue non-empty
     -> NOT_IN_DOMAIN_ADDR_MISMATCH (parent_servers, zone_servers)

no address fault emitted                  -> ADDRESSES_MATCH

emit TEST_CASE_END
```
{{% /expand %}}

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `ADDRESSES_MATCH` | No address fault was found. A glueless delegation has nothing to disagree about and reaches this tag. |
| `CHILD_NS_FAILED` | Child nameserver response for in-domain address lookup was unusable (non-AA/no referral/no accepted RCODE path). |
| `CHILD_ZONE_LAME` | Every in-domain address lookup path failed for all in-domain NS names. |
| `DELEGATION_NS_SET` | One distinct delegation NS name set (with the parent servers serving it), emitted per set when parents disagree. |
| `EXTRA_ADDRESS_CHILD` | For names that have glue and no in-domain mismatch, the child serves addresses not present in that name's glue. |
| `IN_DOMAIN_ADDR_MISMATCH` | An in-domain name's glue contains addresses the child does not serve, while the child serves at least one address for it. Emitted once per affected name. |
| `IN_DOMAIN_GLUE_OMITTED` | A usable referral does not contain glue that another usable referral contains for an in-domain name in its own authority NS set; RFC 9471 section 3.1 requires all available in-domain glue or TC=1. Emitted once per parent server address. Not emitted for undelegated input. |
| `MISSING_ADDRESS_CHILD` | An in-domain name has glue in the delegation but the child zone serves no address record for it. Emitted once per affected name. |
| `MULTIPLE_DELEGATION_NS_SET` | Responding parent nameservers serve more than one distinct delegation NS name set; RFC 1034 section 4.3.5 distributes zone changes to every authoritative server. |
| `NO_RESPONSE` | A child nameserver did not return a response for an in-domain A/AAAA lookup. |
| `NOT_IN_DOMAIN_ADDR_MISMATCH` | Not-in-domain glue contains addresses not found in a settled recursive A/AAAA lookup. |
| `SIBLING_GLUE_CYCLE` | A sibling domain name server of the usable referrals has no address in the glue union, its address outcome has reason `loop`, and `SIBLING_GLUE_DEPENDENCY` is not emitted; RFC 9471 section 3.2: a domain with cyclically dependent sibling name servers fails to resolve when the referral omits their glue. Emitted once. Not emitted for undelegated input or when the parent zone name is unknown. |
| `SIBLING_GLUE_DEPENDENCY` | Every NS name of the child zone and of a sibling zone is in one of the two zones, each zone has an NS name in the other, neither has an in-domain NS name with glue, and the referrals contain sibling glue (RFC 9471 section 3.2). The referral for the sibling zone is read from the parent nameservers' query cache. Emitted once. Not emitted for undelegated input or when the parent zone name is unknown. |
| `SIBLING_GLUE_OMITTED` | A usable referral does not contain glue that another usable referral contains for a sibling domain name server in its own authority NS set (RFC 9471 section 3.2). Emitted once per parent server address. Not emitted for undelegated input or when the parent zone name is unknown. |
| `SIBLING_GLUE_PRESENT` | Usable referrals include glue whose owner name is at or below the parent zone name and not at or below the child zone name (RFC 9499 section 7). Not emitted for undelegated input. |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `ADDRESSES_MATCH` | `-` | `-` | No arguments. |
| `CHILD_NS_FAILED` | `ns` | `string` | Child nameserver identity (`ns` name only; use `address` for IP) that failed authoritative child lookup requirements. |
| `CHILD_NS_FAILED` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `CHILD_ZONE_LAME` | `-` | `-` | No arguments. |
| `DELEGATION_NS_SET` | `ns_set_servers` | `array<object>` | Structured delegation NS-set elements, one `{ "ns": "..." }` per NS name in the set. |
| `DELEGATION_NS_SET` | `servers` | `array<object>` | Structured parent server endpoints that served this set. |
| `EXTRA_ADDRESS_CHILD` | `addresses` | `array<string>` | Structured `owner/ip` entries found only in child authoritative data. |
| `IN_DOMAIN_ADDR_MISMATCH` | `ns` | `string` | The in-domain nameserver name this mismatch belongs to. |
| `IN_DOMAIN_ADDR_MISMATCH` | `parent_servers` | `array<object>` | Structured list of this name's glue addresses that the child does not serve; each item is `{ "ns": "...", "address": "..." }`. |
| `IN_DOMAIN_ADDR_MISMATCH` | `zone_servers` | `array<object>` | Structured list of the child authoritative addresses for the same name; each item is `{ "ns": "...", "address": "..." }`. |
| `IN_DOMAIN_GLUE_OMITTED` | `address` | `string` | Source address of the referral (`AnswerFrom`). No `ns` argument is emitted: the response does not record the parent nameserver name. |
| `IN_DOMAIN_GLUE_OMITTED` | `servers` | `array<object>` | Sorted in-domain glue union items that the referral does not contain; each item is `{ "ns": "...", "address": "..." }`. |
| `IN_DOMAIN_GLUE_OMITTED` | `size` | `int` | Wire length of the referral in octets. |
| `MISSING_ADDRESS_CHILD` | `ns` | `string` | The in-domain nameserver name that has glue but no address record in the child zone. |
| `MULTIPLE_DELEGATION_NS_SET` | `count` | `int` | Number of distinct delegation NS name sets observed. |
| `MULTIPLE_DELEGATION_NS_SET` | `ns_names` | `array<string>` | Sorted NS names not served by every parent: the union of the observed sets minus their intersection. Never empty when the tag is emitted. |
| `NO_RESPONSE` | `ns` | `string` | Child nameserver identity (`ns` name only; use `address` for IP) with no response. |
| `NO_RESPONSE` | `address` | `string` | Nameserver IP address for the same endpoint. |
| `NOT_IN_DOMAIN_ADDR_MISMATCH` | `parent_servers` | `array<object>` | Structured parent not-in-domain glue endpoint list for one NS name. |
| `NOT_IN_DOMAIN_ADDR_MISMATCH` | `zone_servers` | `array<object>` | Structured recursively resolved endpoint list for the same NS name. |
| `SIBLING_GLUE_CYCLE` | `servers` | `array<object>` | Sibling domain name servers, sorted; each item is `{ "ns": "...", "loop_name": "..." }`, with `loop_name` from the [address outcome](../../nameserver-resolution.md#address-outcomes) of the name. |
| `SIBLING_GLUE_DEPENDENCY` | `domain` | `string` | Tested zone name. |
| `SIBLING_GLUE_DEPENDENCY` | `zone` | `string` | The sibling zone: the owner name of the NS records in the parent referral read from the cache. |
| `SIBLING_GLUE_DEPENDENCY` | `servers` | `array<object>` | Sorted sibling glue the two zones rely on: glue union items owned at or below the sibling zone, and glue of the sibling zone owned at or below the tested zone; each item is `{ "ns": "...", "address": "..." }`. |
| `SIBLING_GLUE_OMITTED` | `address` | `string` | Source address of the referral (`AnswerFrom`). No `ns` argument is emitted: the response does not record the parent nameserver name. |
| `SIBLING_GLUE_OMITTED` | `servers` | `array<object>` | Sorted sibling glue union items that the referral does not contain; each item is `{ "ns": "...", "address": "..." }`. |
| `SIBLING_GLUE_OMITTED` | `size` | `int` | Wire length of the referral in octets. |
| `SIBLING_GLUE_PRESENT` | `servers` | `array<object>` | Sorted sibling glue items from all usable referrals; each item is `{ "ns": "...", "address": "..." }`. |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`Consistency05`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`Consistency05`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `ADDRESSES_MATCH` | `INFO` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `CHILD_NS_FAILED` | `DEBUG` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `CHILD_ZONE_LAME` | `ERROR` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `DELEGATION_NS_SET` | `INFO` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `EXTRA_ADDRESS_CHILD` | `NOTICE` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `IN_DOMAIN_ADDR_MISMATCH` | `ERROR` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `IN_DOMAIN_GLUE_OMITTED` | `WARNING` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). RFC 9471 section 3.1: a referral MUST include all available in-domain glue or set TC=1. |
| `MISSING_ADDRESS_CHILD` | `NOTICE` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `MULTIPLE_DELEGATION_NS_SET` | `WARNING` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `NO_RESPONSE` | `DEBUG` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `NOT_IN_DOMAIN_ADDR_MISMATCH` | `ERROR` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `SIBLING_GLUE_CYCLE` | `ERROR` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). RFC 9471 section 3.2: the zone fails to resolve through these name servers. |
| `SIBLING_GLUE_DEPENDENCY` | `NOTICE` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). RFC 9471 section 3.2: both zones fail to resolve when the parent omits the sibling glue. |
| `SIBLING_GLUE_OMITTED` | `INFO` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). RFC 9471 section 3.2: a referral SHOULD include all available glue and MAY set TC=1 when sibling glue does not fit. |
| `SIBLING_GLUE_PRESENT` | `INFO` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). RFC 9471 section 3.2: a referral SHOULD include all available glue. |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.CONSISTENCY`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: `CS05_*` tag names. Gonemaster: `IN_DOMAIN_ADDR_MISMATCH`, `MISSING_ADDRESS_CHILD`, `EXTRA_ADDRESS_CHILD`, `NOT_IN_DOMAIN_ADDR_MISMATCH`, `ADDRESSES_MATCH`, `MULTIPLE_DELEGATION_NS_SET` and `DELEGATION_NS_SET` for `CS05_ID_ADDR_MISMATCH`, `CS05_ID_ADDR_MISSING`, `CS05_EXTRA_ADDR_CHILD`, `CS05_OOD_ADDR_MISMATCH`, `CS05_NO_MISMATCH_GLUE_ZONE`, `CS05_INCONSISTENT_DELEGATION` and `CS05_DELEGATION`.
  - Upstream: `CS05_CHILD_ZONE_LAME` and `CS05_NO_NS_ADDR_CHILD` at `CRITICAL`. Gonemaster: one `CHILD_ZONE_LAME` at `ERROR`.
  - Upstream: `CS05_OOD_ADDR_MISMATCH` at `WARNING`, compares in both directions, and skips a name whose lookup returns no address. Gonemaster: `ERROR`, reports glue absent from the lookup, including after an authoritative NXDOMAIN or NODATA.
  - Upstream: keys the delegation comparison on NS names and glue, querying parents over TCP first. Gonemaster: keys on NS names only, over UDP with a large EDNS buffer.
  - Upstream: reports missing glue as `CS05_MISSING_GLUE_FOR_NS`, `CS05_MISSING_GLUE_FOR_NS_UNDEL` and `CS05_MISSING_GLUE_FOR_ROOT_NS`. Gonemaster: Delegation01 reports `IN_DOMAIN_GLUE_MISSING`; undelegated input reports `FAKE_DELEGATION_IN_ZONE_NO_IP`.
  - Upstream: suppresses `CS05_NO_MISMATCH_GLUE_ZONE` when any `CS05_*` tag fired. Gonemaster: `ADDRESSES_MATCH` depends on address faults only.
  - Upstream: reports sibling glue only when its addresses mismatch. Gonemaster: `SIBLING_GLUE_PRESENT` at `INFO` lists all sibling glue.
  - Upstream: includes glue in the delegation key, so a parent server whose glue differs from another's is a separate delegation in `CS05_INCONSISTENT_DELEGATION`. Gonemaster: a usable referral that does not contain glue another usable referral contains is reported per parent server address, as `IN_DOMAIN_GLUE_OMITTED` at `WARNING` and `SIBLING_GLUE_OMITTED` at `INFO`.
  - Upstream: has no test of cyclic dependencies between sibling domain name servers. Gonemaster: `SIBLING_GLUE_CYCLE` at `ERROR` when the delegation has no glue for sibling domain name servers whose address lookup ends in a loop, and `SIBLING_GLUE_DEPENDENCY` at `NOTICE` when two sibling zones resolve only through sibling glue (RFC 9471 section 3.2).
- Potential upstream report:
  - `no`

## Implementation Notes

The delegation comparison is bounded by what the protocol lets a server omit without signalling it. Four rules apply, and they differ by section and response type:

- **RFC 9471 section 3.1**: a referral MUST carry all available glue for in-domain names, or set TC=1 when it does not fit.
- **RFC 9471 section 3.2**: sibling-domain glue SHOULD be included; when it does not fit the server MAY set TC=1 but is not obliged to.
- **RFC 9609 section 4.2**: a priming response is an answer and not a referral, so RFC 9471 does not apply; addresses may be omitted from its additional section with no expectation that TC is set.
- **RFC 2181 section 9**: a response with TC=1 may carry the partial RRset that did not fit, so its body must not be consumed; the query is retried over a transport that fits the whole answer.

Deployed parents do omit in-domain referral glue with TC clear, contrary to RFC 9471 section 3.1, so neither lawful trimming nor a compliant TC signal can be assumed. Two consequences follow:

- **Cross-parent equality uses the authority section only**. An incomplete NS RRset can reach the client only together with TC=1 (RFC 2181 section 5.1), so a difference observed between TC-clear authority sections is real. Glue may arrive incomplete with no signal at all, so it cannot key a cross-parent equality check; glue faults are instead reported from the union of glue across all parents, where omission can only hide a fault and never invent one.
- **Omitted glue is reported per parent server, apart from the delegation key**. A usable referral that does not contain a glue union item for a name in its own NS set either omitted available glue or was generated from different zone data. For an in-domain name the first breaks RFC 9471 section 3.1 and the second RFC 1034 section 4.3.5. For a sibling name RFC 9471 section 3.2 permits the omission.
- **The address outcome does not tell omitted sibling glue from present sibling glue**. The recursor uses an A or AAAA RR of an NS name as glue only when the NS name is at or below the referral zone ([Recursor Referrals](../../nameserver-resolution.md#recursor-referrals)), so in a cycle of sibling zones the address outcome of the names has reason `loop` whether or not the referrals contain sibling glue. `SIBLING_GLUE_CYCLE` therefore requires that the glue union has no address for the name, and is not emitted when `SIBLING_GLUE_DEPENDENCY` finds sibling glue that resolves the cycle.
- **The referral for a sibling zone is read from the query cache only**. No query is added for `SIBLING_GLUE_DEPENDENCY`. The recursor asks a parent nameserver for the A or AAAA records of a sibling domain name server with class IN and no other query option, and the response stays in that parent address's per-run query cache. Consistency05 asks each parent nameserver the same question with `no_network` set and a logger that discards its entries; a cache miss returns an error and sends nothing. Both query types are read, since the walk that reaches the parent first can be the AAAA walk.
- **TC-set responses are skipped by this testcase**, not only by the transport. Truncated responses are normally replaced by a TCP retry (`resolver.defaults.fallback`), but with fallback disabled the truncated UDP response is returned as is, and per RFC 2181 section 9 its partial authority section would otherwise fabricate a set difference.

The same asymmetry governs the address comparison:

- **Glue is compared as a union across all parents**, so a name's glue is the set of addresses any parent supplied for it. Trimming can only shrink that union, never add to it, so it can hide a fault but cannot invent one.
- **Names with no glue in the union are not compared at all.** A parent that never had glue for a name cannot be told apart from parents that all trimmed the same name, so comparing such a name would report trimming as a fault. Glue absent from the delegation is reported once per name by Delegation01's `IN_DOMAIN_GLUE_MISSING`.
- **A missing address record is not a wrong one.** Glue that the child zone does not confirm misdirects resolvers and stays an ERROR. A glued name for which the child serves no address at all still resolves while the glue is served, and is reported separately at NOTICE.

## Edge Cases And Limitations
- Glue is taken only from the additional section of a usable referral, so a parent name server that answers out-of-domain names (for example via a catch-all or wildcard zone) does not inject spurious glue and cannot trigger a false `NOT_IN_DOMAIN_ADDR_MISMATCH`.
- A parent server that does not respond, or whose response is not a usable referral, is not part of any delegation NS set; non-response can never produce `MULTIPLE_DELEGATION_NS_SET`. With fewer than two usable referrals the delegation comparison is skipped entirely.
- The delegation NS-set comparison is silent when all responding parents agree; there is no positive confirmation tag, and `ADDRESSES_MATCH` remains governed only by the address comparisons.
- Glue trimmed from the additional section, whether lawfully or not, does not split the delegation, because the per-parent key holds NS names only.
- A parent that is also authoritative for the child zone answers from the answer section instead of referring. `arpa` is the live case: the root servers serve it directly. Such responses are not usable referrals and contribute no delegation set and no glue.
- The root zone is its own parent, so a test of `.` sends priming queries. Per RFC 9609 section 4.1 the responses are answers and not referrals, so they are not usable referrals: a test of the root produces no delegation NS-set finding.
- Undelegated tests produce synthetic, identical delegations, so the delegation NS-set comparison stays silent there.
- `CHILD_ZONE_LAME` short-circuits testcase execution and suppresses later mismatch checks when no usable in-domain address lookup path was found.
- In-domain mismatch reporting is per NS name: a zone with several names carrying wrong glue produces one `IN_DOMAIN_ADDR_MISMATCH` per name, each naming only that name's unconfirmed addresses.
- A name with `IN_DOMAIN_ADDR_MISMATCH` contributes nothing to `EXTRA_ADDRESS_CHILD`.
- A name whose glue lacks a family the child serves also gets `IN_DOMAIN_GLUE_MISSING_IPV4` or `IN_DOMAIN_GLUE_MISSING_IPV6` from Delegation01, per name; `EXTRA_ADDRESS_CHILD` lists the same addresses in aggregate.
- A not-in-domain lookup that times out, fails, or returns a non-authoritative empty answer leaves that family's glue uncompared. An authoritative NXDOMAIN or NODATA still reports the glue as a mismatch.
- A zone whose parents supply no usable glue, including the root zone and a delegation whose nameservers are all not-in-domain, has nothing to compare and reports `ADDRESSES_MATCH`.
- Not-in-domain mismatch reporting is per NS name group; each emission includes full parent list for that group.
- `SIBLING_GLUE_PRESENT` lists the union of sibling glue over all usable referrals. A parent may omit sibling glue under RFC 9471 section 3.2 and then contributes nothing. When every parent omits it, the tag is not emitted.
- Glue for an owner name outside the parent zone (an unrelated name server, RFC 9499 section 7) is compared as not-in-domain glue but not listed in `SIBLING_GLUE_PRESENT`.
- `SIBLING_GLUE_PRESENT` is emitted before any child lookup, so `CHILD_ZONE_LAME` does not suppress it.
- With undelegated input the parent referral is synthesized from the supplied nameservers, so `SIBLING_GLUE_PRESENT` is not emitted.
- `ADDRESSES_MATCH` does not depend on `SIBLING_GLUE_PRESENT`.
- `IN_DOMAIN_GLUE_OMITTED` and `SIBLING_GLUE_OMITTED` compare each usable referral with the glue union. With fewer than two usable referrals, or when every usable referral contains the same glue items, neither tag is emitted.
- A name outside the authority NS set of a referral is not compared for that referral; `MULTIPLE_DELEGATION_NS_SET` reports the NS set difference.
- A name whose glue every usable referral omits is not in the glue union and is reported by neither tag. Delegation01 reports an in-domain name without glue as `IN_DOMAIN_GLUE_MISSING`.
- Two parent servers that return different addresses for one name each lack the address of the other, so each gets an entry. `IN_DOMAIN_ADDR_MISMATCH` reports the address the child zone does not serve.
- A parent server that omits all glue gets one `IN_DOMAIN_GLUE_OMITTED` entry listing every in-domain glue union item, and one `SIBLING_GLUE_OMITTED` entry when the glue union has sibling items.
- Glue for an unrelated name server (RFC 9499 section 7) is reported by neither tag.
- A TC-set response and a response that is not a usable referral are not compared and contribute no glue union items.
- The parent server is identified by the source address of its response. Responses from one address are reported once.
- The parent referral query advertises an EDNS payload size of 1232 octets; `size` is the wire length of the referral returned.
- `IN_DOMAIN_GLUE_OMITTED` and `SIBLING_GLUE_OMITTED` are emitted before any child lookup, so `CHILD_ZONE_LAME` does not suppress them.
- With undelegated input the parent referral is synthesized from the supplied nameservers, so neither tag is emitted.
- `ADDRESSES_MATCH` does not depend on `IN_DOMAIN_GLUE_OMITTED` or `SIBLING_GLUE_OMITTED`.
- Disabled IP versions affect child authoritative probes indirectly by filtering queried child servers.
- `SIBLING_GLUE_CYCLE` reads the address outcome recorded by the lookups of the run. A name with no outcome, or with a reason other than `loop`, is not reported. A loop through more than two zones is reported.
- A sibling domain name server with glue in the union is not reported by `SIBLING_GLUE_CYCLE`.
- `SIBLING_GLUE_DEPENDENCY` covers two zones and does not report a ring of three or more zones. `SIBLING_GLUE_CYCLE` reports the sibling domain name servers of such a ring that have no glue in the union.
- When the child zone or the sibling zone has an NS name outside both zones, `SIBLING_GLUE_DEPENDENCY` is not emitted.
- A zone with an in-domain NS name that has glue resolves without sibling glue, so `SIBLING_GLUE_DEPENDENCY` is not emitted. An in-domain NS name without glue does not prevent the emission; Delegation01 reports the missing glue.
- When neither referral contains the sibling glue, the zones do not resolve: `SIBLING_GLUE_DEPENDENCY` is not emitted, and `SIBLING_GLUE_CYCLE` reports the names whose outcome has reason `loop`.
- The NS names and glue of the sibling zone come from one cached referral. `SIBLING_GLUE_DEPENDENCY` is not emitted when the cache of no parent nameserver contains a usable referral for a sibling domain name server, for example when the parent is also authoritative for the sibling zone and answers instead of referring.
- When only the referral for the sibling zone contains sibling glue, a resolver that uses sibling glue resolves both zones through it: `SIBLING_GLUE_DEPENDENCY` is emitted and `SIBLING_GLUE_CYCLE` is not.
- `SIBLING_GLUE_CYCLE` and `SIBLING_GLUE_DEPENDENCY` are emitted before any child lookup, so `CHILD_ZONE_LAME` does not suppress them.
- `ADDRESSES_MATCH` does not depend on `SIBLING_GLUE_CYCLE` or `SIBLING_GLUE_DEPENDENCY`.
