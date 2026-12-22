# Nameserver Resolution Reference

Testcase specifications refer to several distinct views of the nameservers
that serve a zone. The views are not interchangeable; each testcase picks
the view that matches what is actually being verified.

This page is the single source of truth for those names. Testcase specs
link symbol mentions back to the matching section below.

The functions in this page live in [`engine/nsdiscovery`](https://codeberg.org/pawal/gonemaster/src/branch/main/engine/nsdiscovery)
except `Zone.GlueNames` and `Zone.ApexNSNames`, which are methods on
`*zone.Zone` in [`engine/zone`](https://codeberg.org/pawal/gonemaster/src/branch/main/engine/zone).

A nameserver address in IPv4-mapped IPv6 form (RFC 4291 section 2.5.5.2)
is queried as its embedded IPv4 address: the IPv4 switch of the profile
governs it, and it shares that address's cache. Views of
`nameserver.Nameserver` values convert it to that IPv4 address; views of
`NSItem` values keep the IPv6 form of the AAAA record.

## GlueNameservers

Nameservers from the parent's delegation glue, as name+address pairs.
The parent's claim about who serves the zone.

```go
func GlueNameservers(ctx context.Context, z *zone.Zone) ([]nameserver.Nameserver, error)
```

Equivalent to `z.Glue(ctx)` with a nil-zone guard. Returns an error if
`z` is nil; otherwise propagates errors from the underlying zone lookup.
A name whose address lookup ends on a CNAME error is left out of the list,
and `z.GlueCNAMEErrors()` returns that error; the list is not an error.

The names come from `GlueNames`. The recursor resolves each name's A
and AAAA records from the root. For the root zone the addresses come
from the bundled root hints, and in an undelegated test from the
supplied data; the addresses of each name are deduplicated and sorted in
byte order of the presentation form.

Source: `engine/nsdiscovery/nsdiscovery.go`.

## GlueNames

Glue NS names from the parent zone, names only.

```go
func (z *Zone) GlueNames(ctx context.Context) ([]dnsname.Name, error)
```

Method on `*zone.Zone`. Returns the cached glue names for the zone or
fetches them from the parent on first call.

Source: `engine/zone/zone.go`.

## ApexNameservers

Nameservers resolved from the child zone's own apex NS RRset, as
name+address pairs. The child's claim about itself.

```go
func ApexNameservers(ctx context.Context, z *zone.Zone) ([]nameserver.Nameserver, error)
```

Equivalent to `z.NS(ctx)` with a nil-zone guard. Each name's A and AAAA
records are resolved from the root through the recursor; for an in-domain
name the walk reaches the child's servers through the parent's glue, so
the addresses are the child's own records. An undelegated test returns
the supplied glue instead. A name whose address lookup ends on a CNAME
error is left out of the list, and `z.NSCNAMEErrors()` returns that error.

Source: `engine/nsdiscovery/nsdiscovery.go`.

## ApexNSNames

Apex NS names from the zone itself, names only.

```go
func (z *Zone) ApexNSNames(ctx context.Context) ([]dnsname.Name, error)
```

Method on `*zone.Zone`. Returns the union of NS names reported at the
zone apex by every authoritative server, deduplicated case-insensitively
and sorted. Differs from `NSNames`, which stops at the first successful
response.

Source: `engine/zone/zone.go`.

## AllNameservers

Deduplicated union of `GlueNameservers` and `ApexNameservers`. The
zone's combined view, as name+address pairs.

```go
func AllNameservers(ctx context.Context, z *zone.Zone) ([]nameserver.Nameserver, error)
```

The dedup key is the lower-cased `name/address` string, so the same
name with two different addresses is kept as two entries. Output is
sorted by that same key.

Source: `engine/nsdiscovery/nsdiscovery.go`.

## AllNSNames

Deduplicated union of `Zone.GlueNames` and `Zone.ApexNSNames`. The
zone's combined view, names only.

```go
func AllNSNames(ctx context.Context, z *zone.Zone) ([]dnsname.Name, error)
```

Names are lowercased and sorted lexicographically. If either underlying
call returns an error, the error is propagated and no result is
returned.

Source: `engine/nsdiscovery/nsdiscovery.go`.

## DelegationNameservers

Parent-queried delegation view of the zone's nameservers, with
domain-aware address resolution. Appropriate for delegation
consistency checks that need the parent's authoritative answer.

```go
func DelegationNameservers(ctx context.Context, z *zone.Zone) ([]NSItem, error)
```

Returns `NSItem` values pairing names with addresses from in-domain
glue (if present) and not-in-domain recursive resolution (for
not-in-domain names). Result is sorted and deduplicated.

An unreachable delegation chain returns an empty slice with a nil
error; callers must check `len()`.

Source: `engine/nsdiscovery/delegation.go`.

## ZoneNameservers

Authoritative AA NS at the apex, paired with in-domain and
not-in-domain addresses via recursion.

```go
func ZoneNameservers(ctx context.Context, z *zone.Zone) ([]NSItem, error)
```

Queries the delegation servers for the apex NS RRset, keeps only
responses with AA set, and pairs the resulting names with addresses.
Differs from `DelegationNameservers` in that the names come from the
child zone's own apex NS RRset, not the parent's delegation. Useful for
detecting lame delegations where parent and child disagree.

Source: `engine/nsdiscovery/delegation.go`.

## ParentNameservers

The parent zone's own nameservers, found by walking the delegation
chain from the root down to the parent of `z`.

```go
func ParentNameservers(ctx context.Context, z *zone.Zone) ([]nameserver.Nameserver, error)
```

Results are memoised in a `Cache` attached to the context via
`WithCache` (one cache per engine run, isolated between runs). With no
cache attached, every call re-walks the chain.

For the root zone and zones whose names appear in the recursor's
fake-address map (undelegated test setups), an empty slice and nil
error are returned without caching.

If an intermediate name returns `NXDOMAIN` with AA set, the walker
probes the same server once at `z.Name` and, if it answers with a
referral (NS records for the child zone in the authority section),
accepts that server as the parent. This handles the RFC 8020
contradiction where a parent denies an empty non-terminal but still
holds a working delegation at the child. Without the probe, every NS
in such a parent would be discarded and the delegation view exposed to
downstream tests would be empty; Basic01 names the same condition with
`B01_PARENT_NXDOMAIN_HIDES_DELEGATION`.

Source: `engine/nsdiscovery/parent.go`.

## Recursor Referrals

The recursor walks from the root, or from given nameservers, towards the
query name (RFC 1034 section 5.3.3). A NOERROR response with an empty answer
section, NS RRs in the authority section and no SOA RR there is a referral.

- The referral zone is the owner of the first NS RR in the authority section.
  NS RRs of another owner, and NS RRs in other sections, are not part of the
  referral.
- The walk follows a referral only when the referral zone contains the query
  name and is deeper than the last zone the walk followed. A referral to the
  root, to a zone the walk has followed, or to a zone that does not contain
  the query name is skipped, and the walk asks its next server.
- A response with RCODE REFUSED or SERVFAIL shows a server failure (RFC 1034
  section 5.3.3, step 4d), and the walk asks its next server. When the walk
  has no server left, the lookup returns one of these responses.
- An A or AAAA RR of an NS name is glue when the NS name is at or below the
  referral zone (RFC 1034 section 4.3.2). The recursor resolves an NS name
  without glue in a lookup of its own.
- An A or AAAA RR of an NS name that is not at or below the referral zone, and
  is at or below the zone of the servers that sent the referral, is sibling
  glue (RFC 9471 section 2.2). The walk sends its query to the sibling glue
  addresses of an NS name only when the lookup of that name gives no address.
  The lookup of the name does not return these addresses, and the stop of
  that lookup is then not a loop of an [address outcome](#address-outcomes).
  A walk that starts at servers whose zone is not known uses no sibling glue.
- The addresses of an NS name, and the CNAME RRs that lead to them, come from
  the answer section of a NOERROR response to that lookup only (RFC 2181
  section 5.4.1). A response with another RCODE gives no addresses.
- When `resolver.defaults.unordered` is false and `resolver.defaults.parallel`
  is above 1, the A and AAAA walks of a lookup that no other lookup started
  run in parallel. The A and AAAA walks of a lookup started on a chain run in
  turn.
- The walk follows at most 20 referrals; the next one ends it and logs
  `LOOP_PROTECTION` in module `SYSTEM`.
- The chain of a lookup is the lookup and every lookup it starts for the
  address of an NS name without glue or for a CNAME target. A lookup of a name
  and type that a lookup on the same chain has started, whether or not it has
  finished, returns no response at once, as RFC 1034 section 5.3.3 requires a
  resolver to bound the work of a request. It logs `LOOP_PROTECTION` in module `SYSTEM` with
  `caller`, `intermediate_query_name`, the name, and, for the lookup of an NS
  name without glue, `zone_name`, the zone whose referral names it.

Source: `engine/recursor/recurse.go`, `engine/recursor/resolve.go`.

## Address Outcomes

When the A and AAAA lookups of `Recursor.GetAddressesFor` give no address for
an NS name, the recursor records why. The record lasts for the run: the next
lookup of the name replaces it, and a lookup that gives an address removes it.
A lookup that ends on an error other than a CNAME error records nothing.
Testcases read the record with `AddressOutcome`; reading it sends no query.

```go
func (r *Recursor) AddressOutcome(name string) (AddressOutcome, bool)
```

The reason is the first row whose condition is true.

| Reason | Condition | Further field |
|---|---|---|
| `cname` | A lookup ends on a CNAME error. | `detail`: `loop`, `loop-outer`, `broken-chain` or `qtype-mismatch` as defined for `CNAME_TARGET_UNRESOLVED` in [basic01](tests/basic/basic01.md); `too-many`, more CNAME RRs in one answer than the engine follows; `chain-too-long`, more CNAME hops than the engine follows. |
| `nxdomain` | A lookup returns RCODE NXDOMAIN. | |
| `nodata` | Both lookups return RCODE NOERROR, and no answer section contains an address RR of the name or of a CNAME target of the name. | |
| `loop` | The A or AAAA lookup of the name fails on a loop, as defined below. | `loop_name`: the lowest name, in byte order of the lowercased presentation form, at which one of the loops closes. |
| `limit` | The lookup reaches the `queries_per_lookup` bound of [Fan-out Limits](#fan-out-limits). | |
| `rcode` | A lookup returns RCODE REFUSED or SERVFAIL, the response of the last server the walk asked. | `detail`: the RCODE mnemonic. |
| `no-response` | No row above applies: no server on the chain returned a response. | |

A walk of the chain fails on a loop when it ends without a response of RCODE
NOERROR or NXDOMAIN and one of the following holds:

- It stops at once on a name that an enclosing address lookup on the chain is
  resolving. The loop closes at that name.
- It reaches the referral bound. The loop closes at the name the walk resolves.
- The walk sent no query to a server of the NS set it asked last, and the
  address lookup of at least one of those servers failed on a loop.
- It stops at once on a name whose address lookup on the chain has finished and
  failed on a loop.

An address lookup fails on a loop when its A or AAAA walk does. A stop the walk
recovers from is not a loop: when the walk sent a query to a server of the last
NS set, the walk fails as that server answered, with `rcode` or `no-response`.
A query that the `queries_per_lookup` bound stops counts as not sent.

A query that the `addresses_per_run` bound does not send reads as no response,
so a name cut by that bound has `no-response`. A name of undelegated data is
not resolved through `GetAddressesFor` and has no record.

Source: `engine/recursor/outcome.go`.

## Fan-out Limits

A run bounds the nameserver names and addresses it takes from DNS
responses and the queries of one recursor lookup, after RFC 1034 section 5.3.3, which requires a resolver to bound
the packets it sends even when the data it follows is misconfigured. The
bounds have no protocol counterpart; their values are implementation
defined.

| Bound | Value | Set |
|---|---|---|
| `ns_names_per_zone` | 32 | The NS names of one zone: [GlueNames](#gluenames), [ApexNSNames](#apexnsnames), the apex NS names of `Zone.NS`, a referral the recursor follows, an NS RRset of the parent walk, and the names of [DelegationNameservers](#delegationnameservers) and [ZoneNameservers](#zonenameservers). |
| `addresses_per_ns` | 16 | The addresses of one NS name, from glue or from address resolution. |
| `addresses_per_run` | 512 | The distinct nameserver addresses one run queries. |
| `queries_per_lookup` | 2000 | The queries one recursor lookup sends, including the lookups it starts for the addresses of NS names and for CNAME targets. |

A set of names is lowercased and a set of addresses is taken as is; either
set is deduplicated, sorted in byte order of the presentation form, and cut
after the bound. A name or address past the cut is absent from the set and is
not queried through it.

The run bound counts an address when the run first queries it, before any
cache is read. A query to a further address is not sent and reads as no
response. When the run queries in parallel, which addresses fall past this
bound depends on the order of the queries.

The lookup bound counts a query when the recursor sends it, before any
cache is read. A further query of the lookup is not sent and reads as no
response. The recursor does not cache the result of a lookup that reached
the bound.

When a bound cuts a set, the run logs `LIMIT_REACHED` in module `SYSTEM` at
level `NOTICE`. The entry does not change the score. It is logged at most
once per testcase, bound and name, in the testcase whose work first cuts the
set; a set computed once per run reports its cut once.

| Argument | Type | Meaning |
|---|---|---|
| `bound` | `string` | The bound, as named in the table above, in [DNSSEC Limits](#dnssec-limits) or in [Zone Transfers](#zone-transfers). |
| `limit` | `int` | The value of the bound. |
| `count` | `int` | The size of the set before the cut; for `addresses_per_run` and `queries_per_lookup`, the bound plus one; for `nsec3_iterations`, the iteration count; for `keys_per_tag`, the DNSKEYs with the key tag and algorithm of the RRSIG; for `rrsigs_per_rrset`, the RRSIGs over the RRset; for `keys_per_answer`, the DNSKEY records in the answer; for `records_per_transfer` and `octets_per_transfer`, the bound plus one. |
| `domain` | `string` | The zone whose names, or the NS name whose addresses, the bound cut; for `addresses_per_run`, the NS name of the first query not sent; for `queries_per_lookup`, the name the lookup resolves; for a DNSSEC bound, the zone under test; for a transfer bound, the zone transferred. |

Source: `engine/nameserver/limits.go`, `engine/recursor/budget.go`.

### DNSSEC Limits

DNSSEC testcases log `LIMIT_REACHED` for the bounds below, each defined in the
Implementation Notes of the testcases named, at most once per testcase and
bound. The Edge Cases of each testcase state the effect on its verdicts.

| Bound | Value | Testcases |
|---|---|---|
| `nsec3_iterations` | 50 | DNSSEC07, DNSSEC10, DNSSEC20, DNSSEC22 |
| `keys_per_tag` | 4 | DNSSEC02, DNSSEC07, DNSSEC08, DNSSEC09, DNSSEC10, DNSSEC16, DNSSEC17, DNSSEC21, DNSSEC22, DNSSEC24 |
| `rrsigs_per_rrset` | 8 | DNSSEC02, DNSSEC07, DNSSEC08, DNSSEC09, DNSSEC10, DNSSEC16, DNSSEC17, DNSSEC21, DNSSEC22, DNSSEC24 |
| `keys_per_answer` | 16 | DNSSEC19 |

## Zone Transfers

`Nameserver.AXFR` passes the RRs of a zone transfer, in order, to a callback.
A transfer is complete when it ends with the terminating SOA RR (RFC 5936
section 2.2).

- When the callback stops the transfer, the connection is closed at once and
  no error is returned.
- A transfer that ends before the terminating SOA RR returns an error.
- A transfer that reaches a bound below returns an error.

| Bound | Value | Set |
|---|---|---|
| `records_per_transfer` | 100000 | The RRs delivered to the callback. |
| `octets_per_transfer` | 16777216 | The octets read from the connection, length fields included. |
| transfer time | 4 times `resolver.defaults.timeout` | The time from the established connection. |

A size bound logs `LIMIT_REACHED` as in [Fan-out Limits](#fan-out-limits);
the transfer time logs no entry. The run cache records a transfer that
returns an error as failed.

Source: `engine/nameserver/axfr.go`, `engine/nameserver/limits.go`.
