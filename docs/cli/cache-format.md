# Gonemaster Packet Cache File Format

This document specifies the on-disk format produced by `gonemaster --save`
and consumed by `gonemaster --restore`. It covers:

- the JSON schema,
- the checksum contract,
- how each cache kind is represented,
- strict vs. lenient parsing behavior.

The format is implemented by [`engine/cachefile`](../../engine/cachefile/cachefile.go).

## Compression

Cache files can optionally be stored as a single gzip stream wrapping the
same JSON document. The CLI selects compression in two ways:

- `gonemaster --save FILE.gz` - any save path with a case-insensitive `.gz`
  suffix is gzip-compressed automatically.
- `gonemaster --save FILE --save-compress` - explicit opt-in; useful when
  the file name does not end in `.gz`.

`--restore` does not need a matching flag: it sniffs the leading two bytes
of the file (`1f 8b`, the gzip magic per RFC 1952) and decompresses
transparently. Files saved without compression are read as plain JSON.

## Limits

`gonemaster --save FILE --save-max-entries N` (or
`cachefile.WithMaxEntries(n)`) refuses to write the file if the exported
cache would contain more than `N` entries, counted across all kinds. The
check runs before the file is written, so a rejected save never leaves a
partial file behind. The default of `0` disables the guardrail.

### Performance and scaling

Save and restore are both linear in the number of entries. The
[`cachefile` benchmarks](../../engine/cachefile/cachefile_bench_test.go)
(`go test ./engine/cachefile -bench BenchmarkCachefile`) give
representative figures for a nameserver-only cache on an Apple M4:

| Entries | Save (plain) | Save (gzip) | Restore |
|---------|--------------|-------------|---------|
| 1,000   | ~5 ms        | ~5 ms       | ~8 ms   |
| 10,000  | ~30 ms       | ~42 ms      | ~63 ms  |
| 100,000 | ~180 ms      | ~240 ms     | ~405 ms |

On-disk size is roughly 150-400 bytes per entry for plain JSON (a typical
cached response base64-encoded), so 100,000 entries is on the order of
15-25 MB uncompressed. `gzip` compresses this several-fold; the exact ratio
depends on how many distinct responses the cache holds (many identical
responses compress dramatically, a diverse cache much less), and it adds
roughly a third to save time.

The practical ceiling is memory, not CPU or disk: `Restore` decodes the
entire file and materializes every packet in memory before the run starts,
so peak memory scales with the file size (restoring 100,000 entries
allocates on the order of hundreds of MB). For very large caches, prefer
`--save-compress` for the on-disk footprint and `--save-max-entries` to
bound growth, or split the cache across multiple files.

## File layout

A single JSON object:

```json
{
  "format": "gonemaster.packet-cache",
  "version": 4,
  "checksum": "<lowercase sha-256 hex>",
  "entries": [ ... ]
}
```

| Field      | Type   | Required | Description                                                         |
|------------|--------|----------|---------------------------------------------------------------------|
| `format`   | string | yes      | Always `"gonemaster.packet-cache"`. Foreign formats are rejected.   |
| `version`  | number | yes      | Schema version. Writers emit `4`; readers accept `2` to `4`.        |
| `checksum` | string | no (\*)  | Lowercase SHA-256 hex of the file with `checksum` blanked.          |
| `entries`  | array  | yes      | Ordered list of cache records, discriminated by `kind`.             |

(\*) `checksum` is always written by `--save` and always verified when
present. It is optional only so that hand-crafted fixtures can omit it;
omission is a warning in lenient mode and an error in strict mode.

### Version compatibility

`gonemaster --save` writes version `4`. `--restore` and `--cache-stats` read
versions `2` and `3` as well:

| Version | Added field | An entry without the field |
|---------|-------------|----------------------------|
| `3`     | `protocol`  | The transport is unknown.  |
| `4`     | `malformed` | A `no_message` entry is a query without a response. |

A gonemaster older than the release that introduced a version cannot read its
files. The failure is an `unsupported packet cache version` error, in both
strict and lenient mode. A new field needs a new version because the checksum
is computed from the fields a reader knows: without one, an older reader
reports a checksum mismatch for a valid file.

## Checksum contract

The checksum covers the entire file with the `checksum` field itself set to
the empty string, serialized using `encoding/json.Marshal` (no indentation,
Go struct field order). It is lowercase hex SHA-256.

Verification rules:

- **Present and correct** → file accepted.
- **Present and incorrect** → `Import` / `Restore` return an error ("checksum mismatch"), regardless of mode.
- **Absent** → warning in lenient mode; error in strict mode.

The pretty-printed form produced by `Save` (indented JSON with a trailing
newline) includes `checksum`, but the checksum value itself is computed
against the canonical, non-indented, checksum-stripped form. Consumers that
re-serialize an already-validated file must recompute the checksum if they
want to preserve roundtripping.

## Entries

Every entry carries a `kind` discriminator that selects the remaining
fields:

- `"nameserver"` - one cached response for a specific nameserver IP.
- `"recursor"`   - one cached response for the internal recursor.
- `"asn"`        - one cached ASN lookup result for a queried IP.
- `"axfr"`       - one cached zone-transfer result for a nameserver IP.
- `"cancelled"`  - one question the saved run cancelled before an answer.

Unknown `kind` values are warnings in lenient mode (the entry is skipped)
and errors in strict mode.

### `kind: "nameserver"`

```json
{
  "kind": "nameserver",
  "address": "192.0.2.53",
  "key": "example.com./A/IN",
  "answer_from": "192.0.2.53:53",
  "protocol": "udp",
  "message": "<base64-encoded DNS wire packet>"
}
```

A cached empty (nil) response is encoded with `"no_message": true` and no
`message`:

```json
{
  "kind": "nameserver",
  "address": "192.0.2.53",
  "key": "example.com./A/IN",
  "no_message": true
}
```

A response the engine could not use is encoded the same way, with the reason in
`malformed` and the transport in `protocol`. A restored run treats the query as
failed for that reason. The response itself is not stored:

```json
{
  "kind": "nameserver",
  "address": "192.0.2.53",
  "key": "example.com./A/IN",
  "protocol": "udp",
  "malformed": "multiple_opt",
  "no_message": true
}
```

| Field         | Type    | Required                         | Description                                            |
|---------------|---------|----------------------------------|--------------------------------------------------------|
| `address`     | string  | yes                              | Nameserver IP (IPv4 or IPv6). Parsed with `netip`.     |
| `key`         | string  | yes                              | Internal cache key; kept opaque to the file format.    |
| `message`     | string  | required unless `no_message`     | Base64 (std) of the wire-format DNS response packet.   |
| `answer_from` | string  | no                               | Observed source address of the response.               |
| `protocol`    | string  | no                               | Transport that carried the reply: `"udp"` or `"tcp"`.  |
| `no_message`  | boolean | no                               | `true` for a cached empty/nil response.                |
| `malformed`   | string  | no                               | With `no_message`: `"multiple_opt"`, `"trailing_octets"`, `"truncated"`, `"unparseable"` or `"opcode_mismatch"`, as defined for `reason` in the [key glossary](../specifications/log-args-key-glossary.md#dnssec-signature-keys). |

The `message` field contains the response octet for octet as the nameserver
sent it, so `--restore` reads the same message the run read. A response the
engine synthesizes for undelegated input (a fake delegation or fake DS
records) is that message in wire format. Saving a restored cache writes the
same octets again.

### `kind: "recursor"`

```json
{
  "kind": "recursor",
  "name": "example.com",
  "qtype": "A",
  "qclass": "IN",
  "nameservers": [
    { "name": "ns1.example", "address": "192.0.2.1" },
    { "name": "ns2.example", "address": "2001:db8::1" }
  ],
  "message": "<base64-encoded DNS wire packet>"
}
```

An empty `nameservers` array (or omission) denotes a lookup that started
from the root servers.

| Field         | Type                   | Required | Description                                               |
|---------------|------------------------|----------|-----------------------------------------------------------|
| `name`        | string                 | yes      | Query name (normalized, trailing dot stripped).           |
| `qtype`       | string                 | yes      | DNS record type (uppercase, e.g., `A`, `NS`, `DS`).       |
| `qclass`      | string                 | no       | DNS class (defaults to `IN`).                             |
| `nameservers` | array of `{name,address}` | no    | Nameserver set consulted. Empty ⇒ started from root.      |
| `message`     | string                 | yes      | Base64 (std) of the wire-format DNS response packet.      |

As for a nameserver entry, the `message` field contains the response as the
nameserver sent it.

The recursor cache only stores non-empty responses; there is no
`no_message` form for recursor entries.

### `kind: "asn"`

```json
{
  "kind": "asn",
  "ip": "192.0.2.10",
  "asns": [64496, 64497],
  "prefix": "192.0.2.0/24",
  "raw": "64496 64497 | 192.0.2.0/24 | US | arin | 2001-01-01",
  "code": "AS_FOUND"
}
```

| Field    | Type     | Required | Description                                                 |
|----------|----------|----------|-------------------------------------------------------------|
| `ip`     | string   | yes      | Queried IP address (IPv4 or IPv6). Parsed with `netip`.     |
| `asns`   | array    | no       | List of AS numbers. Empty for `EMPTY_ASN_SET` / `ERROR_ASN_DATABASE`. |
| `prefix` | string   | no       | Most-specific routed prefix (e.g., `192.0.2.0/24`). Parsed with `netip`. |
| `raw`    | string   | no       | Backend response line, captured verbatim for debugging.     |
| `code`   | string   | yes      | One of `AS_FOUND`, `EMPTY_ASN_SET`, `ERROR_ASN_DATABASE`.   |

ASN entries are stored on hit and on miss (`EMPTY_ASN_SET`,
`ERROR_ASN_DATABASE`), so a restored cache avoids both successful and
failed lookups.

### `kind: "axfr"`

An AXFR result is a stream of resource records rather than a single message,
so it has its own shape. An available transfer stores the ordered records in
`rrs`; each element is a base64 (std) single-record DNS message (the fork has
no standalone RR codec).

```json
{
  "kind": "axfr",
  "address": "192.0.2.53",
  "name": "example.com",
  "qclass": "IN",
  "rrs": ["<base64 single-record DNS message>"]
}
```

A refused or errored transfer is stored with `no_transfer` and no `rrs`, so a
restored run reproduces `AXFR_FAILURE` offline:

```json
{
  "kind": "axfr",
  "address": "192.0.2.53",
  "name": "example.com",
  "qclass": "IN",
  "no_transfer": true
}
```

| Field         | Type    | Required                      | Description                                             |
|---------------|---------|-------------------------------|---------------------------------------------------------|
| `address`     | string  | yes                           | Nameserver IP (IPv4 or IPv6). Parsed with `netip`.      |
| `name`        | string  | yes                           | Transferred zone name.                                  |
| `qclass`      | string  | no                            | DNS class (defaults to `IN`).                           |
| `rrs`         | array   | required unless `no_transfer` | Ordered base64 single-record DNS messages.             |
| `no_transfer` | boolean | no                            | `true` for a refused/errored transfer (no `rrs`).       |

An entry must carry either `rrs` or `no_transfer`, never both and never
neither. Only the records streamed by the consumer are captured, so an
available entry typically holds just the leading SOA.

`axfr` arrived as an additive kind under version `2`: older binaries skip
unknown-kind entries in lenient mode. A new *field* has no such path, since
the checksum covers only the fields a reader knows, which is why `protocol`
came with version `3` and `malformed` with version `4`.

### `kind: "cancelled"`

A run asks several nameservers the same question at once and cancels the
other queries when one answers. A cancelled query has no `nameserver` entry.
The same applies to a lookup the run cancelled before it sent a query. When
no address has an entry for the question, the file has one `cancelled` entry
with that question:

```json
{
  "kind": "cancelled",
  "key": "NAME=ns2.example.net|TYPE=A|CLASS=IN|DNSSEC=false|USEVC=false|RECURSE=false|EDNS_SIZE=0"
}
```

| Field | Type   | Required | Description                                   |
|-------|--------|----------|-----------------------------------------------|
| `key` | string | yes      | Cache key of the question, as in `nameserver`. |

A restored run reads such a question as no response, and does not list it
among the queries without an answer in the cache file.

`cancelled` is an additive kind under version `4`. A gonemaster older than the
release that introduced it skips the entries in lenient mode and rejects the
file in strict mode.

## Strict vs. lenient parsing

`Import`, `Restore`, and `Load` accept functional options:

- `WithStrict()` - turn every non-fatal warning into an error.
- `WithWarnf(fn)` - route non-fatal warnings to a callback.

On the CLI, `--cache-strict` selects `WithStrict()` for both `--restore` and
`--cache-stats`.

In **lenient** mode (default) the following produce warnings but keep
processing:

- Missing `checksum`.
- Unknown top-level field (e.g., a future `stats` section).
- Unknown field inside an entry.
- Entry with an empty or unknown `kind` (the entry is skipped).
- Nameserver entry with a `protocol` other than `"udp"` or `"tcp"` (the entry
  is kept, with the transport treated as unknown).
- Nameserver entry with an unknown `malformed` value (the entry is kept as a
  query without a response).

In **strict** mode the same conditions are hard errors.

Any base64 decode failure, DNS unpack failure, invalid IP address, version
mismatch, or checksum mismatch is always a hard error regardless of mode. So
is an `axfr` entry that carries both `rrs` and `no_transfer`, or neither.

## Minimal example

```json
{
  "format": "gonemaster.packet-cache",
  "version": 4,
  "checksum": "0000000000000000000000000000000000000000000000000000000000000000",
  "entries": [
    {
      "kind": "nameserver",
      "address": "192.0.2.53",
      "key": "example.com./A/IN",
      "answer_from": "192.0.2.53:53",
      "protocol": "udp",
      "message": "PQ4BAAABAAEAAAAAB2V4YW1wbGUDY29tAAABAAE="
    },
    {
      "kind": "recursor",
      "name": "example.net",
      "qtype": "NS",
      "qclass": "IN",
      "nameservers": [
        { "name": "ns1.example", "address": "192.0.2.1" }
      ],
      "message": "E+6BAAABAAAAAAAAB2V4YW1wbGUDbmV0AAACAAE="
    },
    {
      "kind": "asn",
      "ip": "192.0.2.53",
      "asns": [64496],
      "prefix": "192.0.2.0/24",
      "code": "AS_FOUND"
    }
  ]
}
```

Replace the placeholder `checksum` with the real SHA-256 when writing a
file by hand, or let `gonemaster --save` produce it.
