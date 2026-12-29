# gonemaster-vantage 1 "2026" "gonemaster" "User Commands"

## NAME

gonemaster-vantage - run one payload of the vantage node protocol

## SYNOPSIS

**gonemaster-vantage** **run** **--payload** *FILE* [*OPTIONS*]

## DESCRIPTION

**gonemaster-vantage run** reads one payload, runs the test it describes with the
gonemaster engine and writes one report to standard output. The payload and the
report are JSON objects defined by the vantage node protocol. The program sends
DNS queries and makes no connection to **gonemaster-server**.

Standard output contains the report and nothing else. Log lines and errors go
to standard error.

The program uses an address family when the host has a usable source address for
it. It writes no report when the host has none for either family, or when the
options turn off every family the host has.

## OPTIONS

A flag takes precedence over its environment variable. An empty environment
variable is the same as an unset one.

**--payload** *FILE*
: Read the payload from *FILE*, or from standard input when *FILE* is **-**.
  Required.

**--sourceaddr4** *ADDR*
: IPv4 source address of the queries. The host chooses the address by default.
  An address that is not on the host turns off IPv4.

**--sourceaddr6** *ADDR*
: IPv6 source address of the queries. The host chooses the address by default.
  An address that is not on the host turns off IPv6.

**--no-ipv4**
: Disable IPv4 queries.

**--no-ipv6**
: Disable IPv6 queries.

**--allow-non-global-targets**
: Let a payload allow queries to addresses that are not globally reachable. Such
  queries are sent only when the profile in the payload also has
  **net.allow_non_global_targets** set to true.

**--badkeys-path** *PATH*
: Directory of the badkeys blocklist. Default: **/usr/share/gonemaster/badkeys**.
  Without a blocklist there, the run skips the blocklist check and
  **badkeys_dataset** in the report is empty.

**--log-format** *FORMAT*
: Log format, **text** or **json**. Default: **text**.

**--log-level** *LEVEL*
: Lowest level of the log lines: **debug**, **info**, **warn** or **error**.
  Default: **info**.

**-h**, **--help**
: Show help and exit.

## ENVIRONMENT

**GONEMASTER_VANTAGE_SOURCEADDR4**
: As **--sourceaddr4**.

**GONEMASTER_VANTAGE_SOURCEADDR6**
: As **--sourceaddr6**.

**GONEMASTER_VANTAGE_NO_IPV4**
: As **--no-ipv4** when set to **true** or **1**.

**GONEMASTER_VANTAGE_NO_IPV6**
: As **--no-ipv6** when set to **true** or **1**.

**GONEMASTER_VANTAGE_ALLOW_NON_GLOBAL_TARGETS**
: As **--allow-non-global-targets** when set to **true** or **1**.

**GONEMASTER_VANTAGE_BADKEYS_PATH**
: As **--badkeys-path**.

**GONEMASTER_LOG_FORMAT**
: As **--log-format**.

**GONEMASTER_LOG_LEVEL**
: As **--log-level**.

## EXIT STATUS

**0**
: A report was written. Its **status** is **done**, or **failed** when the engine
  failed.

**1**
: No report was written: an option or the payload is not usable, neither address
  family is usable, or **timeout_seconds** passed before the run ended.

## EXAMPLES

A payload that tests **example.com** with the default profile:

    {
      "protocol": 1,
      "assignment": "example",
      "domain": "example.com",
      "stored_level": "INFO",
      "timeout_seconds": 280
    }

Run it from a file:

    gonemaster-vantage run --payload payload.json > report.json

Read the payload from standard input and use IPv4 only:

    gonemaster-vantage run --payload - --no-ipv6 < payload.json

## SEE ALSO

**gonemaster**(1), **gonemaster-server**(1)
