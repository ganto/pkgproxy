## 1. Upstream body failures in ForwardProxy

- [x] 1.1 Add failing tests in `pkg/pkgproxy/proxy_test.go`, using `httptest.NewServer` for upstream and proxy, for an upstream that sends "partial", flushes and panics with `http.ErrAbortHandler`: without Content-Length on a cacheable and a non-cacheable path, with `Content-Length: 100`, and gzip-encoded with a client that sends no `Accept-Encoding`. Assert that the request or body read fails and that the cache directory contains no files, including `*.tmp`. Verify that the cases without Content-Length and with gzip fail on the current code
- [x] 1.2 Add failing tests for an upstream that drops the connection after the headers, with and without Content-Length: the client gets a complete 502 and nothing is cached. Verify they fail on the current code
- [x] 1.3 Record upstream read errors in a reader wrapper; in `ForwardProxy`, log a recorded error with request ID and URI and panic with `http.ErrAbortHandler`. Verify the tests from 1.1 pass
- [x] 1.4 Peek the first body byte before copying upstream headers and return a 502 on a read error other than `io.EOF`. Verify the tests from 1.2 pass
- [x] 1.5 Adapt `TestCacheContentLengthMismatchRejectsCommit` to use a custom `Transport` whose body ends cleanly after fewer bytes than its Content-Length header, so it still covers the check in `Cache`. Verify it fails if that check is removed
- [x] 1.6 Add tests for behaviour that must not change: a clean empty 200, HEAD with Content-Length, a client disconnect on a cacheable path (complete file is cached), a client disconnect on a non-cacheable path (no upstream failure logged), and a complete download after a truncated one (file is served and cached). Verify they pass with `go test -race ./pkg/pkgproxy/`
- [x] 1.7 Update "Cache Write Path" in `docs/architecture.md`: the aborted client response, the 502 before the first byte, and the undetectable clean close without Content-Length or chunked encoding. Verify the text matches the specs
- [x] 1.8 Add a `CHANGELOG.md` `[Unreleased]` **Fixed** entry "Fail truncated upstream downloads instead of caching and serving them as complete files". Verify it is 80-100 characters long

## 2. Request logging

- [x] 2.1 Add a failing test in `cmd/serve_test.go` that runs `newEchoApp` behind `httptest.NewServer` with a truncating upstream and captures the log: exactly one "client response" line, at error level with `aborted=true`, and the client request fails. Also assert that a completed request logs one line without `aborted`. Verify the truncation case fails without the change
- [x] 2.2 Log from a deferred function in the request-logging middleware in `cmd/serve.go`, without recovering the panic. Verify the test from 2.1 passes

## 3. Integration checks

- [x] 3.1 Run `make ci-check` and confirm lint, govulncheck and tests pass
- [ ] 3.2 Run `make e2e`, or the `e2e.yaml` GitHub workflow if no container runtime is available, and confirm all distros pass. The distro tests use real mirrors, so they check for regressions; truncation itself is covered by 1.1 and 2.1
