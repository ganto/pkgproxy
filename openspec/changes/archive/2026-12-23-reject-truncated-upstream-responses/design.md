## Context

See proposal.md - Why. `Cache` wraps `ForwardProxy`. On cacheable misses it replaces the response writer with a tee to the client and a temp file, and both sides absorb write errors (`safeWriter`, `resilientWriter`). `ForwardProxy` discards the `io.Copy` error, so nothing downstream knows the body was cut short.

The approach below was tried in a throwaway prototype against `newEchoApp` over real TCP with Echo v5.4.6, using upstreams that abort at different points. Observed:

| Upstream aborts | Today | Prototype |
|---|---|---|
| mid-body, no Content-Length | complete 200, file cached | client error, not cached |
| mid-body, with Content-Length | client error, not cached | client error, not cached |
| before first byte, no Content-Length | empty 200 | 502 |
| before first byte, with Content-Length | 200, then client error | 502 |
| mid-body, gzip decompressed by the transport | complete 200, file cached | client error, not cached |

An abort panic had these effects on the surrounding middleware:
- `Recover` re-panics `http.ErrAbortHandler`, and `net/http` closes the connection without printing a stack trace.
- The cleanup defer in `Cache` runs and leaves no temp file. The commit code after `next(c)` is skipped.
- The request-logging middleware in `cmd/serve.go` logs nothing, because it logs after `next(c)` returns.

## Goals / Non-Goals

**Goals:**
- Handle the failure in one place for cached and non-cached paths.
- Keep `ForwardProxy` correct when used without `Cache` or without the middleware in `cmd/serve.go`.

**Non-Goals:**
- Failing over to another mirror or retrying when the body fails. After the first byte it is too late. Before it, failover would be possible but changes `tryMirrors`; it can be a separate change.
- Resuming truncated downloads with Range requests.
- Verifying package checksums, or finding truncated files that are already cached.

## Decisions

**Record read errors in a small reader wrapper around `rsp.Body`.**
The wrapper remembers any error other than `io.EOF` returned by `Read`. After the copy, a recorded error means the upstream failed. An `io.Copy` error without a recorded one is a client write error and is ignored as today. This works the same on cached and non-cached paths and does not rely on which writers absorb errors. *Alternative:* treating every `io.Copy` error as an upstream failure is right on cacheable misses, but on non-cached paths it would report client disconnects as upstream failures.

**Abort with `panic(http.ErrAbortHandler)` in `ForwardProxy`.**
This is the way `net/http` provides to end a response visibly broken, and `httputil.ReverseProxy` does the same. The panic also skips the commit in `Cache`, and the existing defer cleans up, so `Cache` needs no code change. *Alternative:* return a sentinel error and let `cmd/serve.go` panic. That keeps control flow explicit, but the response is already committed, so any setup without that middleware would again end the response cleanly.

**Read ahead to the first body byte before writing the response.**
`ForwardProxy` wraps the recording reader in a `bufio.Reader` with a 32 KiB buffer (the size `io.Copy` uses) and calls `Peek(1)`. An error other than `io.EOF` returns the same kind of 502 `echo.NewHTTPError` as other upstream failures. The check happens before upstream headers are copied, otherwise the 502 would carry the upstream's Content-Length. `io.EOF` means a valid empty body, which also covers HEAD. *Alternative:* aborting here as well is simpler, but a 502 is possible at this point and tells the client and the log what went wrong.

**Write the request log line in a defer.**
The logging middleware sets an `aborted` flag before `next(c)`, clears it when `next(c)` returns, and logs from a deferred function. If the flag is still set, the line is logged at error level with `aborted=true`; the status stays what was sent (usually 200). It does not call `recover`, so the panic continues to `net/http`. Lines for completed requests keep their current fields. *Alternative:* recover, log and re-panic does the same with more code.

**Keep the Content-Length check in `Cache`.**
With Go's default transport a short body already surfaces as a read error, so the check rarely triggers. It stays as a cheap safeguard for custom transports.

## Risks / Trade-offs

- [A response with neither Content-Length nor chunked encoding ends when the connection closes, so an upstream that closes cleanly too early looks complete] → Cannot be detected at the HTTP level. Connection resets are still detected. Accepted and noted in `docs/architecture.md`.
- [For small responses the client may see the connection close without any response headers, because `net/http` discards its unflushed buffer] → It is still a clear failure. Tests must accept an error from either the request or the body read.
- [Response headers are held back until the first body byte arrives] → Package downloads are not interactive and the wait is the upstream's own delay.
- [Tests that call `app.ServeHTTP` with a recorder crash on the abort panic] → Truncation tests use `httptest.NewServer`. The one existing test affected is adapted, not deleted.
- [Clients that silently accepted truncated files now see errors] → Intended, and stated in the changelog.
