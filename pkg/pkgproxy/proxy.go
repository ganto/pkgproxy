// Copyright 2022 Reto Gantenbein
// SPDX-License-Identifier: Apache-2.0
package pkgproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ganto/pkgproxy/pkg/cache"
	"github.com/ganto/pkgproxy/pkg/utils"
	echo "github.com/labstack/echo/v5"
)

type (
	PkgProxy interface {
		Cache(echo.HandlerFunc) echo.HandlerFunc
		ForwardProxy(echo.HandlerFunc) echo.HandlerFunc
	}

	PkgProxyConfig struct {
		CacheBasePath    string
		RepositoryConfig *RepoConfig

		// To customize the transport to remote.
		// Examples: If custom TLS certificates are required.
		Transport http.RoundTripper
	}

	pkgProxy struct {
		transport      http.RoundTripper
		upstreams      map[string]upstream
		retryBaseDelay time.Duration
	}
	upstream struct {
		cache   cache.FileCache
		mirrors []*url.URL
		retries int
	}
)

const httpMethodDelete = "DELETE"
const jsonKeyMessage = "message"

// Size of the buffer used to copy upstream response bodies, same as in io.Copy
const copyBufferSize = 32 * 1024

var (
	// HTTP methods that are allowed for the cache
	allowedCacheMethods = []string{
		"GET",
		"HEAD",
		httpMethodDelete,
	}

	// HTTP methods that are allowed for the proxy
	allowedProxyMethods = []string{
		"GET",
		"HEAD",
	}

	// HTTP request headers that will be forwarded to origin server
	allowedRequestHeaders = []string{
		"Accept",
		"Accept-Encoding",
		"Accept-Language",
		"Authorization",
		"Cache-Control",
		"Cookie",
		"Range",
		"Referer",
		"User-Agent",
	}

	// HTTP response headers that will be forwarded to client
	allowedResponseHeaders = []string{
		"Accept-Ranges",
		"Age",
		"Allow",
		"Content-Encoding",
		"Content-Language",
		"Content-Length",
		"Content-Type",
		"Cache-Control",
		"Date",
		"Etag",
		"Expires",
		"Last-Modified",
		"Location",
		"Server",
		"Vary",
	}

	// Default number of attempts per mirror (1 = no retry)
	defaultRetries = 1

	// Base delay for exponential backoff between retry attempts (1s, 2s, 4s, ...)
	retryBaseDelay = 1 * time.Second

	// Maximum number of redirect hops followed per mirror attempt
	maxRedirects = 10

	// Status codes which will trigger a new request to the "Location" header
	redirectStatusCodes = []int{
		301,
		302,
		303,
		307,
		308,
	}
)

func New(config *PkgProxyConfig) PkgProxy {
	transport := config.Transport
	if config.Transport == nil {
		transport = http.DefaultTransport
	}

	upstreams := map[string]upstream{}
	for _, repo := range utils.KeysFromMap(config.RepositoryConfig.Repositories) {
		var mirrors []*url.URL
		for _, mirror := range config.RepositoryConfig.Repositories[repo].Mirrors {
			url, err := url.Parse(mirror)
			if err == nil {
				mirrors = append(mirrors, url)
			}
		}
		retries := config.RepositoryConfig.Repositories[repo].Retries
		if retries < 1 {
			retries = defaultRetries
		}
		upstreams[repo] = upstream{
			cache: cache.New(&cache.CacheConfig{
				BasePath:     config.CacheBasePath,
				FileSuffixes: config.RepositoryConfig.Repositories[repo].CacheSuffixes,
				Exclude:      config.RepositoryConfig.Repositories[repo].Exclude,
			}),
			mirrors: mirrors,
			retries: retries,
		}
	}
	return &pkgProxy{
		transport:      transport,
		upstreams:      upstreams,
		retryBaseDelay: retryBaseDelay,
	}
}

// This middleware function checks if a request can be served from the
// local cache and does so if possible. Otherwise it will make sure the
// response is cached if necessary.
func (pp *pkgProxy) Cache(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		var repoCache cache.FileCache
		var rw *resilientWriter

		// the request URI might be changed later, keep the original value
		uri := strings.Clone(c.Request().RequestURI)

		if pp.isRepositoryRequest(uri) {
			if !utils.Contains(allowedCacheMethods, c.Request().Method) {
				return c.JSON(http.StatusMethodNotAllowed, map[string]string{jsonKeyMessage: fmt.Sprintf("Cache does not allow method %s\n", c.Request().Method)})
			}
			// Clients never need to send a body to the proxy. Reject it before
			// serving from cache so the policy applies to cache hits as well.
			if rejected, err := rejectRequestBody(c); rejected {
				return err
			}
			repoCache = pp.upstreams[getRepoFromURI(uri)].cache

			if repoCache.IsCacheCandidate(uri) {
				if repoCache.IsCached(uri) {
					// serve or delete from cache
					if c.Request().Method == httpMethodDelete {
						slog.Info("cache delete", "request_id", requestID(c), "uri", uri)
						if err := repoCache.DeleteFile(uri); err != nil {
							return c.JSON(http.StatusInternalServerError, map[string]string{jsonKeyMessage: err.Error()})
						}
						return c.JSON(http.StatusOK, map[string]string{jsonKeyMessage: "Success"})
					}
					filePath, err := repoCache.GetFilePath(uri)
					if err != nil {
						return c.JSON(http.StatusForbidden, map[string]string{jsonKeyMessage: "Forbidden"})
					}
					absPath, err := filepath.Abs(filePath)
					if err != nil {
						return c.JSON(http.StatusInternalServerError, map[string]string{jsonKeyMessage: err.Error()})
					}
					return c.FileFS(filepath.Base(absPath), os.DirFS(filepath.Dir(absPath)))
				} else {
					if c.Request().Method == httpMethodDelete {
						return c.JSON(http.StatusNotFound, map[string]string{jsonKeyMessage: "Not Found"})
					}
					// Stream response to both client and cache temp file
					rw = newResilientWriter(repoCache, uri)
					if resp, _ := echo.UnwrapResponse(c.Response()); resp != nil {
						sw := newSafeWriter(resp.ResponseWriter)
						bodyWriter := io.MultiWriter(sw, rw)
						writer := &bufferWriter{
							Writer:         bodyWriter,
							ResponseWriter: resp.ResponseWriter,
							safe:           sw,
						}
						resp.ResponseWriter = writer
					}
				}
			}
		}

		// Ensure temp file cleanup runs regardless of next(c) outcome.
		// The error handler middleware above Cache may write an error response
		// through the wrapped ResponseWriter after Cache returns, so we need
		// cleanup even on error paths.
		if rw != nil {
			defer func() {
				// Disable prevents writes from error handlers that run
				// after Cache returns (e.g. the 502 JSON body).
				rw.Disable()
				// Close before Remove to avoid leaking file descriptors and
				// to ensure removal succeeds on all platforms.
				_ = rw.Close()
				if tmpPath := rw.TmpPath(); tmpPath != "" {
					_ = os.Remove(tmpPath)
				}
			}()
		}

		if err := next(c); err != nil {
			return err
		}

		if pp.isRepositoryRequest(uri) && rw != nil {
			// Close temp file before commit or cleanup. A close error means the
			// file may not have been fully flushed, so skip the commit.
			if err := rw.Close(); err != nil {
				slog.Error("cache temp file close failed", "request_id", requestID(c), "uri", uri, "error", err)
				rw.failed = true
			}

			resp, _ := echo.UnwrapResponse(c.Response())
			if repoCache.IsCacheCandidate(uri) && !repoCache.IsCached(uri) && resp != nil && resp.Status == 200 && rw.bytesWritten > 0 && !rw.failed {
				// Content-Length validation
				commitOK := true
				if clHeader := c.Response().Header().Get("Content-Length"); clHeader != "" {
					if expectedLen, err := strconv.ParseInt(clHeader, 10, 64); err == nil {
						if rw.bytesWritten != expectedLen {
							slog.Warn("cache write skipped: Content-Length mismatch",
								"request_id", requestID(c), "uri", uri,
								"expected", expectedLen, "actual", rw.bytesWritten)
							commitOK = false
						}
					}
				}

				if commitOK {
					timestamp := time.Now().Local()
					if c.Response().Header().Get("Last-Modified") != "" {
						timestamp, _ = http.ParseTime(c.Response().Header().Get("Last-Modified"))
					}
					// CommitTempFile renames the file; the deferred Remove becomes a harmless ENOENT
					if err := repoCache.CommitTempFile(rw.TmpPath(), uri, timestamp); err != nil {
						// don't fail request if we cannot write to cache
						slog.Error("cache commit failed", "request_id", requestID(c), "uri", uri, "error", err)
					}
				}
			}
		}

		return nil
	}
}

// Proxy request to upstream
func (pp *pkgProxy) ForwardProxy(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		clientReq := c.Request()
		clientRespW := c.Response()

		if !pp.isRepositoryRequest(clientReq.RequestURI) {
			return next(c)
		}

		if !utils.Contains(allowedProxyMethods, c.Request().Method) {
			return c.JSON(http.StatusMethodNotAllowed, map[string]string{jsonKeyMessage: fmt.Sprintf("Forward proxy does not allow method %s\n", c.Request().Method)})
		}

		// GET and HEAD requests from package managers never carry a body. Reject any
		// request that does, so a client cannot make the proxy buffer or forward
		// arbitrary amounts of data.
		// The Cache middleware performs the same check; repeat it here so ForwardProxy
		// is safe on its own.
		if rejected, err := rejectRequestBody(c); rejected {
			return err
		}

		repo := getRepoFromURI(clientReq.RequestURI)

		// Derive an upstream context that is independent of client disconnects
		// but preserves any existing request deadline, so upstream calls remain bounded.
		upstreamCtx := context.Background()
		if deadline, ok := clientReq.Context().Deadline(); ok {
			var cancel context.CancelFunc
			upstreamCtx, cancel = context.WithDeadline(context.Background(), deadline)
			defer cancel()
		}

		rsp, err := pp.tryMirrors(upstreamCtx, requestID(c), clientReq, repo)
		if rsp != nil {
			defer rsp.Body.Close()
		}
		if err != nil {
			return echo.NewHTTPError(http.StatusBadGateway, fmt.Sprintf("request to upstream server failed: %v", err)).Wrap(err)
		}
		if rsp == nil {
			return echo.NewHTTPError(http.StatusBadGateway, "no mirror returned a response")
		}

		// Wait for the first body byte while an error response is still possible.
		// io.EOF is a valid empty body.
		upstreamBody := &errRecordingReader{r: rsp.Body}
		body := bufio.NewReaderSize(upstreamBody, copyBufferSize)
		if _, err := body.Peek(1); err != nil && !errors.Is(err, io.EOF) {
			return echo.NewHTTPError(http.StatusBadGateway, fmt.Sprintf("reading upstream response failed: %v", err)).Wrap(err)
		}

		// copy response to client
		for name, value := range filterHeaders(rsp.Header, allowedResponseHeaders) {
			clientRespW.Header()[name] = value
		}
		clientRespW.WriteHeader(rsp.StatusCode)
		// Errors writing to the client are ignored, only a failed upstream read matters.
		_, _ = io.Copy(clientRespW, body)
		if upstreamBody.err != nil {
			slog.Error("upstream response body failed", "request_id", requestID(c), "uri", clientReq.RequestURI, "error", upstreamBody.err)
			// Break the client connection, so the truncated body is not mistaken for
			// a complete one. This also skips the commit in the Cache middleware.
			panic(http.ErrAbortHandler)
		}

		return nil
	}
}

// errRecordingReader remembers the first error other than io.EOF returned by r,
// to tell upstream read errors from client write errors after an io.Copy.
type errRecordingReader struct {
	r   io.Reader
	err error
}

func (r *errRecordingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}

// tryMirrors iterates the mirrors for repo in order, following up to maxRedirects
// redirects per mirror attempt (HTTPS to HTTP downgrades are rejected), and returns
// the first 200 response. Each mirror is attempted up to the configured number of
// retries (useful when a redirector like download.fedoraproject.org sends
// traffic to a broken mirror — retrying may yield a different, working mirror).
// If no mirror returns 200, the last non-nil response (possibly non-200) is returned
// with a nil error. A non-nil error is only returned when the last mirror attempt
// failed at the connection level (e.g. DNS failure, refused connection) — not when
// the server replied with a non-200 HTTP status.
func (pp *pkgProxy) tryMirrors(ctx context.Context, rid string, req *http.Request, repo string) (*http.Response, error) {
	var rsp *http.Response
	var err error

	retries := pp.upstreams[repo].retries

	for i, mirror := range pp.upstreams[repo].mirrors {
		for attempt := 1; attempt <= retries; attempt++ {
			// Close response from previous failed attempt before retrying.
			if rsp != nil {
				_ = rsp.Body.Close()
				rsp = nil
			}

			if attempt > 1 {
				delay := pp.retryBaseDelay * (1 << (attempt - 2))
				slog.Info("retrying mirror", "request_id", rid, "mirror_index", i, "attempt", attempt, "delay", delay)
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			}

			upstreamPath := path.Join(mirror.Path, strings.TrimPrefix(req.URL.Path, "/"+repo))
			target := &url.URL{
				Scheme:   mirror.Scheme,
				Host:     mirror.Host,
				Path:     upstreamPath,
				RawQuery: req.URL.RawQuery,
			}
			rsp, err = pp.forwardClientRequestToOrigin(ctx, rid, req, target)
			if err != nil {
				slog.Warn("upstream request failed", "request_id", rid, "mirror_index", i, "attempt", attempt, "error", err)
				break // connection-level error, skip to next mirror
			}
			slog.Info("upstream response", "request_id", rid, "status", rsp.Status, "headers", rsp.Header)

			// Follow HTTP redirects up to maxRedirects hops.
			for hop := 0; utils.Contains(redirectStatusCodes, rsp.StatusCode); hop++ {
				location, locErr := rsp.Location()
				_ = rsp.Body.Close()
				rsp = nil
				switch {
				case locErr != nil:
					err = locErr
				case hop == maxRedirects:
					err = fmt.Errorf("stopped after %d redirects", maxRedirects)
				case target.Scheme == "https" && location.Scheme == "http":
					err = fmt.Errorf("refusing redirect from %s to %s: HTTPS to HTTP downgrade", target.Redacted(), location.Redacted())
				}
				if err != nil {
					slog.Warn("upstream request failed", "request_id", rid, "mirror_index", i, "attempt", attempt, "error", err)
					break // bad redirect, skip to next mirror
				}
				target = location
				rsp, err = pp.forwardClientRequestToOrigin(ctx, rid, req, target)
				if err != nil {
					slog.Warn("upstream request failed", "request_id", rid, "mirror_index", i, "attempt", attempt, "error", err)
					break // connection-level error, skip to next mirror
				}
				slog.Info("upstream response", "request_id", rid, "status", rsp.Status, "headers", rsp.Header)
			}
			if rsp == nil {
				break
			}

			if rsp.StatusCode == http.StatusOK {
				return rsp, nil
			}

			// Retry this mirror if we got a server error (5xx) and have attempts left.
			if rsp.StatusCode >= 500 && attempt < retries {
				slog.Warn("upstream server error, will retry", "request_id", rid, "mirror_index", i, "attempt", attempt, "status", rsp.StatusCode)
				continue
			}

			// Non-5xx non-200 (e.g. 404): no point retrying this mirror.
			break
		}
	}

	return rsp, err
}

func (pp *pkgProxy) forwardClientRequestToOrigin(ctx context.Context, rid string, req *http.Request, origin *url.URL) (*http.Response, error) {
	headers := filterHeaders(req.Header, allowedRequestHeaders)

	slog.InfoContext(ctx, "upstream request", "request_id", rid, "method", req.Method, "origin", origin)
	// Construct request to send to origin server
	upstreamReq := (&http.Request{
		Body:          http.NoBody,
		Close:         req.Close,
		ContentLength: 0,
		Header:        headers,
		Method:        req.Method,
		URL:           origin,
	}).WithContext(ctx)
	return pp.transport.RoundTrip(upstreamReq)
}

// errRequestBodyNotAllowed is returned by consumeEmptyRequestBody when the
// request carries a body.
var errRequestBodyNotAllowed = errors.New("request body not allowed")

// consumeEmptyRequestBody makes sure req has no body. It returns
// errRequestBodyNotAllowed if a body is present, or the read error if the body
// could not be read. If the request has no declared Content-Length (e.g. chunked
// transfer encoding), it reads and discards up to one byte of the body to find
// out, so the body must not be read again afterwards.
func consumeEmptyRequestBody(req *http.Request) error {
	if req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 {
		return nil
	}
	if req.ContentLength > 0 {
		return errRequestBodyNotAllowed
	}
	n, err := io.ReadFull(req.Body, make([]byte, 1))
	switch {
	case n > 0:
		return errRequestBodyNotAllowed
	case errors.Is(err, io.EOF):
		return nil
	default:
		return err
	}
}

// rejectRequestBody writes a 400 response and returns true if the request
// carries a body or its body cannot be read.
func rejectRequestBody(c *echo.Context) (bool, error) {
	req := c.Request()
	err := consumeEmptyRequestBody(req)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, errRequestBodyNotAllowed):
		return true, c.JSON(http.StatusBadRequest, map[string]string{jsonKeyMessage: fmt.Sprintf("Proxy does not allow a request body with method %s\n", req.Method)})
	default:
		return true, c.JSON(http.StatusBadRequest, map[string]string{jsonKeyMessage: fmt.Sprintf("Failed to read request body: %v\n", err)})
	}
}

// filterHeaders returns a new http.Header containing only the allowed header keys from src.
func filterHeaders(src http.Header, allowed []string) http.Header {
	dst := http.Header{}
	for _, name := range allowed {
		if value, ok := src[name]; ok {
			dst[name] = value
		}
	}
	return dst
}

// Return the X-Request-ID header value from the echo context
func requestID(c *echo.Context) string {
	return c.Response().Header().Get(echo.HeaderXRequestID)
}

// Check if the request should be handled by PkgProxy
func (pp *pkgProxy) isRepositoryRequest(uri string) bool {
	repo := getRepoFromURI(uri)
	return utils.Contains(utils.KeysFromMap(pp.upstreams), repo)
}

// Return the repository name of the URL without leading "/"
func getRepoFromURI(uri string) string {
	return strings.TrimPrefix(utils.RouteFromURI(uri), "/")
}
