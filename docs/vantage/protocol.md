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
is stale. A stale node is online again with its next poll. Neither operator has
to act.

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
