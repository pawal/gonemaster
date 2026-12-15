# Delegation03

Status: Final

## Purpose
- Check how large a synthesized maximal referral response is relative to the 512-byte non-EDNS UDP payload limit and the 1232-byte EDNS payload size, and grade it accordingly.
- The additional section contains all glue for in-domain name servers. RFC 9471 section 3.1: a name server generating a referral MUST include all available glue for in-domain name servers in the additional section, or MUST set TC=1 if constrained by message size.

## Preconditions And Inputs
- Preconditions:
  - A `zone.Zone` object is available.
- Required inputs:
  - Parent zone object from `z.Parent(ctx)`.
  - Delegation NS names from [`z.GlueNames(ctx)`](../../nameserver-resolution.md#gluenames).
  - Delegation addressed NS from [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers).
- Profile/config knobs that affect behavior:
  - No direct profile knob in this testcase.
  - Size thresholds are fixed by `constants.UDPPayloadLimit` (512) and `constants.EDNSUDPPayloadDNSSECDefault` (1232).

## Algorithm And Decision Flow
1. Emit `TEST_CASE_START`.
2. Build a maximally long qname under the tested zone apex.
3. Build a DNS message with question `<max-length-name> IN NS`.
4. Add NS records for all names from [`z.GlueNames`](../../nameserver-resolution.md#gluenames) into the authority section.
5. Get parent zone from `z.Parent(ctx)`; if parent is missing, return an error.
6. Read delegation addressed NS from [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers).
7. Add the in-domain glue to the additional section: for each delegation addressed NS whose name is at or below the tested zone name, one `A` record for an IPv4 address and one `AAAA` record for an IPv6 address, `A` records first.
8. For each address family with no address in step 7, if the delegation NS list of that family is non-empty and all its names are at or below the parent zone name:
   - Add one record of that family to the additional section, using the first nameserver of that family.
   - No other sibling glue is added (RFC 9471 section 3.2 permits its omission).
9. Pack wire format with compression enabled and measure packet size.
10. Emit one of:
    - `REFERRAL_SIZE_TOO_LARGE` when packed size `> 1232`.
    - `REFERRAL_SIZE_LARGE` when packed size `> 512` and `<= 1232`.
    - `REFERRAL_SIZE_OK` otherwise (packed size `<= 512`).
11. Emit `TEST_CASE_END`.

### Synthetic Referral Build and Size Check (steps 2-11)

{{% expand "Show diagram" %}}
```
build qname = maxLengthNameFor(z.Name)   (FQDN padded to constants.FQDNMaxLength)
build msg with question <qname> IN NS

authority section:
   for each name in z.GlueNames -> add NS RR (owner = z.Name)

parent = z.Parent(ctx)
parent absent -> return error (testcase aborts)

delNS = GlueNameservers

inDomain = entries of delNS whose NS name is in-domain(z.Name)

for family in (IPv4 -> A, IPv6 -> AAAA):
   glue = filterByIPVersion(inDomain, family)
   glue empty:
      all = filterByIPVersion(delNS, family)
      all non-empty AND every NS name in all is in-domain(parent.Name)
        -> glue = all[0]
   add one RR of the family per entry in glue

pack msg with compression; size = len(packed)
   size >  constants.EDNSUDPPayloadDNSSECDefault (1232) -> REFERRAL_SIZE_TOO_LARGE (size)
   size >  constants.UDPPayloadLimit (512)              -> REFERRAL_SIZE_LARGE     (size)
   size <= 512                                          -> REFERRAL_SIZE_OK        (size)

emit TEST_CASE_END
```
{{% /expand %}}

## Emitted Tags (Possible Set)
| Tag | Emitted when |
| --- | --- |
| `REFERRAL_SIZE_OK` | Synthesized packed referral size, with all in-domain glue (RFC 9471 section 3.1), is within the 512-byte non-EDNS UDP limit. |
| `REFERRAL_SIZE_LARGE` | Synthesized packed referral size, with all in-domain glue (RFC 9471 section 3.1), exceeds 512 bytes, the UDP limit without EDNS (RFC 1035 section 4.2.1), but fits within the 1232-byte EDNS payload size. |
| `REFERRAL_SIZE_TOO_LARGE` | Synthesized packed referral size, with all in-domain glue, exceeds the 1232-byte EDNS payload size (RFC 9715 appendix A). RFC 9471 section 3.1: a name server MUST include all available in-domain glue or MUST set TC=1 if constrained by message size. |
| `TEST_CASE_END` | Testcase completion marker is emitted. |
| `TEST_CASE_START` | Testcase start marker is emitted. |

## Tag Arguments
| Tag | Argument key | Type | Meaning |
| --- | --- | --- | --- |
| `REFERRAL_SIZE_OK` | `size` | `int` | Packed referral size in bytes. |
| `REFERRAL_SIZE_LARGE` | `size` | `int` | Packed referral size in bytes. |
| `REFERRAL_SIZE_TOO_LARGE` | `size` | `int` | Packed referral size in bytes. |
| `TEST_CASE_END` | `testcase` | `string` | Testcase display name (`Delegation03`). |
| `TEST_CASE_START` | `testcase` | `string` | Testcase display name (`Delegation03`). |

## Severity Levels Per Tag
| Tag | Level | Notes |
| --- | --- | --- |
| `REFERRAL_SIZE_OK` | `INFO` | Default from `share/profile.json` (`test_levels.DELEGATION`). |
| `REFERRAL_SIZE_LARGE` | `INFO` | Default from `share/profile.json` (`test_levels.DELEGATION`). |
| `REFERRAL_SIZE_TOO_LARGE` | `WARNING` | Default from `share/profile.json` (`test_levels.DELEGATION`). |
| `TEST_CASE_END` | `DEBUG` | Default from `share/profile.json` (`test_levels.DELEGATION`). |
| `TEST_CASE_START` | `DEBUG` | Default from `share/profile.json` (`test_levels.DELEGATION`). |

## Differences From Upstream
- Differences (Upstream vs Gonemaster):
  - Upstream: describes at most one A and one AAAA record in the additional section. Gonemaster: adds every address of an in-domain NS name from [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers), as RFC 9471 section 3.1 requires; tracked as `DIV-DEL03-REQUIRED-GLUE` in [known-behavior-divergences.md](../../known-behavior-divergences.md).
  - Upstream: describes adding one A/AAAA record with any address when conditions are met. Gonemaster: for a family with no in-domain glue address, adds one record using the first available NS address from [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers) for that family.
  - Upstream: does not describe testcase boundary debug markers. Gonemaster: emits `TEST_CASE_START` and `TEST_CASE_END`.
  - Upstream: `REFERRAL_SIZE_OK` up to 512 bytes and `REFERRAL_SIZE_TOO_LARGE` at `WARNING` above. Gonemaster: `REFERRAL_SIZE_LARGE` at `INFO` from 513 to 1232 bytes, and `REFERRAL_SIZE_TOO_LARGE` at `WARNING` above 1232 bytes; tracked as `DIV-DEL03-512-BAND` in [known-behavior-divergences.md](../../known-behavior-divergences.md).
- Potential upstream report:
  - `yes`
- If yes, include:
  - Upstream expected behavior: the measured referral contains all available glue for in-domain name servers (RFC 9471 section 3.1).
  - Gonemaster observed behavior: the additional section contains every in-domain glue address; a delegation with several in-domain names can move to a larger size class.
  - evidence: `engine/test/delegation/delegation_test.go` (`TestDelegation03InDomainGlue`).
  - report status: `not filed`.

## Edge Cases And Limitations
- This testcase does not send network queries; it evaluates synthesized packet size only.
- An in-domain glue address is added even when another NS name of the same family is not at or below the parent zone name.
- The one-record rule of step 8 applies only to a family with no in-domain glue address. When that family has an NS name that is not at or below the parent zone name, no record of that family is added.
- Sibling glue is counted only through step 8, so a family with in-domain glue gets no sibling record.
- Every owner name in the additional section is also an NS target in the authority section. An `A` record adds 16 octets and an `AAAA` record 28 when its owner name compresses to one 2-octet pointer. The message packer does not replace a name that starts with a one-character label by a pointer, so an owner name such as `a.gtld-servers.net` is packed as the label `a` and a pointer, 2 octets more.
- For the same input the packed size is never smaller than with the rule of step 8 applied to both families, except by 2 octets per family when that family has exactly one in-domain glue address and its first address belongs to a sibling name whose first label is one character.
- The in-domain addresses are those [`GlueNameservers`](../../nameserver-resolution.md#gluenameservers) returns, not the additional section of a parent response.
- For the root zone the parent is the root zone itself and every NS name is in-domain, so every root server address is added.
- A missing parent zone object is treated as a hard error instead of a logged result tag.
