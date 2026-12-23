# Architecture

pkgproxy is a caching forward proxy for Linux package repositories, written in Go.

## Request Flow

```
Client → Cache middleware → ForwardProxy middleware → upstream mirrors
```

Both middlewares are registered as Echo middleware in `cmd/serve.go`. Order is significant: `Cache` runs first and either serves the file directly (cache hit) or installs a tee-writer to capture the response body for later caching. `ForwardProxy` then does the actual upstream fetch.

## Routing Convention

The **first path segment** of the URL is the repository name (e.g. `/fedora/...` → repo `fedora`). This is how `getRepoFromURI` / `isRepositoryRequest` route requests to the correct upstream config. Repository names must match `^[a-zA-Z0-9_~.-]*$`.

## Key Types

- `pkgProxy` (`pkg/pkgproxy/proxy.go`) — holds `upstreams` map (repo name → mirrors + cache instance), `transport`, and `retryBaseDelay`. The `PkgProxy` interface exposes only `Cache` and `ForwardProxy` middleware funcs.
- `upstream` — per-repository struct bundling a `FileCache`, a list of parsed mirror `*url.URL`s, and the retry count.
- `FileCache` (`pkg/cache/cache.go`) — interface backed by a filesystem cache. Uses atomic write (temp file + `os.Rename`) to prevent partial reads. Path traversal is prevented in `resolvedFilePath`.
- `RepoConfig` / `Repository` (`pkg/pkgproxy/repository.go`) — YAML-loaded config: each repository has `mirrors`, `suffixes` (cache candidates), and optional `retries`.

## Mirror Failover & Retry (`tryMirrors`)

Mirrors are tried in order. Per mirror, up to `retries` attempts are made (default 1). Exponential backoff (`retryBaseDelay * 2^(attempt-2)`, starting at 1 s) is triggered only on 5xx responses. Up to 10 redirects (301/302/303/307/308) are followed per attempt; HTTPS → HTTP downgrades are rejected, and an exceeded limit or rejected downgrade marks the mirror as failed. Connection-level errors skip immediately to the next mirror. The first 200 response wins; otherwise the last non-nil response is returned.

## Cache Write Path

When a file is a cache candidate and not yet cached, the `http.ResponseWriter` is replaced with a tee-writer that streams the response body to the client and to a temp file in the cache directory at the same time, so large packages are never held in memory. Once the response completes successfully, the temp file is committed atomically (see `FileCache`); its mtime is set to the upstream `Last-Modified` header value if present. The temp file is only committed if the upstream body was read to its end; otherwise it is discarded. A client disconnect does not abort the upstream fetch, so the file is still cached. Cache writes never break the client response: disk errors are logged and absorbed, and the client still receives whatever the upstream sent.

If reading the upstream body fails, clients must not mistake the result for a complete file. This applies to cached and non-cached paths:

- Before the first body byte, the client receives a 502. For this, `ForwardProxy` holds back the response headers until the first body byte arrives.
- After the first body byte, `ForwardProxy` logs the read error and aborts the client connection by panicking with `http.ErrAbortHandler`, which also skips the cache commit. The "client response" log line is then written at error level with `aborted=true`.

A response with neither `Content-Length` nor chunked encoding ends when the upstream closes the connection. If the upstream closes it cleanly but too early, the truncation cannot be detected and the file is cached.

## Header Filtering

Both request and response headers are whitelisted via `allowedRequestHeaders` / `allowedResponseHeaders` slices in `proxy.go`. Non-listed headers are stripped before forwarding.
