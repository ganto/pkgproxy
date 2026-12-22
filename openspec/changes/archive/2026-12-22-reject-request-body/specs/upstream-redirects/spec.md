## MODIFIED Requirements

### Requirement: Follow multi-hop upstream redirects
The proxy SHALL follow upstream redirect responses (301, 302, 303, 307, 308) for each mirror attempt, up to a maximum of 10 redirect hops. Every hop SHALL replay the original request method with the same filtered request headers. Upstream requests SHALL NOT carry a body, because requests with a body are rejected before forwarding (see the `request-body-rejection` spec).

#### Scenario: Two-hop redirect chain is followed and cached
- **WHEN** a client requests a cacheable `.rpm` file and the mirror redirects A → B → C, where C returns 200
- **THEN** the proxy returns 200 with C's body to the client
- **AND** the file is written to the cache

#### Scenario: Single redirect still works
- **WHEN** the mirror returns a single redirect to a location that returns 200
- **THEN** the proxy returns 200 with the redirected body
