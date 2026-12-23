## Why

If the upstream connection drops in the middle of a response without a Content-Length (e.g. chunked), pkgproxy ends the client response cleanly and commits the truncated file to the cache, where it is served to every later client until someone deletes it. A mirror hiccup thereby turns into a persistent broken package. The same happens to gzip-encoded responses that do have a Content-Length when Go's transport decompresses them transparently, because it removes the header.

## What Changes

- Never commit a file to the cache if reading the upstream body failed, whether or not a Content-Length was present.
- If the upstream body fails after its first byte, abort the client connection instead of ending the response cleanly, so package managers see a failed download and can retry. This applies to cached and non-cached paths.
- If the upstream body fails before its first byte, respond with 502 Bad Gateway instead of an empty or incomplete 200.
- Keep logging a "client response" line for aborted requests, at error level and marked as aborted.
- Unchanged: a client disconnect does not stop the upstream fetch of a cacheable file or prevent it from being cached, and is not treated as an upstream failure.

## Capabilities

### New Capabilities
- `upstream-body-failure`: what the client and the operator see when an upstream response body cannot be read to its end.

### Modified Capabilities
- `streaming-cache-write`: a commit additionally requires that the upstream body was read to its end. A missing or malformed Content-Length no longer allows a commit after a failed read.

## Impact

- Code: `ForwardProxy` in `pkg/pkgproxy/proxy.go` and the request-logging middleware in `cmd/serve.go`.
- Tests: `pkg/pkgproxy/proxy_test.go` and `cmd/serve_test.go`. `TestCacheContentLengthMismatchRejectsCommit` has to be adapted because it currently expects a truncated transfer to end as a normal 200.
- Docs: `CHANGELOG.md` `[Unreleased]` and `docs/architecture.md`. README is unchanged.
- No new configuration options, no dependency changes.
- Truncated files that are already in a cache are not detected or removed. Operators have to delete them.
