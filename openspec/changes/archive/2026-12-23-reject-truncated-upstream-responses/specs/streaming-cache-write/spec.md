## ADDED Requirements

### Requirement: Commit requires a completely read upstream body
The cache middleware SHALL commit a temp file only if the upstream response body was read to its end without an error. If reading the upstream body fails, the commit MUST be skipped and the temp file removed, whether or not a `Content-Length` header is present.

#### Scenario: Truncated response without Content-Length is not cached
- **WHEN** the upstream sends part of a chunked body for a cacheable file and then drops the connection
- **THEN** neither the file nor a temp file remains in the cache

#### Scenario: Truncated gzip response is not cached
- **WHEN** the upstream response is decompressed by the proxy's HTTP transport, so its `Content-Length` is removed, and the connection drops mid-body
- **THEN** neither the file nor a temp file remains in the cache

#### Scenario: Next request fetches the file again
- **WHEN** a download was truncated and a client requests the same file again while the upstream is healthy
- **THEN** the file is fetched from upstream, served completely and committed to the cache

## MODIFIED Requirements

### Requirement: Cache middleware validates Content-Length before committing

The cache middleware SHALL compare the resilient writer's bytes-written count against the `Content-Length` response header (forwarded from upstream via `allowedResponseHeaders`) before committing the temp file. Since both the client and cache writers absorb errors, `io.Copy` reads the entire upstream body — a Content-Length mismatch indicates that the file on disk is not what the upstream announced. If `Content-Length` is present and the counts do not match, the commit MUST be skipped and the temp file cleaned up. If `Content-Length` is absent or cannot be parsed, only this validation SHALL be skipped; the commit still requires that the upstream body was read to its end.

#### Scenario: Complete download committed
- **WHEN** the upstream response has `Content-Length: 1000` and the resilient writer has written 1000 bytes
- **THEN** the temp file is committed to the cache

#### Scenario: Truncated upstream response rejected
- **WHEN** the upstream response has `Content-Length: 1000` but the resilient writer has only written 500 bytes (e.g. upstream connection dropped mid-stream)
- **THEN** `CommitTempFile` is not called, the temp file is cleaned up, and the failure is logged

#### Scenario: Oversized upstream response rejected
- **WHEN** the upstream response has `Content-Length: 1000` but the resilient writer has written more than 1000 bytes (e.g. buggy upstream)
- **THEN** `CommitTempFile` is not called, the temp file is cleaned up, and a warning is logged

#### Scenario: Missing Content-Length skips validation
- **WHEN** the upstream response does not include a `Content-Length` header (e.g. chunked encoding)
- **THEN** the Content-Length validation is skipped and the commit proceeds based on the other checks (upstream body read to its end, status 200, bytes written > 0, writer not failed)

#### Scenario: Malformed Content-Length skips validation
- **WHEN** the upstream response includes a `Content-Length` header that cannot be parsed as an integer
- **THEN** the Content-Length validation is skipped and the commit proceeds based on the other checks (upstream body read to its end, status 200, bytes written > 0, writer not failed)
