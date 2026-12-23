# upstream-body-failure Specification

## Purpose

Define how pkgproxy reacts when an upstream response body cannot be read to its end, so that clients never mistake a truncated download for a complete one and operators can see the failure.

## Requirements

### Requirement: Abort the client response when the upstream body fails mid-transfer
If reading the upstream response body fails after at least one body byte was received, the proxy SHALL abort the client connection without completing the response. This SHALL apply whether or not the upstream declared a Content-Length and whether or not the requested file is a cache candidate.

#### Scenario: Truncated response without Content-Length
- **WHEN** the upstream sends part of a chunked body for a cacheable file and then drops the connection
- **THEN** the client's request fails with a transport or body read error instead of completing as a 200

#### Scenario: Truncated response for a non-cacheable file
- **WHEN** the upstream sends part of a chunked body for a file that is not a cache candidate and then drops the connection
- **THEN** the client's request fails with a transport or body read error instead of completing as a 200

#### Scenario: Truncated response with Content-Length
- **WHEN** the upstream declares `Content-Length: 100`, sends fewer bytes and then drops the connection
- **THEN** the client's request fails with a transport or body read error

### Requirement: Respond with 502 when the upstream body fails before its first byte
If reading the upstream response body fails before any body byte was received, the proxy SHALL respond with 502 Bad Gateway. The 502 response SHALL NOT carry response headers copied from the failed upstream response.

#### Scenario: Connection dropped after the response headers
- **WHEN** the upstream sends 200 response headers and drops the connection before the first body byte, with or without a Content-Length
- **THEN** the client receives a complete 502 response
- **AND** nothing is committed to the cache

#### Scenario: Complete but empty upstream body
- **WHEN** the upstream sends a 200 response whose body ends cleanly without any bytes
- **THEN** the client receives a 200 response with an empty body

#### Scenario: HEAD request
- **WHEN** a client sends a HEAD request and the upstream answers with 200 and a Content-Length
- **THEN** the client receives a 200 response with that Content-Length

### Requirement: Distinguish client write errors from upstream read errors
The proxy SHALL treat only errors from reading the upstream body as upstream failures. An error writing to the client SHALL NOT be reported as an upstream failure.

#### Scenario: Client disconnects from a cacheable download
- **WHEN** the client disconnects while a cacheable file is being downloaded and the upstream body is then read to its end
- **THEN** the complete file is committed to the cache
- **AND** no upstream failure is logged

#### Scenario: Client disconnects from a non-cacheable download
- **WHEN** the client disconnects while a file that is not a cache candidate is being downloaded
- **THEN** no upstream failure is logged

### Requirement: Log failed upstream transfers
When the upstream body fails mid-transfer, the proxy SHALL log the read error with the request ID and URI. It SHALL also still log the client response line for that request, at error level and marked as aborted.

#### Scenario: Aborted response is logged
- **WHEN** the proxy aborts a client response because the upstream body failed
- **THEN** the log contains the upstream read error with the request ID and URI
- **AND** the log contains a client response line for the same request ID at error level that is marked as aborted

#### Scenario: Completed response is logged as before
- **WHEN** a response completes normally
- **THEN** its client response line is logged once and is not marked as aborted
