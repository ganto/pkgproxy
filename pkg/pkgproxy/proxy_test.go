// Copyright 2026 Reto Gantenbein
// SPDX-License-Identifier: Apache-2.0
package pkgproxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	echo "github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestProxy creates a pkgProxy with a single "testrepo" repository using the given mirrors.
// Returns the proxy and the temporary cache directory path.
func newTestProxy(t *testing.T, mirrors []string) (PkgProxy, string) {
	t.Helper()
	cacheDir := t.TempDir()
	repoConfig := &RepoConfig{
		Repositories: map[string]Repository{
			"testrepo": {
				CacheSuffixes: []string{".rpm"},
				Mirrors:       mirrors,
			},
		},
	}
	pp := New(&PkgProxyConfig{
		CacheBasePath:    cacheDir,
		RepositoryConfig: repoConfig,
	})
	return pp, cacheDir
}

// newTestProxyWithRetries creates a pkgProxy with a single "testrepo" repository using the given mirrors and retries.
// The retry delay is set to zero for fast tests.
func newTestProxyWithRetries(t *testing.T, mirrors []string, retries int) (PkgProxy, string) {
	t.Helper()
	cacheDir := t.TempDir()
	repoConfig := &RepoConfig{
		Repositories: map[string]Repository{
			"testrepo": {
				CacheSuffixes: []string{".rpm"},
				Mirrors:       mirrors,
				Retries:       retries,
			},
		},
	}
	pp := New(&PkgProxyConfig{
		CacheBasePath:    cacheDir,
		RepositoryConfig: repoConfig,
	})
	pp.(*pkgProxy).retryBaseDelay = 0
	return pp, cacheDir
}

// newTestApp creates an Echo app with the standard middleware chain used in tests.
func newTestApp(pp PkgProxy) *echo.Echo {
	app := NewEcho()
	app.Use(middleware.RequestID())
	app.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			err := next(c)
			if err != nil {
				app.HTTPErrorHandler(c, err)
			}
			return nil
		}
	})
	app.Use(middleware.Recover())
	app.Use(pp.Cache)
	app.Use(pp.ForwardProxy)
	return app
}

// --- Helper function tests ---

func TestGetRepoFromURI(t *testing.T) {
	tests := []struct {
		uri  string
		want string
	}{
		{"/testrepo/some/path/file.rpm", "testrepo"},
		{"/testrepo/", "testrepo"},
		{"/testrepo", "testrepo"},
		{"/", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			assert.Equal(t, tt.want, getRepoFromURI(tt.uri))
		})
	}
}

func TestIsRepositoryRequest(t *testing.T) {
	pp, _ := newTestProxy(t, []string{"http://example.com/"})
	proxy := pp.(*pkgProxy)

	tests := []struct {
		uri  string
		want bool
	}{
		{"/testrepo/some/file.rpm", true},
		{"/testrepo/", true},
		{"/unknownrepo/file.rpm", false},
		{"/", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			assert.Equal(t, tt.want, proxy.isRepositoryRequest(tt.uri))
		})
	}
}

func TestFilterHeaders(t *testing.T) {
	src := http.Header{
		"Accept":        {"text/html"},
		"User-Agent":    {"test-agent"},
		"X-Custom-Foo":  {"should-be-stripped"},
		"Authorization": {"Bearer token"},
	}
	allowed := []string{"Accept", "User-Agent", "Authorization"}

	result := filterHeaders(src, allowed)

	assert.Equal(t, "text/html", result.Get("Accept"))
	assert.Equal(t, "test-agent", result.Get("User-Agent"))
	assert.Equal(t, "Bearer token", result.Get("Authorization"))
	assert.Empty(t, result.Get("X-Custom-Foo"))
	assert.Len(t, result, 3)
}

func TestFilterHeadersEmpty(t *testing.T) {
	result := filterHeaders(http.Header{}, []string{"Accept"})
	assert.Empty(t, result)

	result = filterHeaders(http.Header{"Accept": {"text/html"}}, []string{})
	assert.Empty(t, result)
}

// --- New() constructor tests ---

func TestNewDefaultTransport(t *testing.T) {
	pp, _ := newTestProxy(t, []string{"http://example.com/"})
	proxy := pp.(*pkgProxy)
	assert.Equal(t, http.DefaultTransport, proxy.transport)
}

func TestNewCustomTransport(t *testing.T) {
	customTransport := &http.Transport{}
	cacheDir := t.TempDir()
	pp := New(&PkgProxyConfig{
		CacheBasePath: cacheDir,
		RepositoryConfig: &RepoConfig{
			Repositories: map[string]Repository{
				"testrepo": {CacheSuffixes: []string{".rpm"}, Mirrors: []string{"http://example.com/"}},
			},
		},
		Transport: customTransport,
	})
	proxy := pp.(*pkgProxy)
	assert.Same(t, customTransport, proxy.transport)
}

func TestNewParsesUpstreams(t *testing.T) {
	cacheDir := t.TempDir()
	pp := New(&PkgProxyConfig{
		CacheBasePath: cacheDir,
		RepositoryConfig: &RepoConfig{
			Repositories: map[string]Repository{
				"repo1": {CacheSuffixes: []string{".rpm"}, Mirrors: []string{"http://a.com/", "http://b.com/"}},
				"repo2": {CacheSuffixes: []string{".deb"}, Mirrors: []string{"http://c.com/"}},
			},
		},
	})
	proxy := pp.(*pkgProxy)

	assert.Len(t, proxy.upstreams, 2)
	assert.Len(t, proxy.upstreams["repo1"].mirrors, 2)
	assert.Len(t, proxy.upstreams["repo2"].mirrors, 1)
	assert.Equal(t, "a.com", proxy.upstreams["repo1"].mirrors[0].Host)
}

// --- Cache middleware tests ---

func TestCacheMethodNotAllowed(t *testing.T) {
	for _, method := range []string{"POST", "PUT", "PATCH"} {
		t.Run(method, func(t *testing.T) {
			pp, _ := newTestProxy(t, []string{"http://example.com/"})
			app := newTestApp(pp)

			req := httptest.NewRequest(method, "/testrepo/some/package.rpm", nil)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		})
	}
}

func TestCacheServeFromCache(t *testing.T) {
	pp, cacheDir := newTestProxy(t, []string{"http://example.com/"})

	// Pre-populate cache file
	cachedPath := filepath.Join(cacheDir, "testrepo", "some", "path", "package.rpm")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachedPath), 0o750))
	require.NoError(t, os.WriteFile(cachedPath, []byte("cached-content"), 0o644))

	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/some/path/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "cached-content", rec.Body.String())
}

func TestCacheMissAndSave(t *testing.T) {
	upstreamBody := "fresh-upstream-content"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, upstreamBody)
	}))
	defer upstream.Close()

	pp, cacheDir := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/some/path/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, upstreamBody, rec.Body.String())

	// Verify file was cached to disk
	cachedPath := filepath.Join(cacheDir, "testrepo", "some", "path", "package.rpm")
	data, err := os.ReadFile(cachedPath)
	require.NoError(t, err)
	assert.Equal(t, upstreamBody, string(data))
}

func TestCacheDeleteExisting(t *testing.T) {
	pp, cacheDir := newTestProxy(t, []string{"http://example.com/"})

	// Pre-populate cache file
	cachedPath := filepath.Join(cacheDir, "testrepo", "some", "package.rpm")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachedPath), 0o750))
	require.NoError(t, os.WriteFile(cachedPath, []byte("cached"), 0o644))

	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodDelete, "/testrepo/some/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "Success", body["message"])

	// Verify file was removed
	_, err := os.Stat(cachedPath)
	assert.True(t, os.IsNotExist(err))
}

func TestCacheDeleteNonExistent(t *testing.T) {
	pp, _ := newTestProxy(t, []string{"http://example.com/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodDelete, "/testrepo/some/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCacheHeadFromCache(t *testing.T) {
	pp, cacheDir := newTestProxy(t, []string{"http://example.com/"})

	cachedPath := filepath.Join(cacheDir, "testrepo", "some", "package.rpm")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachedPath), 0o750))
	require.NoError(t, os.WriteFile(cachedPath, []byte("cached-content"), 0o644))

	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodHead, "/testrepo/some/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	// HEAD responses should have no body
	assert.Empty(t, rec.Body.String())
}

func TestCacheNonCacheCandidate(t *testing.T) {
	// .xml is not in the configured suffixes (.rpm only)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "xml-content")
	}))
	defer upstream.Close()

	pp, cacheDir := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/repodata/repomd.xml", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "xml-content", rec.Body.String())

	// Verify file was NOT cached
	_, err := os.Stat(filepath.Join(cacheDir, "testrepo", "repodata", "repomd.xml"))
	assert.True(t, os.IsNotExist(err))
}

func TestCacheNonRepoRequest(t *testing.T) {
	pp, _ := newTestProxy(t, []string{"http://example.com/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/notarepo/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	// Non-repo requests pass through to 404 (no route registered)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// --- ForwardProxy middleware tests ---

func TestForwardProxySuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "upstream-body")
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "upstream-body", rec.Body.String())
	assert.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
}

func TestForwardProxyMirrorFailover(t *testing.T) {
	// First mirror returns 500
	mirror1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer mirror1.Close()

	// Second mirror returns 200
	mirror2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "mirror2-body")
	}))
	defer mirror2.Close()

	pp, _ := newTestProxy(t, []string{mirror1.URL + "/", mirror2.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "mirror2-body", rec.Body.String())
}

func TestForwardProxyAllMirrorsFail(t *testing.T) {
	// Single mirror returns 500 — proxy forwards the last status to client
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "error")
	}))
	defer mirror.Close()

	pp, _ := newTestProxy(t, []string{mirror.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	// When upstream returns a non-200 status but no transport error,
	// the last response status is forwarded to the client
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestForwardProxyConnectionFail(t *testing.T) {
	// Bind to a free port then immediately close it so nothing is listening.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	l.Close()

	pp, _ := newTestProxy(t, []string{"http://" + addr + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
}

func TestForwardProxyNoMirrors(t *testing.T) {
	// A repo with no mirrors should return 502 Bad Gateway instead of panicking
	pp, _ := newTestProxy(t, []string{})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
}

func TestForwardProxyRedirect(t *testing.T) {
	// Final destination returns 200
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "redirected-body")
	}))
	defer destination.Close()

	// First mirror returns 302 redirect to destination
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", destination.URL+r.URL.Path)
		w.WriteHeader(http.StatusFound)
	}))
	defer mirror.Close()

	pp, _ := newTestProxy(t, []string{mirror.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "redirected-body", rec.Body.String())
}

func TestForwardProxyRequestHeaderFiltering(t *testing.T) {
	var receivedHeaders http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("X-Custom-Header", "should-be-stripped")
	req.Header.Set("X-Forwarded-For", "should-be-stripped")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "test-agent", receivedHeaders.Get("User-Agent"))
	assert.Equal(t, "application/octet-stream", receivedHeaders.Get("Accept"))
	assert.Empty(t, receivedHeaders.Get("X-Custom-Header"))
	assert.Empty(t, receivedHeaders.Get("X-Forwarded-For"))
}

func TestForwardProxyResponseHeaderFiltering(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Etag", `"abc123"`)
		w.Header().Set("X-Custom-Response", "should-be-stripped")
		w.Header().Set("X-Powered-By", "should-be-stripped")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "body")
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	assert.Equal(t, `"abc123"`, rec.Header().Get("Etag"))
	assert.Empty(t, rec.Header().Get("X-Custom-Response"))
	assert.Empty(t, rec.Header().Get("X-Powered-By"))
}

func TestForwardProxyMethodNotAllowed(t *testing.T) {
	for _, method := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		t.Run(method, func(t *testing.T) {
			pp, _ := newTestProxy(t, []string{"http://example.com/"})
			// Use only ForwardProxy middleware (skip Cache which handles DELETE differently)
			app := NewEcho()
			app.Use(middleware.RequestID())
			app.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
				return func(c *echo.Context) error {
					err := next(c)
					if err != nil {
						app.HTTPErrorHandler(c, err)
					}
					return nil
				}
			})
			app.Use(pp.ForwardProxy)

			req := httptest.NewRequest(method, "/testrepo/some/file.rpm", nil)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		})
	}
}

func TestForwardProxyRejectsRequestBody(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	tests := []struct {
		name    string
		method  string
		body    io.Reader
		chunked bool
	}{
		{name: "GET with Content-Length", method: http.MethodGet, body: strings.NewReader("payload")},
		{name: "HEAD with Content-Length", method: http.MethodHead, body: strings.NewReader("payload")},
		{name: "GET chunked", method: http.MethodGet, body: strings.NewReader("payload"), chunked: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
			app := newTestApp(pp)

			req := httptest.NewRequest(tt.method, "/testrepo/path/repomd.xml", tt.body)
			if tt.chunked {
				req.ContentLength = -1
			}
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
	assert.Equal(t, int32(0), upstreamHits.Load(), "requests with a body must not reach upstream")
}

func TestForwardProxyAllowsEmptyChunkedBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/repomd.xml", strings.NewReader(""))
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "ok", rec.Body.String())
}

func TestCacheHitRejectsRequestBody(t *testing.T) {
	pp, cacheDir := newTestProxy(t, []string{"http://example.com/"})

	cachedPath := filepath.Join(cacheDir, "testrepo", "some", "path", "package.rpm")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachedPath), 0o750))
	require.NoError(t, os.WriteFile(cachedPath, []byte("cached-content"), 0o644))

	app := newTestApp(pp)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/testrepo/some/path/package.rpm", strings.NewReader("payload"))
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.NotContains(t, rec.Body.String(), "cached-content")
		})
	}
}

// errReader fails every read with a non-EOF error.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestForwardProxyRejectsUnreadableBody(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/repomd.xml", errReader{})
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "connection reset")
	assert.Equal(t, int32(0), upstreamHits.Load(), "unreadable requests must not reach upstream")
}

func TestForwardProxyWithoutCacheRejectsRequestBody(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := NewEcho()
	app.Use(pp.ForwardProxy)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/repomd.xml", strings.NewReader("payload"))
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, int32(0), upstreamHits.Load(), "requests with a body must not reach upstream")
}

func TestForwardProxyNonRepoPassthrough(t *testing.T) {
	pp, _ := newTestProxy(t, []string{"http://example.com/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/notarepo/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	// Non-repo request should pass through to 404 (no route registered)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestForwardProxyUpstreamPath(t *testing.T) {
	// Verify that the upstream request path is correctly constructed:
	// repo prefix is stripped and mirror base path is prepended
	var receivedPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	// Mirror with a base path
	cacheDir := t.TempDir()
	pp := New(&PkgProxyConfig{
		CacheBasePath: cacheDir,
		RepositoryConfig: &RepoConfig{
			Repositories: map[string]Repository{
				"testrepo": {
					CacheSuffixes: []string{".rpm"},
					Mirrors:       []string{upstream.URL + "/basepath/"},
				},
			},
		},
	})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/sub/dir/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "/basepath/sub/dir/file.rpm", receivedPath)
}

func TestForwardProxyQueryStringPreserved(t *testing.T) {
	var receivedRawQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRawQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/repodata/repomd.xml?age=300&arch=x86_64", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "age=300&arch=x86_64", receivedRawQuery)
}

// --- Streaming cache-write tests ---

func TestCacheMissNon200Cleanup(t *testing.T) {
	// Upstream returns 404 — no file should be cached
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "not found")
	}))
	defer upstream.Close()

	pp, cacheDir := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)

	// No temp files or cached files should exist
	cachedPath := filepath.Join(cacheDir, "testrepo", "path", "package.rpm")
	_, err := os.Stat(cachedPath)
	assert.True(t, os.IsNotExist(err))
}

func TestCacheConnectionErrorNoTempFile(t *testing.T) {
	// Bind to a free port then close it — connection will fail
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	l.Close()

	pp, cacheDir := newTestProxy(t, []string{"http://" + addr + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadGateway, rec.Code)

	// No temp files should be created
	entries, err := os.ReadDir(filepath.Join(cacheDir, "testrepo", "path"))
	if err != nil {
		assert.True(t, os.IsNotExist(err), "unexpected ReadDir error: %v", err)
	} else {
		assert.Empty(t, entries)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCacheContentLengthMismatchRejectsCommit(t *testing.T) {
	// The default transport reports a short body as a read error. Use a custom
	// one whose body ends cleanly to reach the check in Cache.
	pp, cacheDir := newTestProxy(t, []string{"http://upstream.invalid/"})
	pp.(*pkgProxy).transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Length": {"100"}},
			Body:       io.NopCloser(strings.NewReader("short")),
		}, nil
	})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, cachedFiles(t, cacheDir))
}

func TestCacheMissingContentLengthSkipsValidation(t *testing.T) {
	// Upstream sends no Content-Length — should still cache
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Transfer-Encoding", "chunked")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "chunked-data")
	}))
	defer upstream.Close()

	pp, cacheDir := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	// File should be cached since there's no Content-Length to validate
	cachedPath := filepath.Join(cacheDir, "testrepo", "path", "package.rpm")
	data, err := os.ReadFile(cachedPath)
	require.NoError(t, err)
	assert.Equal(t, "chunked-data", string(data))
}

func TestCacheDiskWriteErrorDoesNotAffectClient(t *testing.T) {
	upstreamBody := "upstream-content-for-client"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, upstreamBody)
	}))
	defer upstream.Close()

	// Use a read-only cache dir to trigger disk write failure
	cacheDir := t.TempDir()
	repoConfig := &RepoConfig{
		Repositories: map[string]Repository{
			"testrepo": {
				CacheSuffixes: []string{".rpm"},
				Mirrors:       []string{upstream.URL + "/"},
			},
		},
	}
	pp := New(&PkgProxyConfig{
		CacheBasePath:    filepath.Join(cacheDir, "readonly"),
		RepositoryConfig: repoConfig,
	})
	// Make the cache base path read-only
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "readonly"), 0o555))

	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/package.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	// Client should still receive the response despite cache write failure
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, upstreamBody, rec.Body.String())

	// Restore permissions for cleanup
	os.Chmod(filepath.Join(cacheDir, "readonly"), 0o755)
}

// --- httpbin.org tests (gated by environment variable) ---

func TestForwardProxyWithHttpbin(t *testing.T) {
	if os.Getenv("PKGPROXY_HTTPBIN_TESTS") == "" {
		t.Skip("Set PKGPROXY_HTTPBIN_TESTS=1 to run httpbin.org tests")
	}

	// Use httpbin.org to verify the proxy can reach real HTTP servers.
	// httpbin.org/anything/<path> returns 200 with request details in JSON.
	cacheDir := t.TempDir()
	pp := New(&PkgProxyConfig{
		CacheBasePath: cacheDir,
		RepositoryConfig: &RepoConfig{
			Repositories: map[string]Repository{
				"testrepo": {
					CacheSuffixes: []string{".rpm"},
					Mirrors:       []string{"https://httpbin.org/anything/"},
				},
			},
		},
	})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/some/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	t.Logf("Status: %d, Body: %s", rec.Code, rec.Body.String())
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "/anything/some/path/file.rpm")
}

// --- Second GET from cache test ---

func TestCacheSecondRequestServedFromCache(t *testing.T) {
	requestCount := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "upstream-body")
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	// First request: cache miss, fetches from upstream
	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "upstream-body", rec.Body.String())
	assert.Equal(t, 1, requestCount)

	// Second request: should be served from cache, no upstream hit
	req2 := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec2 := httptest.NewRecorder()
	app.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusOK, rec2.Code)
	assert.Equal(t, "upstream-body", rec2.Body.String())
	assert.Equal(t, 1, requestCount, "expected no additional upstream request")
}

// --- HEAD for non-cached file ---

func TestForwardProxyHead(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodHead, r.Method)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	pp, _ := newTestProxy(t, []string{upstream.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodHead, "/testrepo/repodata/repomd.xml", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Body.String())
}

func TestForwardProxyMultipleRedirectStatusCodes(t *testing.T) {
	for _, code := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprintf("redirect_%d", code), func(t *testing.T) {
			destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, "final")
			}))
			defer destination.Close()

			mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", destination.URL+r.URL.Path)
				w.WriteHeader(code)
			}))
			defer mirror.Close()

			pp, _ := newTestProxy(t, []string{mirror.URL + "/"})
			app := newTestApp(pp)

			req := httptest.NewRequest(http.MethodGet, "/testrepo/file.rpm", nil)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "final", rec.Body.String())
		})
	}
}

// --- Retry tests ---

func TestForwardProxyRetryAfterRedirect5xx(t *testing.T) {
	// Simulates a redirector (like download.fedoraproject.org) that redirects to
	// a broken mirror on the first attempt, then a working mirror on retry.
	attempt := 0
	goodMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "good-mirror-body")
	}))
	defer goodMirror.Close()

	badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer badMirror.Close()

	// Redirector alternates between bad and good mirror
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt++
		if attempt == 1 {
			w.Header().Set("Location", badMirror.URL+r.URL.Path)
		} else {
			w.Header().Set("Location", goodMirror.URL+r.URL.Path)
		}
		w.WriteHeader(http.StatusFound)
	}))
	defer redirector.Close()

	pp, _ := newTestProxyWithRetries(t, []string{redirector.URL + "/"}, 3)
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "good-mirror-body", rec.Body.String())
	assert.Equal(t, 2, attempt, "expected 2 attempts to the redirector")
}

func TestForwardProxyRetryExhausted(t *testing.T) {
	// All retry attempts return 503 — should return the 503 to the client
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, "unavailable")
	}))
	defer mirror.Close()

	pp, _ := newTestProxyWithRetries(t, []string{mirror.URL + "/"}, 2)
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestForwardProxyNoRetryOn404(t *testing.T) {
	// 404 should not trigger a retry
	requestCount := 0
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mirror.Close()

	pp, _ := newTestProxyWithRetries(t, []string{mirror.URL + "/"}, 3)
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, 1, requestCount, "expected no retries for 404")
}

func TestForwardProxyDefaultRetriesIsOne(t *testing.T) {
	// With default retries (0 in config = 1 attempt), 503 should not be retried
	requestCount := 0
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer mirror.Close()

	pp, _ := newTestProxy(t, []string{mirror.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, 1, requestCount, "expected only 1 attempt with default retries")
}

// --- Multi-hop redirect tests ---

// newRedirectServer returns a server that always redirects to target+path.
// It increments hits for every request received.
func newRedirectServer(hits *atomic.Int32, target func(r *http.Request) string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Location", target(r))
		w.WriteHeader(http.StatusFound)
	}))
}

func TestForwardProxyMultiHopRedirect(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, "multi-hop-body")
	}))
	defer destination.Close()

	var hits atomic.Int32
	hopB := newRedirectServer(&hits, func(r *http.Request) string { return destination.URL + r.URL.Path })
	defer hopB.Close()
	hopA := newRedirectServer(&hits, func(r *http.Request) string { return hopB.URL + r.URL.Path })
	defer hopA.Close()

	pp, cacheDir := newTestProxy(t, []string{hopA.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "multi-hop-body", rec.Body.String())
	assert.EqualValues(t, 2, hits.Load())

	data, err := os.ReadFile(filepath.Join(cacheDir, "testrepo", "path", "file.rpm"))
	require.NoError(t, err)
	assert.Equal(t, "multi-hop-body", string(data))
}

func TestForwardProxyRedirectLoop(t *testing.T) {
	var hits atomic.Int32
	var loop *httptest.Server
	loop = newRedirectServer(&hits, func(r *http.Request) string { return loop.URL + r.URL.Path })
	defer loop.Close()

	pp, _ := newTestProxy(t, []string{loop.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))
	assert.EqualValues(t, maxRedirects+1, hits.Load(), "initial request plus maxRedirects hops")
}

func TestForwardProxyRedirectExactlyMaxHops(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if int(hits.Add(1)) <= maxRedirects {
			w.Header().Set("Location", "http://"+r.Host+r.URL.Path)
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, "final-body")
	}))
	defer srv.Close()

	pp, _ := newTestProxy(t, []string{srv.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "final-body", rec.Body.String())
}

func TestForwardProxyRedirectLimitFallsBackToNextMirror(t *testing.T) {
	var hits atomic.Int32
	var loop *httptest.Server
	loop = newRedirectServer(&hits, func(r *http.Request) string { return loop.URL + r.URL.Path })
	defer loop.Close()

	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, "second-mirror-body")
	}))
	defer good.Close()

	pp, _ := newTestProxy(t, []string{loop.URL + "/", good.URL + "/"})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "second-mirror-body", rec.Body.String())
}

func TestForwardProxyRedirectHTTPSDowngradeRejected(t *testing.T) {
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		fmt.Fprint(w, "plain-body")
	}))
	defer plain.Close()

	var tlsHits atomic.Int32
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsHits.Add(1)
		w.Header().Set("Location", plain.URL+r.URL.Path)
		w.WriteHeader(http.StatusFound)
	}))
	defer secure.Close()

	pp := New(&PkgProxyConfig{
		CacheBasePath: t.TempDir(),
		RepositoryConfig: &RepoConfig{
			Repositories: map[string]Repository{
				"testrepo": {CacheSuffixes: []string{".rpm"}, Mirrors: []string{secure.URL + "/"}},
			},
		},
		Transport: secure.Client().Transport,
	})
	app := newTestApp(pp)

	req := httptest.NewRequest(http.MethodGet, "/testrepo/path/file.rpm", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.EqualValues(t, 1, tlsHits.Load())
	assert.EqualValues(t, 0, plainHits.Load(), "downgrade target must never be requested")
}

// --- Upstream body failure tests ---

// newProxyServer serves the test app over TCP, so aborted responses reach a real client.
func newProxyServer(t *testing.T, upstreamURL string) (*httptest.Server, string) {
	t.Helper()
	pp, cacheDir := newTestProxy(t, []string{upstreamURL + "/"})
	proxy := httptest.NewServer(newTestApp(pp))
	t.Cleanup(proxy.Close)
	return proxy, cacheDir
}

// fetch requests url without an implicit Accept-Encoding header and returns
// the response with its body, or the error of the request or the body read.
func fetch(t *testing.T, method, url string) (*http.Response, string, error) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
	req, err := http.NewRequest(method, url, nil)
	require.NoError(t, err)
	rsp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer rsp.Body.Close()
	body, err := io.ReadAll(rsp.Body)
	return rsp, string(body), err
}

// cachedFiles returns all files below cacheDir, including temp files.
func cachedFiles(t *testing.T, cacheDir string) []string {
	t.Helper()
	var files []string
	require.NoError(t, filepath.WalkDir(cacheDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	}))
	return files
}

func TestTruncatedUpstreamBodyAbortsClient(t *testing.T) {
	tests := []struct {
		name          string
		path          string
		contentLength string
		gzip          bool
	}{
		{name: "cacheable without Content-Length", path: "/testrepo/package.rpm"},
		{name: "non-cacheable without Content-Length", path: "/testrepo/repomd.xml"},
		{name: "cacheable with Content-Length", path: "/testrepo/package.rpm", contentLength: "100"},
		{name: "cacheable gzip-encoded", path: "/testrepo/package.rpm", contentLength: "100", gzip: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.contentLength != "" {
					w.Header().Set("Content-Length", tt.contentLength)
				}
				if tt.gzip {
					assert.Equal(t, "gzip", r.Header.Get("Accept-Encoding"))
					w.Header().Set("Content-Encoding", "gzip")
					gz := gzip.NewWriter(w)
					_, _ = gz.Write([]byte("partial"))
					_ = gz.Flush()
				} else {
					_, _ = io.WriteString(w, "partial")
				}
				_ = http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler)
			}))
			defer upstream.Close()
			proxy, cacheDir := newProxyServer(t, upstream.URL)

			_, _, err := fetch(t, http.MethodGet, proxy.URL+tt.path)
			assert.Error(t, err)
			proxy.Close() // wait for the handler to finish
			assert.Empty(t, cachedFiles(t, cacheDir))
		})
	}
}

func TestUpstreamBodyFailureBeforeFirstByteReturns502(t *testing.T) {
	for _, contentLength := range []string{"", "100"} {
		t.Run("Content-Length "+contentLength, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Etag", `"upstream"`)
				if contentLength != "" {
					w.Header().Set("Content-Length", contentLength)
				}
				w.WriteHeader(http.StatusOK)
				_ = http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler)
			}))
			defer upstream.Close()
			proxy, cacheDir := newProxyServer(t, upstream.URL)

			rsp, body, err := fetch(t, http.MethodGet, proxy.URL+"/testrepo/package.rpm")
			require.NoError(t, err)
			assert.Equal(t, http.StatusBadGateway, rsp.StatusCode)
			assert.Contains(t, body, "upstream")
			assert.Empty(t, rsp.Header.Get("Etag"))
			proxy.Close()
			assert.Empty(t, cachedFiles(t, cacheDir))
		})
	}
}

func TestEmptyUpstreamBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	proxy, _ := newProxyServer(t, upstream.URL)

	rsp, body, err := fetch(t, http.MethodGet, proxy.URL+"/testrepo/package.rpm")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rsp.StatusCode)
	assert.Empty(t, body)
}

func TestHeadKeepsContentLength(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
	}))
	defer upstream.Close()
	proxy, _ := newProxyServer(t, upstream.URL)

	rsp, _, err := fetch(t, http.MethodHead, proxy.URL+"/testrepo/package.rpm")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rsp.StatusCode)
	assert.Equal(t, "100", rsp.Header.Get("Content-Length"))
}

func TestClientDisconnectIsNotAnUpstreamFailure(t *testing.T) {
	// Large enough that the proxy cannot buffer it and notices the disconnect
	rest := strings.Repeat("x", 16<<20)

	for _, tt := range []struct {
		name   string
		file   string
		cached bool
	}{
		{name: "cacheable", file: "package.rpm", cached: true},
		{name: "non-cacheable", file: "repomd.xml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			defaultLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(defaultLogger)

			requested := make(chan struct{})
			disconnected := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(requested)
				_, _ = io.WriteString(w, "start")
				_ = http.NewResponseController(w).Flush()
				<-disconnected
				_, _ = io.WriteString(w, rest)
			}))
			defer upstream.Close()
			proxy, cacheDir := newProxyServer(t, upstream.URL)

			// A raw connection, because the proxy buffers "start" and would not
			// send response headers to an http.Client before more data arrives.
			conn, err := net.Dial("tcp", proxy.Listener.Addr().String())
			require.NoError(t, err)
			_, err = fmt.Fprintf(conn, "GET /testrepo/%s HTTP/1.1\r\nHost: proxy\r\n\r\n", tt.file)
			require.NoError(t, err)
			<-requested
			require.NoError(t, conn.Close())
			close(disconnected)

			proxy.Close() // wait for the handler to finish
			assert.Contains(t, logs.String(), "upstream response")
			assert.NotContains(t, logs.String(), "upstream response body failed")
			if tt.cached {
				data, err := os.ReadFile(filepath.Join(cacheDir, "testrepo", tt.file))
				require.NoError(t, err)
				assert.True(t, "start"+rest == string(data), "cached file is incomplete")
			} else {
				assert.Empty(t, cachedFiles(t, cacheDir))
			}
		})
	}
}

func TestDownloadAfterTruncatedOne(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "partial")
		_ = http.NewResponseController(w).Flush()
		if requests.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, " and complete")
	}))
	defer upstream.Close()
	proxy, cacheDir := newProxyServer(t, upstream.URL)

	_, _, err := fetch(t, http.MethodGet, proxy.URL+"/testrepo/package.rpm")
	require.Error(t, err)

	rsp, body, err := fetch(t, http.MethodGet, proxy.URL+"/testrepo/package.rpm")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rsp.StatusCode)
	assert.Equal(t, "partial and complete", body)

	proxy.Close()
	data, err := os.ReadFile(filepath.Join(cacheDir, "testrepo", "package.rpm"))
	require.NoError(t, err)
	assert.Equal(t, "partial and complete", string(data))
}
