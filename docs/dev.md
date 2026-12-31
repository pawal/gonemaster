# Developer Guide

This document covers how to call the Gonemaster engine directly from Go. It
focuses on the core `engine` package and common workflows.

Go package reference: [pkg.go.dev/codeberg.org/pawal/gonemaster/engine](https://pkg.go.dev/codeberg.org/pawal/gonemaster/engine)

## Overview
- Primary entry point: `engine.Run(req)` returns a slice of `engine.LogEntry`.
- Optional: `req.LogCallback` streams `*logger.Entry` as tests run.
- Profiles can be inspected with `engine.EffectiveProfile(req)`.
- Planned testcases can be listed with `engine.PlannedTestcases(req)`.
- For IDN domains, normalize to A-labels with `engine/normalization`.

## Example: run a full test and print JSON
```go
package main

import (
	"encoding/json"
	"fmt"
	"log"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/normalization"
)

func main() {
	_, domain := normalization.NormalizeName("example.com")
	req := engine.RunRequest{
		Domain:   domain,
		MinLevel: "NOTICE",
	}
	entries, err := engine.Run(req)
	if err != nil {
		log.Fatal(err)
	}
	payload, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(payload))
}
```

## Example: run a single module and testcase
```go
package main

import (
	"fmt"
	"log"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/normalization"
)

func main() {
	_, domain := normalization.NormalizeName("example.com")
	req := engine.RunRequest{
		Domain:   domain,
		Module:   "basic",
		Testcase: "basic01",
		MinLevel: "INFO",
	}
	entries, err := engine.Run(req)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("entries=%d\n", len(entries))
}
```

## Example: stream results as they happen
```go
package main

import (
	"fmt"
	"log"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/engine/i18n"
	"codeberg.org/pawal/gonemaster/engine/logger"
	"codeberg.org/pawal/gonemaster/engine/normalization"
)

func main() {
	_, domain := normalization.NormalizeName("example.com")
	req := engine.RunRequest{
		Domain:   domain,
		MinLevel: "INFO",
		LogCallback: func(entry *logger.Entry) error {
			message, found := i18n.TranslateWithStatus("en", entry.Module, entry.Tag, entry.Args)
			if !found {
				message = entry.String()
			}
			fmt.Printf("%6.2f %-8s %s\n", entry.Timestamp, entry.Level(), message)
			return nil
		},
	}
	if _, err := engine.Run(req); err != nil {
		log.Fatal(err)
	}
}
```

## Example: inspect or customize the effective profile
```go
package main

import (
	"fmt"
	"log"

	"codeberg.org/pawal/gonemaster/engine"
)

func main() {
	req := engine.RunRequest{
		Domain:  "example.com",
		Profile: "./profile.yaml",
	}
	profile, err := engine.EffectiveProfile(req)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("unordered=%v\n", profile.Resolver.Defaults.Unordered)
}
```

## Example: plan the testcases before running
```go
package main

import (
	"fmt"
	"log"

	"codeberg.org/pawal/gonemaster/engine"
)

func main() {
	req := engine.RunRequest{Domain: "example.com"}
	testcases, err := engine.PlannedTestcases(req)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("planned=%d\n", len(testcases))
}
```

## Example: run simultaneous tests safely
The engine is re-entrant and safe to run in parallel. The simplest option is to
call `engine.Run` in separate goroutines; each call builds its own per-run
state internally. If you need to reuse or customize per-run state explicitly,
use `engine.NewRunner` and `engine.RunWithRunner`.

```go
package main

import (
	"context"
	"log"
	"sync"

	"codeberg.org/pawal/gonemaster/engine"
)

func main() {
	domains := []string{"example.com", "example.net"}
	var wg sync.WaitGroup

	for _, domain := range domains {
		wg.Add(1)
		go func(domain string) {
			defer wg.Done()
			req := engine.RunRequest{
				Domain:  domain,
				Context: context.Background(),
			}
			if _, err := engine.Run(req); err != nil {
				log.Printf("run %s: %v", domain, err)
			}
		}(domain)
	}

	wg.Wait()
}
```

## Notes
- `engine.Run` does not normalize IDNs; normalize with
  `engine/normalization.NormalizeName` before running.
- `MinLevel` filters log entries at the engine output boundary.
- `LogCallback` receives entries before min-level filtering, which is useful for
  live progress or streaming output.
- An error or a panic inside a testcase ends that testcase only: the result
  contains `TESTCASE_ERROR` and the run continues, as defined in
  [run-errors.md](specifications/run-errors.md). Set `req.OnTestcaseError` to
  receive the testcase name, the error and, for a panic, its stack.
- When the run context is done, `engine.Run` returns the entries logged so far
  together with the context error.
- `engine.Run` and `engine.RunWithRunner` MUST NOT panic. A panic outside a
  testcase is returned as a `*engine.PanicError` with no entries. Its `Value`
  is the panic value, its `Stack` the stack of the goroutine that panicked,
  and its message `panic: <value>`. A caller distinguishes it with
  `errors.As`.

## Output revision
`engine.OutputRevision` is an integer that identifies the output of the engine.
A central server compares it with the revision of a vantage node, as defined in
[protocol.md](vantage/protocol.md).

A change MUST raise the revision when it can alter the entries a run produces
for some zone. Such a change is one to:
- the conditions, tags or arguments of a testcase
- the query options or the transport
- the version of the DNS library

A change to the server, a user interface, the documentation, the message
translations or the default levels MUST NOT raise it.

The revision MUST NOT rise by more than one between two releases, because a node
is allowed to be one revision behind the server. The first such change after a
release raises it and adds an entry for the new revision to
`engine.ChangedTestcases`, with the ids of the testcases it changed, or `all`
for a new version of the DNS library. A later change before the next release
adds its testcases to that entry.

No test detects a missing raise. Before a release, the changes since the
previous tag MUST be checked against this rule.

## Golden corpus
`TestGolden` replays the captured zones in `engine/testdata/golden/` with the
network off and compares every finding with a checked-in file. It runs with
`go test ./...`.

- `<zone>.cache.json.gz` is the capture, a `--save` file.
- `<zone>.golden` lists the findings at DEBUG and above, one per line, sorted:
  module, testcase, tag, level, arguments. An `UNANSWERED` line is a question
  without an answer in the capture.
- `corpus.json` has one line per zone: domain, capture time, seed and the reason
  the zone is in the corpus.

When the findings of a zone change, the test fails and prints the removed and
added lines. If the change is intended, rewrite the expected files and commit
them with it:

```
go test ./engine -run TestGolden -update
```

A new or changed query has no answer in the capture. The engine treats it as a
query without a response, and the test prints an `UNANSWERED` line. Do not
accept such a line with `-update`. Capture the zone again:

```
make golden-capture ZONE=example.com
```

| Change | Action |
|---|---|
| A fix or a new testcase that reads only responses the run already has | `-update` |
| A new testcase that sends new queries | capture every zone again |
| A fix that changes a query or its options | capture the zones with new `UNANSWERED` lines again |
| A new version of the DNS library | `-update` if the findings change |

The host needs IPv4, IPv6 and an unfiltered port 53. The zone can have changed
since the last capture, so state in the commit message which lines of the diff
come from the zone. Replace a zone that no longer has the finding it was chosen
for.

To add a zone, add its line to `corpus.json` and run `make golden-capture`. Add
one for a new testcase or a fixed false finding when no zone in the corpus shows
it.

## Caching and tuning knobs
- A run given its own `nameserver.CacheStore` shares nothing with other runs.
  Runs on snapshots of one store (`SnapshotForRun`) share responses and queries
  in flight, but not failures: a failed query is kept in the run that asked.
- Hard network errors (host/network unreachable) are remembered per run, on the
  cache store, to avoid repeated failing dials within that run. Two errors on
  one address inside the TTL window suppress further queries to it; a single
  transient error does not. The state is not shared between runs, so one run's
  unreachable address cannot change another run's findings.
- Error cache TTL is controlled by `resolver.defaults.error_cache_ttl` (or the
  `--error-cache-ttl` CLI flag). The effective TTL is capped by the per-query
  timeout/retry budget.
- Positive/negative response TTLs are configured via
  `resolver.defaults.positive_cache_ttl` and
  `resolver.defaults.negative_cache_ttl` (CLI flags `--positive-cache-ttl` and
  `--negative-cache-ttl`). These settings are intended for global response
  caching and reuse across runs.
- Every attempt, a TCP fallback included, carries an unpredictable message
  ID (RFC 5452 section 9.2). A reply whose question differs from the query
  in name, ignoring ASCII case, or in type or class is invalid (RFC 5452
  section 9.1) and fails the attempt; a reply without a question section is
  accepted. A caller outside the engine, such as dnsviz2, builds its query
  with `transport.BuildQuery` and sends it with `transport.Client.Exchange`;
  the ID and the question check hold on that path, and it MUST keep them.
- Query timing and fallback behavior can be tuned with:
  - `resolver.defaults.timeout` (`--timeout`, seconds per attempt)
  - `resolver.defaults.retry` (`--retry`, retry count)
  - `resolver.defaults.retrans` (`--retrans`, seconds between retries)
  - `resolver.defaults.fallback` (`--fallback` / `--no-fallback`, TCP fallback)
