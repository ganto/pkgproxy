## 1. Tests (red)

- [x] 1.1 Add unit test: GET and HEAD with a Content-Length body, and chunked GET with data, return 400 and never reach upstream (`TestForwardProxyRejectsRequestBody`)
- [x] 1.2 Add unit test: chunked GET with an empty body is forwarded and returns 200 (`TestForwardProxyAllowsEmptyChunkedBody`)
- [x] 1.3 Add unit test: GET and HEAD with a body for a cached file return 400 instead of the file (`TestCacheHitRejectsRequestBody`), and confirm it fails without the check in `Cache`
- [x] 1.4 Add unit test: a body that fails to read with a non-EOF error returns 400 and never reaches upstream (`TestForwardProxyRejectsUnreadableBody`)
- [x] 1.5 Add unit test: `ForwardProxy` without `Cache` still rejects a body (`TestForwardProxyWithoutCacheRejectsRequestBody`)

## 2. Implementation

- [x] 2.1 Replace the unbounded `io.ReadAll` in `ForwardProxy` with `consumeEmptyRequestBody`, which reads at most one byte; verified by tests 1.1, 1.2 and 1.4
- [x] 2.2 Call the check in `Cache` before serving cache hits and in `ForwardProxy`; verified by tests 1.3 and 1.5
- [x] 2.3 Send upstream requests with `http.NoBody` and remove the body parameter from `tryMirrors` and `forwardClientRequestToOrigin`; existing redirect and retry tests still pass

## 3. Docs

- [x] 3.1 Add `CHANGELOG.md` `[Unreleased]` **Fixed** entry "Reject repository requests that carry a body, cached or not, to prevent memory exhaustion"

## 4. Verification

- [x] 4.1 Run `make ci-check` and confirm lint, govulncheck and tests pass
- [x] 4.2 Request a review of the diff and address findings
- [x] 4.3 Run `make e2e` and confirm all distros pass
