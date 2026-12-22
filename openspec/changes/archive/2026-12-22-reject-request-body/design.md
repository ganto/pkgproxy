## Context

See proposal.md - Why. Echo routes every repository request through two middlewares in order: `Cache`, which serves cache hits and handles DELETE, then `ForwardProxy`, which accepts only GET and HEAD and contacts the mirrors. `ForwardProxy` buffered the body so it could replay it across mirror retries and redirect hops.

## Goals / Non-Goals

**Goals:**
- Keep the proxy's memory use independent of the size of a client's request body.
- Apply the same policy to cache hits and forwarded requests.

**Non-Goals:**
- A global request-size limit for non-repository routes (landing page, health checks).
- Supporting clients that send a body with GET or HEAD.

## Decisions

**Reject bodies instead of reading up to a size limit.**
Package managers never send a body with GET or HEAD, so there is nothing legitimate to limit. Rejecting avoids picking a threshold and also stops the proxy from passing client-supplied data to mirrors. *Alternative:* `http.MaxBytesReader` with a small limit still buffers and forwards data for no use case.

**Check in both `Cache` and `ForwardProxy`.**
`Cache` runs first and can answer from disk before `ForwardProxy` runs, so the check must happen there for the policy to cover cache hits. `ForwardProxy` repeats it so it stays safe if it is ever used without `Cache`. The check is idempotent: after an empty chunked body has been probed, a second probe sees end of file again.

**Probe unknown-length bodies by reading one byte.**
A positive Content-Length is rejected without reading. For chunked requests (`ContentLength == -1`), `io.ReadFull` reads one byte: data means reject, clean EOF means empty, any other error means 400 with a "failed to read request body" message. Because this consumes a byte, the helper is named `consumeEmptyRequestBody` and documents that the body must not be read again.

**Always send upstream requests with `http.NoBody`.**
With bodies rejected up front, there is nothing to replay across retries and redirect hops, so the buffer and its plumbing through `tryMirrors` are removed.

## Risks / Trade-offs

- [A client that sends a body with GET or HEAD now gets 400] → No known package manager does this. The changelog entry states the new behaviour.
- [Unread bodies on rejected requests] → Go's HTTP server discards up to 256 KiB of an unread body and then closes the connection, so memory stays bounded.
