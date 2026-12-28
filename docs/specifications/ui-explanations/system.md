# Public UI explanations: SYSTEM

## Tag NON_GLOBAL_QUERY_BLOCKED

Header: Query skipped for a non-public address

Description:

One of your nameservers points at a private, loopback, or otherwise non-globally-reachable address, so this service did not send a query to it and could not fully check that server. A public nameserver should have a public, globally reachable address.

## Tag LIMIT_REACHED

Header: Test limit reached

Description:

Your domain, or a zone above it, exceeds a limit of this test: 32 nameserver names per zone, 16 addresses per name, 512 addresses in total, 4 DNSSEC keys sharing one key tag, 8 signatures per record set, or 50 NSEC3 hash iterations. The test checked what lies within the limit and skipped the rest, so the results say nothing about what was skipped. If the only valid signature or key was skipped, the signature is reported as invalid. This finding does not change the score.

## Tag TESTCASE_ERROR

Header: Check did not complete

Description:

An internal error in this service stopped one check before it finished, so the results lack what that check would have found. The other checks ran, and the grade comes from them. The error is not a fault found in your domain. Run the test again; if it repeats, report it together with the domain name.

## Tag MODULE_ERROR

Header: Group of checks did not complete

Description:

An internal error in this service stopped a group of checks before it finished, so the results lack what those checks would have found. The other checks ran, and the grade comes from them. The error is not a fault found in your domain. Run the test again; if it repeats, report it together with the domain name.

## Tag MALFORMED_RESPONSE

Header: Malformed response from a nameserver

Description:

A nameserver answered a query with a message that breaks the DNS format, so this service could not use the answer and treated the query as failed. Examples are a second OPT record, extra bytes after the message, a message that ends too early, and an operation code that differs from the one in the query. Resolvers may reject the same answers. This finding does not change the score.
