// cors_proxy.go holds the CORS proxy at /__proxy/<url>.
package main

import (
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// corsProxyPrefix is the route of the CORS proxy.
const corsProxyPrefix = "/__proxy/"

// corsProxyTransport is shared so upstream connections are reused.
var corsProxyTransport = http.DefaultTransport.(*http.Transport).Clone()

// corsProxyTarget reads the upstream URL from the raw request URI. It uses
// the raw form so the query string and the escapes of the target stay intact.
func corsProxyTarget(r *http.Request) (*url.URL, error) {
	raw := strings.TrimPrefix(r.URL.RequestURI(), corsProxyPrefix)
	// Some clients collapse the "//" after the scheme into one slash.
	for _, scheme := range []string{"http", "https"} {
		if rest, ok := strings.CutPrefix(raw, scheme+":/"); ok && !strings.HasPrefix(rest, "/") {
			raw = scheme + "://" + rest
		}
	}
	target, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("bad target URL %q: %w", raw, err)
	}
	if (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return nil, fmt.Errorf("bad target URL %q: want %shttps://host/path", raw, corsProxyPrefix)
	}
	return target, nil
}

// serveCORSProxy forwards the request to the URL named after corsProxyPrefix.
// The caller already set the permissive CORS headers on w.
func (s *server) serveCORSProxy(w http.ResponseWriter, r *http.Request) {
	target, err := corsProxyTarget(r)
	if err != nil {
		http.Error(w, "cors proxy: "+err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Access-Control-Expose-Headers", "*")

	proxy := &httputil.ReverseProxy{
		Transport: corsProxyTransport,
		// Flush each write at once, so streamed responses (SSE) arrive live.
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = target
			pr.Out.Host = target.Host
			// The upstream must see a plain request, not a cross-origin one.
			// The cookies belong to the dev site, not to the upstream.
			for k := range pr.Out.Header {
				if k == "Origin" || k == "Referer" || k == "Cookie" || strings.HasPrefix(k, "Sec-Fetch-") {
					pr.Out.Header.Del(k)
				}
			}
		},
		ModifyResponse: func(res *http.Response) error {
			// Our headers win. The upstream copies would become duplicates.
			for k := range w.Header() {
				res.Header.Del(k)
			}
			for k := range res.Header {
				if strings.HasPrefix(k, "Access-Control-") {
					res.Header.Del(k)
				}
			}
			// The browser would store an upstream cookie for the dev site.
			res.Header.Del("Set-Cookie")
			// Keep a redirect inside the proxy, or the browser leaves it.
			if loc := res.Header.Get("Location"); loc != "" {
				if next, err := target.Parse(loc); err == nil {
					res.Header.Set("Location", corsProxyPrefix+next.String())
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("cors proxy: %s: %v", target, err)
			http.Error(w, "cors proxy: "+err.Error(), http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}
