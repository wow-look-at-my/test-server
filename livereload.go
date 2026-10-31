// reloadEvent is one changed-file notification sent to browser clients.

package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wow-look-at-my/go-containers/set"
)

const (
	livereloadPath   = "/__livereload"
	livereloadJSPath = "/__livereload/client.js"
)

//go:embed livereload_client.js
var livereloadClientJS string

// reloadEvent is one changed-file notification sent to browser clients.
type reloadEvent struct {
	Path string `json:"path"`
	Op   string `json:"op"`
}

// reloadHub is a fan-out of reload notifications to all connected SSE
// clients.
type reloadHub struct {
	mu     sync.Mutex
	subs   set.Set[chan []reloadEvent]
	closed atomic.Bool
}

func newReloadHub() *reloadHub {
	return &reloadHub{subs: set.New[chan []reloadEvent]()}
}

func (h *reloadHub) subscribe() chan []reloadEvent {
	ch := make(chan []reloadEvent, 1)
	h.mu.Lock()
	if !h.closed.Load() {
		h.subs.Add(ch)
	} else {
		close(ch)
	}
	h.mu.Unlock()
	return ch
}

func (h *reloadHub) unsubscribe(ch chan []reloadEvent) {
	h.mu.Lock()
	h.subs.Remove(ch)
	h.mu.Unlock()
}

func (h *reloadHub) broadcast(changes []reloadEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs.All() {
		// Drain any stale pending batch first, then send the latest.
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- changes:
		default:
		}
	}
}

func (h *reloadHub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed.Store(true)
	for ch := range h.subs.All() {
		close(ch)
	}
	h.subs.Clear()
}

func (h *reloadHub) subscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.subs.Len()
}

func (s *server) handleLivereload(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)

	ctx := r.Context()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case changes, ok := <-ch:
			if !ok {
				return
			}
			if _, err := io.WriteString(w, "data: "+encodeReloadPayload(changes)+"\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// encodeReloadPayload returns the SSE `data:` body for a reload batch.
func encodeReloadPayload(changes []reloadEvent) string {
	if changes == nil {
		changes = []reloadEvent{}
	}
	b, err := json.Marshal(struct {
		Changes []reloadEvent `json:"changes"`
	}{changes})
	if err != nil {
		// json.Marshal on these fixed types cannot fail in practice, but if it ever does, fall back to a minimal valid payload.
		return `{"changes":[]}`
	}
	return string(b)
}

// htmlInjectingWriter buffers the body of HTML responses and injects the
// livereload script tag before flushing them to the real ResponseWriter.
type htmlInjectingWriter struct {
	http.ResponseWriter
	wroteHeader bool
	isHTML      bool
	status      int
	buf         bytes.Buffer
}

func (w *htmlInjectingWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	w.isHTML = isHTMLContentType(w.Header().Get("Content-Type"))
	if w.isHTML {
		// We'll rewrite Content-Length after injection.
		w.Header().Del("Content-Length")
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *htmlInjectingWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.isHTML {
		return w.buf.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *htmlInjectingWriter) finish() error {
	if !w.wroteHeader || !w.isHTML {
		return nil
	}
	// Don't inject anything — forward the status we held back.
	if w.buf.Len() == 0 {
		w.ResponseWriter.WriteHeader(w.status)
		return nil
	}
	body := injectLivereload(w.buf.Bytes())
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.ResponseWriter.WriteHeader(w.status)
	_, err := w.ResponseWriter.Write(body)
	return err
}

func isHTMLContentType(ct string) bool {
	ct = strings.TrimSpace(strings.ToLower(ct))
	return strings.HasPrefix(ct, "text/html")
}

// injectLivereload inserts a <script> tag that loads the livereload client
// right before </body>. If there's no </body>, it appends the tag.
func injectLivereload(body []byte) []byte {
	tag := []byte(`<script src="` + livereloadJSPath + `"></script>`)
	if idx := indexFoldASCII(body, []byte("</body>")); idx >= 0 {
		// Build via append (no pre-sized make with a summed length, which a static analyzer flags as a possible allocation-size overflow).
		out := append([]byte{}, body[:idx]...)
		out = append(out, tag...)
		out = append(out, body[idx:]...)
		return out
	}
	return append(append([]byte{}, body...), tag...)
}

// indexFoldASCII finds the first case-insensitive occurrence of sub in s,
// for ASCII bytes only.
func indexFoldASCII(s, sub []byte) int {
	if len(sub) == 0 {
		return 0
	}
	if len(sub) > len(s) {
		return -1
	}
	return bytes.Index(bytes.ToLower(s), bytes.ToLower(sub))
}
