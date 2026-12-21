# Multi-vantage testing

A multi-vantage test runs the same test of one domain on several
vantage nodes in different networks and compares the results. The
comparison finds delegation errors that depend on where the test runs:
anycast instances that return different answers, routing faults,
network filtering, etc.

A vantage node runs `gonemaster-vantage`. It polls `gonemaster-server` for
assignments, runs each one with the engine and reports the result. A node has
no listening port; it opens every connection to the server itself.

Multi-vantage testing is not implemented yet. The server and the node program
are built against this specification:

- [protocol.md](protocol.md): the node protocol (poll, payload, report), node
  authentication and the options of the node program.