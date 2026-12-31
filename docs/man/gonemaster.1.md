# gonemaster 1 "2026" "gonemaster" "User Commands"

## NAME

gonemaster - DNS zone testing engine

## SYNOPSIS

**gonemaster** [*OPTIONS*] *DOMAIN*

## DESCRIPTION

**gonemaster** runs a suite of DNS tests against a domain zone,
checking delegation, DNSSEC, nameserver behavior, zone configuration, and more.
Results are printed with severity levels and can be output in several formats.

## OPTIONS

### Target

**--domain** *DOMAIN*
: Zone name to test (also accepted as a positional argument). An IP address is tested as its reverse name.

**--module** *MODULE*
: Run only the named module (e.g., dnssec, nameserver).

**--testcase** *TESTCASE*
: Run only the named testcase (e.g., dnssec20). May be repeated to run several
  testcases, optionally across modules: `--testcase consistency04 --testcase
  delegation07`. Names are case-insensitive.

**--exclude** *NAME*
: Skip a testcase (e.g., dnssec10) or every testcase of a module (e.g.,
  dnssec). May be repeated and accepts a comma-separated list. Applied after
  the profile, **--module** and **--testcase**. An unknown name, an excluded
  testcase named by **--testcase** or **--module**, or an empty result exits
  with status 2. Names are case-insensitive.

**--profile** *PATH*
: Load a custom profile from a JSON or YAML file.

### Output

**--min-level** *LEVEL*
: Minimum severity level to display (default: NOTICE).

**--stop-level** *LEVEL*
: Stop after the first entry at or above this level.

**--locale** *LOCALE*
: Locale for translated output messages.

**--output** *PATH*
: Write output to a file instead of stdout.

**--raw**
: Stream raw log entries.

**--json**
: Print results as a JSON array.

**--json-stream**
: Stream results as newline-delimited JSON.

**--count**
: Print a summary count by level and message tag.

**--nstimes**
: Print per-nameserver query timing statistics (max, min, avg, stddev, median, total, count,
  timeout, refused), sorted by nameserver name, address, then median query time. The timeout
  column counts exchanges that spent every attempt without an answer; the refused column
  counts responses carrying rcode REFUSED. When combined with **--json**, the output is
  wrapped as a JSON object with keys **entries** and **nameserver_timings** instead of a
  bare array.

**--debug-queries**
: Print a per-attempt query trace after the results: attempts, timeouts, errors,
  canceled attempts, elapsed time and slow-server decisions per nameserver address,
  slowest first.
  Printed in human output only.

**--no-progress**
: Disable the progress indicator.

### Resolver

**--no-ipv4**
: Disable IPv4 queries.

**--no-ipv6**
: Disable IPv6 queries.

**--ipv6**
: Force IPv6 queries. Without **--ipv6** or **--no-ipv6**, the run turns IPv6
  off when the host has no route to a global IPv6 address, and logs
  IPV6_AUTO_DISABLED.

**--allow-non-global**
: Allow querying private / non-globally-reachable nameserver addresses. Off by default; such targets are skipped with a NON_GLOBAL_QUERY_BLOCKED notice. Use for internal or split-horizon zones.

**--parallel** *N*
: Number of parallel queries per nameserver.

**--timeout** *SECONDS*
: Query timeout in seconds.

**--retry** *N*
: Number of query retries.

**--retrans** *SECONDS*
: Retransmission interval in seconds.

**--fallback**
: Enable TCP fallback on UDP failure.

**--no-fallback**
: Disable TCP fallback on UDP failure.

**--sourceaddr4** *IPADDR*
: Source IPv4 address for outgoing queries.

**--sourceaddr6** *IPADDR*
: Source IPv6 address for outgoing queries.

### Cache

**--save** *PATH*
: Write DNS packet cache to file after the run. If *PATH* ends in `.gz` the file is gzip-compressed automatically. A run keeps at most 256 responses per nameserver address; when it dropped responses, their number is reported on standard error and the file does not have them.

**--save-compress**
: Gzip-compress the saved cache file. Implied when *PATH* ends in `.gz`. Has no effect without **--save**.

**--save-max-entries** *N*
: Refuse to write the saved cache file if it would contain more than *N* entries across all kinds (nameserver + recursor + ASN). The file is not created when the limit is exceeded. `0` (the default) disables the guardrail. Requires **--save**.

**--restore** *PATH*
: Run from a saved DNS packet cache, with the network off. A query without an answer in the file reads as no response, and the run lists those queries on standard error. A gzip-compressed file is decompressed transparently (detected by magic bytes, regardless of file name). When **--restore** is used, a `packet cache: H hits, M misses` summary is printed after a human-readable run.

**--cache-stats** *PATH*
: Print statistics for a saved cache file (size, per-kind entry counts, per-address nameserver counts) and exit. Does not run a test. Cannot be combined with **--save** or **--restore**.

**--cache-strict**
: Treat cache-file warnings (unknown fields, unknown kinds, missing checksum) as errors. Applies to **--restore** and **--cache-stats**. Malformed entries (bad base64, invalid address, checksum mismatch) are always errors regardless of this flag.

**--seed** *N*
: Fix the random query names of nameserver08 and nameserver09 and the Client Cookies of nameserver17, so that a **--restore** run sends the queries of the **--save** run. `0` (the default) means random. Client Cookies from a seed are predictable.

**--now** *TIME*
: Run as if it were *TIME*, in RFC 3339 format (`2026-12-30T12:00:00Z`). Signature validity and `START_TIME` use it. The default is the current time.

**--error-cache-ttl** *SECONDS*
: Skip query retry after network errors for this duration.

**--positive-cache-ttl** *SECONDS*
: Cache positive DNS responses for this duration.

**--negative-cache-ttl** *SECONDS*
: Cache negative DNS responses for this duration.

### Undelegated Testing

**--ns** *NAME*[/*IP*]
: Specify an undelegated nameserver (repeatable).

**--ds** *KEYTAG,ALGORITHM,DIGTYPE,DIGEST*
: Specify undelegated DS data (repeatable).

### Utility

**--badkeys-update**
: Download the badkeys blocklist and exit.

**--badkeys-path** *PATH*
: Override the badkeys blocklist directory.

**--dump-profile**
: Print the effective profile as JSON and exit.

**--list-tests**
: List all available test cases and exit.

**--version**
: Print version information and exit.

## EXIT STATUS

**0**
: All tests passed.

**2**
: Usage or runtime error. A panic inside the engine outside a testcase also
  exits 2, with `panic: <value>` and the panicking goroutine's stack on
  standard error and nothing on standard output. A result in which a
  testcase or a module did not complete is printed and exits 2, with
  `testcase error in <testcase>: <error>` on standard error.

**130**
: Interrupted (SIGINT/SIGTERM).

## EXAMPLES

Test a domain with default settings:

    gonemaster example.com

Run only DNSSEC tests with JSON output:

    gonemaster --module dnssec --json example.com

Run a single testcase:

    gonemaster --testcase dnssec20 example.com

Run several testcases across modules:

    gonemaster --testcase consistency04 --testcase delegation07 example.com

Run the profile without the DNSSEC module and zone11:

    gonemaster --exclude dnssec,zone11 example.com

Show all results including INFO level:

    gonemaster --min-level INFO example.com

Test an undelegated zone:

    gonemaster --ns ns1.example.com/192.0.2.1 example.com

Show per-nameserver query timing statistics:

    gonemaster --nstimes example.com

Include nameserver timing data in JSON output:

    gonemaster --json --nstimes example.com | jq .nameserver_timings

Trace every query attempt and the skip decisions:

    gonemaster --debug-queries example.com

Save the DNS cache and run a testcase from it:

    gonemaster --save cache.bin example.com
    gonemaster --restore cache.bin --testcase dnssec20 example.com

Save a gzip-compressed cache (either form works):

    gonemaster --save cache.json.gz example.com
    gonemaster --save cache.bin --save-compress example.com
    gonemaster --restore cache.json.gz example.com

Replay a run with the same query names, Client Cookies and time:

    gonemaster --seed 1 --now 2026-12-30T12:00:00Z --save cache.bin example.com
    gonemaster --seed 1 --now 2026-12-30T12:00:00Z --restore cache.bin example.com

Inspect a saved cache file without running a test:

    gonemaster --cache-stats cache.json.gz

## SEE ALSO

**gonemaster-server**(1), **gonemaster-client**(1), **gonemaster-nagios**(1)
