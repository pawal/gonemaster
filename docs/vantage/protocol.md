# The vantage node protocol

Protocol version 1, 2026-12-18. This page specifies the protocol between
`gonemaster-server` and a vantage node. The server and the node program
`gonemaster-vantage` are built from it. Neither is implemented yet.

The key words MUST, MUST NOT, SHOULD, SHOULD NOT and MAY are to be interpreted
as described in RFC 2119.

## Scope

A multi-vantage test is a test of one domain that every enabled node runs. The
test is complete when every node has reported or the timeout of the test has
passed.

This page specifies how a node receives that work and returns its result: two
HTTP calls, their authentication, and the options of the node program.

This page does not specify how a test is submitted, how its results are read,
how nodes are registered, or how the results of the nodes are compared.

## Terms

| Term | Meaning |
|---|---|
| Central server | The `gonemaster-server` instance that accepts tests, assigns them to nodes and stores the results. |
| Node | A host that runs `gonemaster-vantage`. A node runs the engine. It has no database, no queue and no listening port. |
| Node token | The secret a node authenticates with. One node has one valid token. |
| Assignment | The work of one node for one test. An assignment has one opaque id. |
| Payload | What the server sends for an assignment: everything the node needs to run the test. |
| Report | What a node returns for an assignment: the result of the run, or its failure. |
| Poll | The request in which a node states its free capacity and receives payloads. |
| Features | The address families a node can send queries over: `ipv4`, `ipv6`. |

## Roles and trust

The node is the client in every exchange. The central server MUST NOT open a
connection to a node. A node needs outbound HTTPS to the central server and no
inbound access.

Every host that runs the engine for a multi-vantage test is a node, the host of
the central server included. A node on that host uses the same two calls over
loopback, with its own name and token. The server has no other way to run a
multi-vantage test.

A node MAY be operated by someone other than the operator of the central
server. The server therefore limits what a node receives and what it accepts
from one:

- The server MUST accept a report only for an assignment it gave to the node
  that sends the report.
- The server MUST check the structure and the size of every report before it
  stores anything from it.
- A payload contains the assignment id and no other identifier: no job id, no
  batch id, no profile id, no public id and no address of the submitter. A node
  cannot tell a public test from an admin test.

A node can report false observations for its own assignments. The protocol
does not detect that.

A node limits what the central server can make it do:

- A node MUST apply its own limit on concurrent runs.
- A node MUST use its own source addresses and its own badkeys dataset,
  whatever the payload contains.
- A node MUST apply its own guard against non-global targets. A payload can
  tighten that guard and MUST NOT loosen it.
- A payload contains no code and no file path.

## Transport

A node MUST use HTTPS and MUST verify the certificate of the central server. A
node MAY use HTTP only when the host of the base URL is a loopback address.
For a central server with a certificate from a private CA, the node operator
sets the `--ca-file` option of the node program.

The protocol has two routes, relative to the base URL of the central server:

| Route | Use |
|---|---|
| `POST /vantage/v1/poll` | The node states its capacity and receives payloads. |
| `POST /vantage/v1/report` | The node returns the report of one assignment. |

The prefix `/vantage/v1/` is separate from the admin API (`/api/v1/`) and the
public API (`/pub/api/v1/`). A reverse proxy MAY forward `/vantage/v1/` without
forwarding the admin API.

Request and response bodies are JSON in UTF-8, with
`Content-Type: application/json`. Every request body has an integer `protocol`.
This page specifies `protocol` 1. The server answers a version it does not
accept with the error code `protocol_unsupported` and the versions it accepts.

### Errors

An error response has the same body as every other error of the server:

```json
{
  "error": {
    "code": "unauthorized",
    "message": "missing or invalid node token"
  }
}
```

`error.details` is an optional object. A node MUST decide what to do from
`error.code` and MUST NOT parse `error.message`.

## Authentication

Node routes accept one credential, the node token. Admin tokens and the
unauthenticated public surfaces are the other two credential classes of the
server.

- A node token is the prefix `gmv_` followed by 32 random bytes in base64url
  without padding, for example
  `gmv_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8`.
- The server stores `sha256:<hex>` of the token, as it does for admin tokens,
  and shows the token once: in the response that creates the node or replaces
  its token.
- A node MUST send the token in every request as `Authorization: Bearer`.
- The token identifies the node. No request has a node name. The poll response
  returns the name the server has for the token, so the node's log shows which
  registered node it is.
- Node routes MUST require a node token in every authentication mode of the
  server, open mode included.
- The server MUST refuse an admin token on a node route and a node token on
  every other route.
- A request with no token, a malformed token, an unknown token or a replaced
  token gets HTTP 401 with the error code `unauthorized`.

The server meters node routes per token and answers a node above its limit
with the error code `rate_limited`.

The node program reads the token from a file or from its environment. It has
no option that takes the token on the command line.

## Node lifecycle

### Creation

The operator of the central server creates the node under a name and hands the
token to the operator of the node. The name does not change afterwards. A node
cannot register itself.

### First poll

Until its first poll the server knows only the name of a node. The first poll
states the engine version, the features and the capacity of the node, and
every later poll states them again. The server uses the values of the latest
poll.

### Online and stale

A poll is the heartbeat of a node. The server records the time of each poll
and has no other liveness check.

A node whose latest poll is older than a threshold set by the server operator
is stale. A stale node gets no assignment for a test that is
submitted while it is stale. It is online again with its next poll. Neither
operator has to act.

### Disabled

The server operator can disable a node and enable it again. The server answers
every request of a disabled node with the error code `node_disabled` and gives
it no assignments. A running node that gets this answer MUST keep polling, so
that it returns when it is enabled.

### Token replacement

Replacing the token of a node takes effect at once. The old token is then
unknown to the server: the next request of the node gets `unauthorized`, a
report included, until the operator of the node installs the new token. The
node program reads its token file again on `SIGHUP`.

### Removal

Removing a node makes its token unknown. Its requests get `unauthorized`, the
same answer as after a token replacement.

## Poll

A node polls with `POST /vantage/v1/poll`. The request states the versions,
the features and the free capacity of the node. The response contains the
payloads the server assigns to it and the ids of its assignments that are
cancelled. A node learns of a cancellation from a poll response only.

### Poll request

| Field | Type | Meaning |
|---|---|---|
| `protocol` | integer | The protocol version of the node, 1. |
| `engine_version` | string | The engine release of the node. |
| `output_revision` | integer | The output revision of the node's engine. The server assigns work only to nodes whose revision it accepts. |
| `dns_library_version` | string | The version of the DNS library in the node program. |
| `badkeys_dataset` | string | The SHA-256 of the node's badkeys blocklist in hexadecimal, or an empty string when the node has none. |
| `features` | array of strings | The address families the node can use: `ipv4`, `ipv6`. |
| `max_concurrent` | integer | The highest number of runs the node executes at the same time. |
| `slots` | integer | The number of assignments the node accepts in this response. 0 is valid. |
| `running` | array of strings | The ids of the assignments the node has. |
| `hold_seconds` | integer | The longest time the node accepts the server to hold this request. |

A node MUST list an assignment in `running` from the moment it receives the
payload until the server has answered its report or the node has dropped the
result. The server reads an id that is missing from `running` as a run the
node lost.

A node MUST NOT have more than one poll in flight.

`slots` MUST NOT exceed `max_concurrent` minus the number of runs in progress.

```json
{
  "protocol": 1,
  "engine_version": "1.7.36",
  "output_revision": 1,
  "dns_library_version": "v0.6.157",
  "badkeys_dataset": "5d0c1b0e8f5a4c3d2b1a09f8e7d6c5b4a3928170f6e5d4c3b2a1908f7e6d5c4b",
  "features": ["ipv4", "ipv6"],
  "max_concurrent": 2,
  "slots": 1,
  "running": ["a7Qm2xV9KpL4"],
  "hold_seconds": 30
}
```

### Poll response

The server answers a valid poll with HTTP 200 and the same fields every time.
A response with no assignments is the idle answer.

| Field | Type | Meaning |
|---|---|---|
| `node` | string | The name the server has for the token. |
| `assignments` | array of payloads | The new assignments of the node, at most `slots`. |
| `cancelled` | array of strings | Ids from `running` whose test is cancelled. |
| `retry_after_seconds` | integer | The time the node waits before its next poll. |
| `server_time` | string | The time of the server, RFC 3339 in UTC. |
| `engine_version` | string | The engine release of the server. |
| `output_revision` | integer | The output revision of the server's engine. |

The server answers at once when it can give the node an assignment within
`slots`, or has an id for `cancelled`. Otherwise it holds the request and
answers when one of the two arrives, or when the hold time ends. The hold time is the lower of the server's own
maximum and `hold_seconds`.

A node MUST wait `retry_after_seconds` before its next poll. A node with runs
in progress keeps polling, with `slots` 0 when it has no free capacity.

`server_time` is information for the node's log. A node MUST NOT set its
clock from it.

```json
{
  "node": "se-1",
  "assignments": [
    {
      "protocol": 1,
      "assignment": "c3Xw8RtB1nZe",
      "domain": "example.com",
      "tests": [],
      "profile": {
        "net": {"ipv4": true, "ipv6": true, "allow_non_global_targets": false},
        "resolver": {"defaults": {"timeout": 5, "retry": 2}},
        "test_cases": ["basic01", "nameserver16"]
      },
      "nameservers": [],
      "ds_info": [],
      "stored_level": "INFO",
      "timeout_seconds": 280,
      "want": []
    }
  ],
  "cancelled": [],
  "retry_after_seconds": 0,
  "server_time": "2026-12-21T10:15:02Z",
  "engine_version": "1.7.36",
  "output_revision": 1
}
```

The `profile` object in the example is shortened. A payload with a profile
contains the complete profile: [example-payload.json](example-payload.json) is
such a payload. Its profile is the default profile of release 1.7.36 with every
property set.

## Payload

A payload describes one assignment. The server builds the payload of a test
once, when the test is submitted, so every node receives the same `domain`,
`tests`, `nameservers`, `ds_info`, `stored_level` and `want`, and runs with
the same profile settings, apart from run rules 4 to 6. A change of a server
setting applies to tests submitted after the change.

| Field | Type | Meaning |
|---|---|---|
| `protocol` | integer | The protocol version of the payload, 1. |
| `assignment` | string | The opaque id of the assignment. |
| `domain` | string | The domain to test. |
| `tests` | array of strings | Testcase ids to run. An empty array means every testcase in `test_cases` of the profile. |
| `profile` | object | The complete profile the node runs with, in the format of a profile file. Absent when the node runs with its own default profile. |
| `nameservers` | array of objects | Undelegated nameservers, each `{"ns": name, "ip": address}` with `ip` optional. Empty for a delegated test. |
| `ds_info` | array of objects | Undelegated DS data, each `{"keytag", "algorithm", "digtype", "digest"}`. |
| `stored_level` | string | The lowest level of the entries the node reports. |
| `timeout_seconds` | integer | The time the node has for the run, counted from the receipt of the payload. |
| `want` | array of strings | Optional parts of the report the server asks for. This version defines `dnssec_chain`. |

The server resolves the profile before it builds the payload: a stored
profile, profile overrides, excluded testcases and the resolver settings of
the server are all in the resolved profile. A payload has no profile id and no
separate list of excluded testcases.

The server MAY omit `profile` from the payload it sends to a node only when
both of these are true:

- The resolved profile is equal to the default profile of the server's engine.
  The properties in run rule 4 are not compared.
- The `engine_version` in the node's poll request is equal to that of the
  server.

In every other case the server MUST send `profile`, with every property of the
resolved profile set.

A node that receives a payload without `profile`, or with `profile` set to
`null`, runs with the default profile of its own engine.

A node sets a property that a sent `profile` lacks to the default of its own
engine. That default can differ from the server's when the two are at
different output revisions.

The server sets `timeout_seconds` to the time that remains of the timeout of
the test when it answers the poll.

The server MUST NOT set `stored_level` above `INFO`.

A node MUST ignore a value in `want` that it does not know.

## Run rules on the node

A node runs a payload with the engine under these rules:

1. With more than one id in `tests`, the node runs one engine run per id, in
   the order given, on one query cache, and appends the entries of each run
   to the report.
2. Every assignment starts with an empty query cache. A node MUST NOT share a
   query cache between assignments.
3. The node counts `timeout_seconds` from the receipt of the payload on a
   monotonic clock. When the time has passed, the node stops the run and
   drops the result without a report.
4. The node sets `resolver.source4`, `resolver.source6` and `badkeys.path` in
   the profile from its own options, whatever the payload contains.
5. The node uses IPv4 only when `net.ipv4` in the profile is true and `ipv4`
   is one of its features. The same applies to IPv6 with `net.ipv6` and
   `ipv6`.
6. The node keeps `net.allow_non_global_targets` false unless the profile has
   it true and the node's own option allows it.
7. The node reports the entries at `stored_level` and above, and no entry
   below it.
8. The node MUST NOT execute more runs at the same time than its
   `max_concurrent`.
9. When a poll response lists an assignment in `cancelled`, the node stops
   the run and drops the result without a report.

## Report

A node returns the result of one assignment with `POST /vantage/v1/report`.
One request has one report.

| Field | Type | Meaning |
|---|---|---|
| `protocol` | integer | The protocol version of the report, equal to that of the payload. |
| `assignment` | string | The id from the payload. |
| `status` | string | `done` or `failed`. |
| `error` | object | Only with `failed`: `code` and `message`. |
| `engine_version` | string | The engine release the run used. |
| `output_revision` | integer | The output revision of that engine. |
| `started_at` | string | The start of the run on the node's clock, RFC 3339 in UTC. |
| `duration_ms` | integer | The duration of the run. |
| `entries` | array of objects | The log entries of the run at `stored_level` and above. |
| `query_stats` | object | `queries_ipv4`, `queries_ipv6`, `cache_hits`, `cache_misses`: counters of the run. |
| `nameserver_timings` | array of objects | One object per queried address, see below. |
| `sources` | object | The source address the node sent queries from, per family: `ipv4`, `ipv6`. A family the node did not use is absent. The address is the one on the host: behind NAT it differs from the address the nameservers receive queries from. |
| `badkeys_dataset` | string | As in the poll request, for the dataset the run used. |
| `dnssec_chain` | object | Only when `want` has `dnssec_chain`: the DNSSEC chain summary of the run. |

An entry has the fields of a stored log entry: `timestamp` (seconds since the
start of the run), `module`, `testcase`, `tag`, `level` and `args`. A report
has no rendered messages and no locale. The server renders messages when a
result is read.

An object in `nameserver_timings` has `address`, `count`, `min_ms`, `max_ms`,
`median_ms`, `avg_ms`, `stddev_ms`, `timeout_count` and `refused_count`. A
node reports timings per address only. The server joins them to nameserver
names from the entries of the run.

`started_at` and `duration_ms` are information. The server records its own
time for the assignment and for the report, and uses those when it compares
the time of two node runs.

`error.code` of a failed report is one of:

| Code | Meaning |
|---|---|
| `engine_panic` | The engine panicked. `message` has the panic value and MUST NOT contain a stack trace. |
| `engine_error` | The engine returned an error. `message` has its text. |

A failed report MAY contain the entries the run produced before it failed.

```json
{
  "protocol": 1,
  "assignment": "c3Xw8RtB1nZe",
  "status": "done",
  "engine_version": "1.7.36",
  "output_revision": 1,
  "started_at": "2026-12-21T10:15:02Z",
  "duration_ms": 8412,
  "entries": [
    {
      "timestamp": 3.52,
      "module": "Nameserver",
      "testcase": "Nameserver16",
      "tag": "N16_HAS_NSID",
      "level": "INFO",
      "args": {
        "nsid": "ams-1",
        "servers": [{"ns": "ns1.example.net", "address": "192.0.2.53"}]
      }
    }
  ],
  "query_stats": {
    "queries_ipv4": 61,
    "queries_ipv6": 58,
    "cache_hits": 240,
    "cache_misses": 119
  },
  "nameserver_timings": [
    {
      "address": "192.0.2.53",
      "count": 14,
      "min_ms": 9.1,
      "max_ms": 31.7,
      "median_ms": 11.4,
      "avg_ms": 13.2,
      "stddev_ms": 5.6,
      "timeout_count": 0,
      "refused_count": 0
    }
  ],
  "sources": {"ipv4": "198.51.100.7", "ipv6": "2001:db8:7::7"},
  "badkeys_dataset": "5d0c1b0e8f5a4c3d2b1a09f8e7d6c5b4a3928170f6e5d4c3b2a1908f7e6d5c4b"
}
```

[example-report.json](example-report.json) is a report that `gonemaster-vantage`
wrote for a payload with the domain `nlnetlabs.nl` and the profile of
[example-payload.json](example-payload.json). Most entries and all but three
timing objects are removed, and the addresses in `sources` are replaced with
documentation addresses. The counters are those of the complete run.

### Size and encoding

A node MAY send a report with `Content-Encoding: gzip`. The server limits the
size of a report after decompression. The limit is a server setting, 16 MiB
by default, and is separate from the body limit of the other routes. The
server answers a larger report with the error code `report_too_large`.

### What the server checks

The server stores a report only when all of these are true:

- The assignment exists, belongs to the node that sends the report and is
  running.
- The report is within the size limit and is valid JSON with the fields
  above.
- Every entry has the fields of an entry and a level the server knows.

The server stores an entry whose tag or testcase it does not know. A node one
output revision behind the server can emit such an entry.

### Report response

The server answers a stored report with HTTP 200 and `{"assignment": id}`.
It gives the same answer to a repeat of a report it has stored. The server
recognises a repeat by the assignment id and does not compare the bodies.

A node that gets no answer to a report MUST send it again, with a growing
delay between attempts, until `timeout_seconds` has passed.

## Assignment states

The server keeps one state per assignment.

| From | To | Cause |
|---|---|---|
| none | `pending` | Server: a test is submitted, and the node is enabled, online and inside the revision window. |
| none | `skipped` | Server: a test is submitted, and the node is enabled and outside the revision window. |
| none | `skipped` | Server: a test is submitted, and the node is enabled and is stale or has never polled. |
| `pending` | `running` | Server: a poll response gives the payload to the node. |
| `pending` | `vp_timeout` | Server: the timeout of the test passes before the node polls. |
| `running` | `reported` | Node: the server stores a report with `status` `done`. |
| `running` | `failed` | Node: the server stores a report with `status` `failed`. |
| `running` | `failed` | Server: a poll of the node does not list the assignment in `running`. |
| `pending`, `running` | `failed` | Server: the node is disabled or removed. |
| `running` | `vp_timeout` | Server: the timeout of the test passes without a report. |
| `pending`, `running` | `cancelled` | Server: the test is cancelled. |

`skipped`, `reported`, `failed`, `vp_timeout` and `cancelled` are final. A
test is complete when every assignment of it is in a final state.

The revision window is the set of output revisions the server assigns work
to: its own revision and the one before it.

## Failure cases

Tests of the node program and of the server refer to these cases by number.

### F1: The node restarts

The node has lost its runs. Its first poll after the restart has an empty
`running`. The server moves every assignment it has as `running` for the node
to `failed`.

### F2: The poll response is lost

The server has moved an assignment to `running`, and the node never received
the payload. The next poll of the node does not list the assignment, and the
server moves it to `failed`. The server does not assign it again.

### F3: The report response is lost

The node sends the report again. The server has stored the first one and
answers the repeat with HTTP 200.

### F4: The central server is unreachable or restarts

A reverse proxy that answers for the server with a 5xx status is the same
case. The server stores assignments in its database, and they survive a
restart. The node repeats its poll with a growing delay up to a ceiling, and
repeats a report until `timeout_seconds` has passed. When the server starts,
it completes the tests whose timeout passed while it was down.

### F5: The run exceeds the timeout on the node

The node stops the run and drops the result. It sends no report: the timeout
of the test passes on the server at the same time, and F6 applies.

### F6: The timeout of the test passes on the server

The server moves the assignments that are `pending` or `running` to
`vp_timeout` and completes the test. A report that arrives later gets
`assignment_closed`, and the node drops the result.

### F7: The test is cancelled

The server moves the assignments of the test to `cancelled`. The next poll
response of each node lists the id in `cancelled`, and the node stops the run.
A report for the assignment gets `assignment_cancelled`.

### F8: The node is outside the revision window

The node gets no assignments, and its assignment for each new test is
`skipped`. Its polls still get HTTP 200, and the node logs that its
`output_revision` is outside the window of the `output_revision` in the poll
response. The node returns to work when it or the server is upgraded into the
same window.

### F9: The node has a protocol version the server does not accept

Every request gets `protocol_unsupported` with the accepted versions in
`error.details`. The node logs them and polls at the ceiling of its delay.

### F10: The node is disabled or removed during a run

The server moves the assignments of the node to `failed`. The report of the
node gets `node_disabled` or `unauthorized`, and the node drops the result.

### F11: The token is replaced during a run

The report gets `unauthorized`. The node repeats it until `timeout_seconds`
has passed, so the report is stored when the new token is installed in time.

### F12: A server setting changes while a test is open

The payload of the test does not change. The change applies to the next test.

### F13: The server and a node run different engine releases

The output revision decides: inside the revision window the node gets
assignments, and the result of the test states the release and the revision of
every node. Outside it, F8 applies.

### F14: The node is stale when a test is submitted

The node gets no assignment for the test, and the result of the test lists it
as `skipped`. The test does not wait for the node.

## Error codes

In this table, a node that drops a result stops the run if it is still in
progress, discards the result and no longer lists the assignment in
`running`.

| Code | HTTP | Route | Meaning | The node |
|---|---|---|---|---|
| `unauthorized` | 401 | both | No token, or a token the server does not know. | Keeps polling at the ceiling of its delay and repeats a report until its timeout. |
| `node_disabled` | 403 | both | The node is disabled. | Drops its results and keeps polling at the ceiling. |
| `protocol_unsupported` | 400 | both | The server does not accept the `protocol` of the request. | Drops its results and keeps polling at the ceiling. |
| `multi_vantage_disabled` | 503 | both | Multi-vantage testing is off on the server. | Drops its results and keeps polling at the ceiling. |
| `rate_limited` | 429 | both | The token is above its request limit. | Repeats the request after the time in the `Retry-After` header. |
| `assignment_unknown` | 404 | report | The server has no assignment with this id. | Drops the result. |
| `assignment_not_yours` | 403 | report | The assignment belongs to another node. | Drops the result. |
| `assignment_closed` | 409 | report | The assignment is in a final state other than `cancelled`. | Drops the result. |
| `assignment_cancelled` | 409 | report | The test is cancelled. | Drops the result. |
| `report_too_large` | 413 | report | The report exceeds the size limit. | Drops the result. |
| `report_invalid` | 400 | report | The report fails a structure check. | Drops the result. |

A node MUST NOT repeat a request that got one of the six report codes. A
dropped result needs no further request: the next poll does not list the
assignment, and the server moves it to `failed` if it is still `running`.

A response can have no `error.code`, for example an error page of a reverse
proxy, or a code the node does not know. The node then decides from the HTTP
status. After 429 and after a 5xx status it repeats the request, as in F4.
After another 4xx status it drops the result of a report, and keeps polling
at the ceiling of its delay after a poll.

## Versioning and compatibility

A node and the central server exchange three versions.

| Version | Type | Decides |
|---|---|---|
| `protocol` | integer | Whether the two can talk. This page specifies 1. |
| `engine_version` | string | Whether the server may omit `profile` from a payload. It also names the release in logs and in the result of a test. |
| `output_revision` | integer | Whether the results of two engines can be compared. |

### Protocol version

Within one `protocol` version these rules apply to every body:

- A receiver MUST ignore a field it does not know.
- A sender MUST NOT change the meaning of a field.
- A change that breaks one of these two rules raises `protocol`.

The server answers a request with a `protocol` it does not accept with
`protocol_unsupported`. `error.details.protocols` lists the versions it
accepts.

### Output revision

The output revision is an integer of the engine. A release raises it when a
change can alter the entries a run produces for some zone: the conditions,
tags or arguments of a testcase, the query options, the transport, or the
version of the DNS library. A release that changes only the server, a user
interface or the documentation leaves it unchanged. Default levels are not
part of it: the profile in the payload sets the levels, and the server omits
the profile only for a node at its own release.

A node MAY be one output revision behind the central server and MUST NOT be
ahead of it. A server at revision R assigns work to nodes at R and at R-1. An
operator therefore upgrades the central server first and then every node. A
node that is still at R-1 when the server moves to R+1 gets no assignments
until it is upgraded.

The profile in a payload can have a property that the engine of a node at R-1
does not know. The node MUST ignore that property, log its name and run the
assignment.

`test_cases` of the profile can have a testcase id that the engine of the node
does not know. The node ignores that id, and the report has no entry for it.
An id in `tests` that the engine does not know gives a failed report with the
code `engine_error`.

A node at R-1 can emit a tag that the profile in the payload has no level
for. An entry with such a tag has the level `DEBUG`, as it has on the central
server. It is in the report only when `stored_level` is `DEBUG`.

The result of a test states `engine_version` and `output_revision` of every
node run. How a difference between two revisions counts in the comparison is
part of the comparison method.

### Badkeys dataset

Every node SHOULD run with the same badkeys blocklist. The poll and the report
state which one a node has, so that the server can tell when two nodes differ.

## Security considerations

[Roles and trust](#roles-and-trust) states what each side checks about the
other. The protocol has no check against the following.

- The operator of a node sees every domain that is tested while the node is
  enabled, whether the test comes from the admin API or the public API.
- A node can report false observations for its own assignments. The
  comparison of the node runs shows such a node as an outlier.
- Someone who has the token of a node receives its payloads and can send
  reports in its name. The token gives no access to results. Disabling the
  node or replacing its token ends this at once.
- The payload of an undelegated test contains nameserver addresses that the
  submitter chose. The node's guard against non-global targets is the control,
  as it is on the central server.
- A test from the public API reaches every node. The rate limits of the public
  API on the central server bound the number of tests a node runs per hour,
  and `--max-concurrent` bounds the number it runs at once.

## Not covered

This version does not specify:

- Tests of more than one domain in one submission.
- Groups of nodes, and a test that is complete before every node has reported.
- A report that is stored after its test is complete.
- Progress of a run per testcase.
- Two valid tokens for one node during a replacement.
- The comparison of node runs.

## The node program

`gonemaster-vantage` is one binary with no state directory and no listening
port. Every option has a flag and an environment variable, except the token
itself, which has no flag. A flag takes precedence over its environment
variable. A value that is not valid is a configuration error in both.

| Flag | Environment | Default | Meaning |
|---|---|---|---|
| `--central URL` | `GONEMASTER_VANTAGE_CENTRAL` | none, required except for `run` | Base URL of the central server. `https` is required unless the host is a loopback address. |
| `--token-file PATH` | `GONEMASTER_VANTAGE_TOKEN_FILE` | none | File that contains the node token. |
| none | `GONEMASTER_VANTAGE_TOKEN` | none | The node token itself, for a container. |
| `--max-concurrent N` | `GONEMASTER_VANTAGE_MAX_CONCURRENT` | number of CPU cores | Highest number of runs at the same time. |
| `--sourceaddr4 ADDR` | `GONEMASTER_VANTAGE_SOURCEADDR4` | chosen by the host | IPv4 source address of the queries. |
| `--sourceaddr6 ADDR` | `GONEMASTER_VANTAGE_SOURCEADDR6` | chosen by the host | IPv6 source address of the queries. |
| `--no-ipv4` | `GONEMASTER_VANTAGE_NO_IPV4` | detected | Removes `ipv4` from the features. |
| `--no-ipv6` | `GONEMASTER_VANTAGE_NO_IPV6` | detected | Removes `ipv6` from the features. |
| `--allow-non-global-targets` | `GONEMASTER_VANTAGE_ALLOW_NON_GLOBAL_TARGETS` | off | Lets a payload turn off the guard against non-global targets. |
| `--badkeys-path PATH` | `GONEMASTER_VANTAGE_BADKEYS_PATH` | `/usr/share/gonemaster/badkeys` | Directory of the badkeys blocklist. |
| `--ca-file PATH` | `GONEMASTER_VANTAGE_CA_FILE` | system roots | CA certificates for the central server. |
| `--log-format FORMAT` | `GONEMASTER_LOG_FORMAT` | `text` | `text` or `json`, as for `gonemaster-server`. |
| `--log-level LEVEL` | `GONEMASTER_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |

### Token

The node reads the token at start. With `--token-file` it reads the file
again on `SIGHUP`, so a replaced token is installed without a restart. Setting
both the file and `GONEMASTER_VANTAGE_TOKEN` is a configuration error.

### Running one payload from a file

`gonemaster-vantage run --payload FILE` reads one payload from `FILE`, or from
standard input when `FILE` is `-`, runs it and writes one report to standard
output. It makes no connection to a central server and needs no token. The
payload and the report are the same JSON objects as in the poll response and
the report request.

When the engine fails, `run` writes a report with the status `failed` and
exits with status 0. It writes no report and exits with status 1 when:

- it cannot use the payload,
- neither `ipv4` nor `ipv6` is a feature of the node, or
- `timeout_seconds` passes before the run ends.

### Shutdown and exit status

On `SIGTERM` the node stops accepting assignments and polls with `slots` 0. It
exits when every run in progress is reported or dropped.

| Status | Meaning |
|---|---|
| 0 | Shutdown after `SIGTERM`, or `run` wrote a report. |
| 1 | Configuration error, or `run` wrote no report. |

A node does not exit on an error answer of the central server, `unauthorized`
and `node_disabled` at the first request included. It logs the error code and
keeps polling, so it returns to work when the token is installed or the node
is enabled.

## Related server routes

A multi-vantage test also needs routes for the operator of the central server
and for the user who submits a test. This page names them and does not specify their request and response fields.

- Node registry, on the admin API: `GET` and `POST /api/v1/vantage-points`,
  `GET`, `PATCH` and `DELETE /api/v1/vantage-points/{name}`, and
  `POST /api/v1/vantage-points/{name}/token` to replace a token. The registry
  shows for every node its status, the versions and features of its latest
  poll, and the number of its runs in progress.
- Submission: a `vantage` object in the request that creates a job, on the
  admin API and on the public API. `{"nodes": "all"}` asks for a test on every
  enabled node. A request without the object is a test from the central
  server alone.
- Results: the status of a job lists the state of each node. The result of the
  test has the nodes, the comparison and the anycast instances. The entries of
  one node run are read from
  `GET /api/v1/runs/{id}/vantage/{node}/result` and
  `GET /pub/api/v1/jobs/{public_id}/vantage/{node}/result`.
- Public node list: `GET /pub/api/v1/vantage-points` lists the enabled nodes
  with name, display name, features and status. It shows no address, no token
  state and no engine version.
- Settings of the central server: whether multi-vantage tests are enabled, and
  enabled for the public API, the public rate limits for them, the timeout of
  a test, the stale threshold, the time window of the comparison, and the size
  limit of a report.
