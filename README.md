# Infinity Void

A distributed rate limiter and API gateway, written in Go. The gateway runs limiting inside its request pipeline:

- a local GCRA stage absorbs bursts;
- a global stage keeps counts in Valkey, updated atomically;
- each policy chooses to fail open or fail closed.

The same engine also runs as a gRPC rate-limit service that Envoy can call.

> Status: **design phase**. Start with the [documentation index](docs/README.md).
