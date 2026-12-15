# Nameserver06

Status: Final

## Purpose
- Verify that NS names discovered from delegation/child data can be resolved to at least one IP address.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - NS names from [`z.GlueNames(ctx)`](../../nameserver-resolution.md#gluenames) and [`z.ApexNSNames(ctx)`](../../nameserver-resolution.md#apexnsnames).
  - Resolved nameserver data from [`AllNameservers`](../../nameserver-resolution.md#allnameservers).
  - The [address outcomes](../../nameserver-resolution.md#address-outcomes) the recursor recorded in the run.
- Profile/config knobs that affect behavior:
  - No direct profile knob in this testcase.

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Read names from [`z.GlueNames`](../../nameserver-resolution.md#gluenames) (delegation) and [`z.ApexNSNames`](../../nameserver-resolution.md#apexnsnames) (child), lowercase each name, and build unique union `allNames`.
3. Read resolved nameserver list from [`AllNameservers`](../../nameserver-resolution.md#allnameservers), lowercase each nameserver name, and build set `withIP`. When `z.ApexNSNames` or `AllNameservers` returns a CNAME error, the testcase does not end: `allNames` has the delegation names only when `z.ApexNSNames` returned the error, and `withIP` is built from one address lookup per name in `allNames`, in sorted order. A name with a CNAME error has no address. A name with undelegated addresses is in `withIP` without a lookup.
4. Build sorted `withoutIP` list for names in `allNames` that are not present in `withIP`. Each NS name designates a host (RFC 1035 section 3.3.11).
5. For each name in `withoutIP`, read the [address outcome](../../nameserver-resolution.md#address-outcomes) of the name. When the recursor recorded one, the `servers` item of the name gets `reason`, and `loop_name` or `detail` when the outcome has one. Reading the outcome sends no query.
6. Emit one of:
   - `CAN_NOT_BE_RESOLVED` when `withoutIP` is non-empty and `withIP` is non-empty.
   - `NO_RESOLUTION` when `withIP` is empty.
   - `CAN_BE_RESOLVED` otherwise.
7. Emit `TEST_CASE_END`.

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `CAN_BE_RESOLVED` | All discovered names are resolved under current method outputs. |
| `CAN_NOT_BE_RESOLVED` | At least one discovered nameserver name failed to resolve and at least one resolved successfully. |
| `NO_RESOLUTION` | No resolved nameserver entries were available. |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `CAN_BE_RESOLVED` | `-` | `-` | No arguments. |
| `CAN_NOT_BE_RESOLVED` | `servers` | `array<object>` | Unresolved nameserver names, lowercase and sorted; each item is `{ "ns": "..." }`, with `reason` (`string`) when the recursor recorded an address outcome for the name, `loop_name` (`string`) when `reason` is `loop`, and `detail` (`string`) when `reason` is `cname` or `rcode`, as defined in [Address Outcomes](../../nameserver-resolution.md#address-outcomes). |
| `NO_RESOLUTION` | `servers` | `array<object>` | Unresolved nameserver names, lowercase and sorted; each item is `{ "ns": "..." }`, with `reason` (`string`) when the recursor recorded an address outcome for the name, `loop_name` (`string`) when `reason` is `loop`, and `detail` (`string`) when `reason` is `cname` or `rcode`, as defined in [Address Outcomes](../../nameserver-resolution.md#address-outcomes). |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`Nameserver06`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`Nameserver06`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `CAN_BE_RESOLVED` | `INFO` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `CAN_NOT_BE_RESOLVED` | `ERROR` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `NO_RESOLUTION` | `ERROR` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.NAMESERVER`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: describes failure when any nameserver name does not resolve. Gonemaster: distinguishes partial failure (`CAN_NOT_BE_RESOLVED`) from complete failure (`NO_RESOLUTION`) and also emits explicit success (`CAN_BE_RESOLVED`).
  - Upstream: special requirements mention transport-disable handling. Gonemaster: has no direct transport-disabled branch in this testcase; it uses resolved data produced by methods.
  - Upstream: does not explicitly describe testcase boundary markers. Gonemaster: emits `TEST_CASE_START` and `TEST_CASE_END`.
  - Upstream: `CAN_NOT_BE_RESOLVED` has `nsname_list` and `NO_RESOLUTION` has `names`, each a string of NS names. Gonemaster: both tags have `servers`, and an item has `reason`, with `loop_name` or `detail`, when the recursor recorded an address outcome for the name.
- Potential upstream report:
  - `no`

## Edge Cases And Limitations
- Name comparisons are case-insensitive (all names lowercased before set operations).
- If both `allNames` and `withIP` are empty, `NO_RESOLUTION` is emitted without a `servers` argument.
- Resolution quality depends entirely on upstream method outputs ([`z.GlueNames`](../../nameserver-resolution.md#gluenames), [`z.ApexNSNames`](../../nameserver-resolution.md#apexnsnames), [`AllNameservers`](../../nameserver-resolution.md#allnameservers)).
- A `loop` reason requires that the walk sent no query to a server of its last NS set. When a server of that set times out or answers REFUSED or SERVFAIL, the reason is `no-response` or `rcode`, even when another server of the set is unreachable through a loop.
- The `reason` of an item is the outcome of the last address lookup of the name in the run. A name the recursor did not look up has no `reason`: a name of undelegated data, or an apex NS name absent from the first NS response `Zone.NS` reads.
- A CNAME error in the address lookup of an NS name ends `Zone.Glue` and `Zone.NS` with that error. The testcase then looks up each name on its own (step 3), and the item of that name has reason `cname`. The apex NS names are not read in that run, because `z.ApexNSNames` needs the nameserver list; a name that only the child zone lists is not reported.
- The lookups of step 3 are the lookups `Zone.Glue` and `Zone.NS` send when no name has a CNAME error; the per-run cache answers the ones already sent.
