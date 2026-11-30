// cors_proxy_test.go tests the CORS proxy.
package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newProxyPair starts an upstream with the given handler and a test-server
// in front of it. It returns the proxy URL prefix for that upstream.
func newProxyPair(t *testing.T, upstream http.HandlerFunc) (proxyBase string, srv *server) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	srv = newServer(t.TempDir(), false, newReloadHub(), true, true)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts.URL + corsProxyPrefix + up.URL, srv
}

func TestCORSProxyForwardsRequest(t *testing.T) {
	var got *http.Request
	var gotBody string
	base, _ := newProxyPair(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Access-Control-Allow-Origin", "https://only.example")
		w.Header().Set("Cache-Control", "max-age=3600")
		w.Header().Set("Set-Cookie", "sid=1")
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "upstream body")
	})

	req, err := http.NewRequest(http.MethodPost, base+"/api/v1?a=1&b=%2F", strings.NewReader("payload"))
	require.NoError(t, err)
	req.Header.Set("Origin", "http://127.0.0.1:1234")
	req.Header.Set("Referer", "http://127.0.0.1:1234/")
	req.Header.Set("Cookie", "dev=1")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Authorization", "Bearer x")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, "upstream body", string(body))
	assert.Equal(t, "yes", resp.Header.Get("X-Upstream"))
	assert.Equal(t, []string{"*"}, resp.Header.Values("Access-Control-Allow-Origin"))
	assert.Equal(t, "*", resp.Header.Get("Access-Control-Expose-Headers"))
	assert.Equal(t, []string{"no-store, must-revalidate"}, resp.Header.Values("Cache-Control"))
	assert.Empty(t, resp.Header.Values("Set-Cookie"))

	require.NotNil(t, got)
	assert.Equal(t, http.MethodPost, got.Method)
	assert.Equal(t, "/api/v1", got.URL.Path)
	assert.Equal(t, "a=1&b=%2F", got.URL.RawQuery)
	assert.Equal(t, "payload", gotBody)
	assert.Equal(t, "Bearer x", got.Header.Get("Authorization"))
	for _, h := range []string{"Origin", "Referer", "Cookie", "Sec-Fetch-Mode", "X-Forwarded-For"} {
		assert.Empty(t, got.Header.Get(h), h)
	}
}

func TestCORSProxyKeepsRedirectInsideProxy(t *testing.T) {
	base, _ := newProxyPair(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new?x=1", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "landed "+r.URL.RequestURI())
	})

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(base + "/old")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	upstream := base[strings.Index(base, corsProxyPrefix)+len(corsProxyPrefix):]
	assert.Equal(t, corsProxyPrefix+upstream+"/new?x=1", resp.Header.Get("Location"))

	resp, err = http.Get(base + "/old")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, "landed /new?x=1", string(body))
}

func TestCORSProxyPreflightNamesRequestedHeaders(t *testing.T) {
	called := false
	base, _ := newProxyPair(t, func(http.ResponseWriter, *http.Request) { called = true })

	req, err := http.NewRequest(http.MethodOptions, base+"/api", nil)
	require.NoError(t, err)
	req.Header.Set("Access-Control-Request-Method", "PUT")
	req.Header.Set("Access-Control-Request-Headers", "authorization, x-custom")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Equal(t, "authorization, x-custom", resp.Header.Get("Access-Control-Allow-Headers"))
	assert.Equal(t, "*", resp.Header.Get("Access-Control-Allow-Origin"))
	assert.False(t, called, "the proxy must answer a preflight itself")
}

func TestCORSProxyRejectsBadTarget(t *testing.T) {
	ts := httptest.NewServer(newServer(t.TempDir(), false, newReloadHub(), true, true))
	defer ts.Close()
	for _, target := range []string{"", "example.com/x", "ftp://example.com/x", "https://"} {
		resp, err := http.Get(ts.URL + corsProxyPrefix + target)
		require.NoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, target)
		assert.Contains(t, string(body), "bad target URL", target)
	}
}

func TestCORSProxyAcceptsCollapsedSchemeSlash(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, corsProxyPrefix+"https:/example.com/a?b=c", nil)
	target, err := corsProxyTarget(req)
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/a?b=c", target.String())
}

func TestCORSProxyUnreachableUpstreamIsBadGateway(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	dead := up.URL
	up.Close()
	ts := httptest.NewServer(newServer(t.TempDir(), false, newReloadHub(), true, true))
	defer ts.Close()

	resp, err := http.Get(ts.URL + corsProxyPrefix + dead + "/x")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Contains(t, string(body), "cors proxy:")
	assert.Equal(t, "*", resp.Header.Get("Access-Control-Allow-Origin"))
}

func TestCORSProxyDisabled(t *testing.T) {
	called := false
	base, srv := newProxyPair(t, func(http.ResponseWriter, *http.Request) { called = true })
	srv.corsProxyEnabled = false

	resp, err := http.Get(base + "/x")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.False(t, called)
}
