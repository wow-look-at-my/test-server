// server.go holds server.

package main

import (
	"io"
	"log"
	"net/http"
	"strings"
)

// server is the top-level HTTP handler: it sets cross-origin-isolation.
type server struct {
	root              string
	followSymlinks    bool
	livereloadEnabled bool
	transpileEnabled  bool
	corsProxyEnabled  bool
	hub               *reloadHub
	fs                http.FileSystem
	fileServer        http.Handler
}

func newServer(root string, followSymlinks bool, hub *reloadHub, livereloadEnabled, transpileEnabled bool) *server {
	var fs http.FileSystem = http.Dir(root)
	if !followSymlinks {
		fs = &safeFS{root: root, inner: http.Dir(root)}
	}
	return &server{
		root:              root,
		followSymlinks:    followSymlinks,
		livereloadEnabled: livereloadEnabled,
		transpileEnabled:  transpileEnabled,
		corsProxyEnabled:  true,
		hub:               hub,
		fs:                fs,
		fileServer:        http.FileServer(fs),
	}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setCommonHeaders(w)

	if r.Method == http.MethodOptions {
		// "*" does not cover Authorization, so name the requested headers.
		if h := r.Header.Get("Access-Control-Request-Headers"); h != "" {
			w.Header().Set("Access-Control-Allow-Headers", h)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if s.corsProxyEnabled && strings.HasPrefix(r.URL.Path, corsProxyPrefix) {
		s.serveCORSProxy(w, r)
		return
	}

	if s.livereloadEnabled {
		switch r.URL.Path {
		case livereloadPath:
			s.handleLivereload(w, r)
			return
		case livereloadJSPath:
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = io.WriteString(w, livereloadClientJS)
			return
		}
	}

	// Transpile TypeScript sources to JavaScript on the fly. serveTranspiledTS
	// returns true if it handled the request (the URL names an existing.
	if s.transpileEnabled && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if s.serveTranspiledTS(w, r) {
			return
		}
	}

	if s.livereloadEnabled {
		// Wrap the ResponseWriter so HTML responses get the livereload script tag injected before </body>.
		iw := &htmlInjectingWriter{ResponseWriter: w}
		s.fileServer.ServeHTTP(iw, r)
		if err := iw.finish(); err != nil {
			log.Printf("response finish: %v", err)
		}
		return
	}

	// Livereload disabled: no routing for /__livereload*, no injection.
	s.fileServer.ServeHTTP(w, r)
}

// setCommonHeaders installs the headers every response needs for this to be a
// useful local dev server. Cross-origin isolation (so Chrome unlocks
// high-resolution timers and SharedArrayBuffer), permissive CORS, and no
// caching so page refreshes reload.
func setCommonHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	// credentialless keeps the cross-origin-isolation unlock while letting no-credential cross-origin subresources (CDN stylesheets, scripts, wasm) load.
	h.Set("Cross-Origin-Embedder-Policy", "credentialless")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "*")
	h.Set("Access-Control-Allow-Headers", "*")
	h.Set("Access-Control-Allow-Private-Network", "true")
	h.Set("Cache-Control", "no-store, must-revalidate")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
}
