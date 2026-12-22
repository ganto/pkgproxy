## Why

A security review found that `ForwardProxy` reads the entire request body into memory with no size limit before forwarding it (CWE-789). Anyone who can reach a repository path can send GET or HEAD requests with large bodies and, by sending several at once, exhaust the proxy's memory and disrupt package traffic.

## What Changes

- Respond with 400 Bad Request to any repository request that carries a non-empty body, whether or not the requested file is cached. Package managers never send a body with GET or HEAD.
- Never buffer request bodies. Requests without a declared Content-Length are checked by reading at most one byte.
- A request whose body cannot be read also gets 400 and is not forwarded.
- Upstream requests, including every redirect hop, are always sent without a body.

## Capabilities

### New Capabilities
- `request-body-rejection`: which client requests the proxy refuses because they carry a body, and how it responds.

### Modified Capabilities
- `upstream-redirects`: redirect hops replay the method and filtered headers but no longer replay a buffered body.

## Impact

- Code: the `Cache` and `ForwardProxy` middleware and the upstream request construction in `pkg/pkgproxy/proxy.go`. Unit tests in `pkg/pkgproxy/proxy_test.go`.
- Docs: `CHANGELOG.md` `[Unreleased]`.
- No new configuration options, no dependency changes. README is unchanged.
