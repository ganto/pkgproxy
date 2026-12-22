## Purpose
Prevent clients from making the proxy buffer or forward request bodies, which package managers never send.

## ADDED Requirements

### Requirement: Reject repository requests with a body
The proxy SHALL respond with 400 Bad Request to any request for a configured repository path that carries a non-empty body, whether or not the requested file is cached. The proxy SHALL NOT forward such a request upstream, and SHALL NOT buffer the body. When a request has no declared Content-Length, the proxy SHALL read at most one byte to decide whether a body is present.

#### Scenario: Uncached request with a body
- **WHEN** a client sends a GET or HEAD request with a non-empty body for an uncached repository path
- **THEN** the proxy responds with 400 Bad Request
- **AND** no request is sent to any mirror

#### Scenario: Cached request with a body
- **WHEN** a client sends a GET or HEAD request with a non-empty body for a file that is in the cache
- **THEN** the proxy responds with 400 Bad Request instead of serving the cached file

#### Scenario: Chunked request with an empty body
- **WHEN** a client sends a GET request with chunked transfer encoding and an empty body
- **THEN** the proxy handles the request normally

#### Scenario: Request body cannot be read
- **WHEN** reading the request body to check for content fails with an error other than end of file
- **THEN** the proxy responds with 400 Bad Request
- **AND** no request is sent to any mirror
