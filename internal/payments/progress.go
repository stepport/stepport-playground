package payments

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	streamTimeout    = 6 * time.Second
	maxStreams       = 128
	progressLifetime = 2 * time.Minute
)

var scopePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// All state is local to one Handler. No worker outlives a request.
type streamRegistry struct {
	mu       sync.Mutex
	stop     context.Context
	cancel   context.CancelFunc
	progress map[string]*progress
	exports  map[string]chan struct{}
	slots    chan struct{}
}

type progress struct {
	input    request
	expires  time.Time
	started  bool
	done     chan struct{}
	terminal string // published by closing done
}

func (s *Handler) registerStreams(mux *http.ServeMux) {
	registry := &s.streams
	registry.stop, registry.cancel = context.WithCancel(context.Background())
	registry.progress = make(map[string]*progress)
	registry.exports = make(map[string]chan struct{})
	registry.slots = make(chan struct{}, maxStreams)

	mux.HandleFunc("POST /test/progress/{scope}", s.protect(s.prepare))
	mux.HandleFunc("PUT /test/progress/{scope}", s.protect(s.release))
	mux.HandleFunc("GET /test/progress/{scope}", s.protect(registry.subscribe(s.events)))
	mux.HandleFunc("GET /test/exports/{scope}", s.protect(registry.subscribe(s.export)))
	mux.HandleFunc("PUT /test/exports/{scope}", s.protect(s.finishExport))
}

// StopStreams unblocks subscriptions before graceful shutdown waits for handlers.
func (s *Handler) StopStreams() {
	streams := &s.streams
	streams.mu.Lock()
	defer streams.mu.Unlock()
	streams.cancel()
	clear(streams.progress)
	clear(streams.exports)
}

func (streams *streamRegistry) subscribe(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			fail(w, http.StatusMethodNotAllowed, "INVALID_REQUEST")
			return
		}
		select {
		case streams.slots <- struct{}{}:
			defer func() { <-streams.slots }()
		default:
			fail(w, http.StatusServiceUnavailable, "STREAM_LIMIT")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), streamTimeout)
		defer cancel()
		stop := context.AfterFunc(streams.stop, cancel)
		defer stop()
		next(w, r.WithContext(ctx))
	}
}

func validScope(r *http.Request) bool {
	if !scopePattern.MatchString(r.PathValue("scope")) || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return false
	}
	// A release is an empty signal. Reject accidental data before claiming
	// the one-shot scope, including a body without a declared length.
	if r.Method == http.MethodPut {
		var b [1]byte
		_, err := io.ReadFull(r.Body, b[:])
		return err == io.EOF
	}
	return true
}

func (s *Handler) prepare(w http.ResponseWriter, r *http.Request) {
	if !validScope(r) || len(r.Header.Values("Idempotency-Key")) > 0 {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	input, ok := paymentInput(w, r)
	if !ok {
		return
	}
	scope := r.PathValue("scope")
	streams := &s.streams
	streams.mu.Lock()
	now := time.Now()
	// Expired entries are inaccessible immediately and reclaimed on the next POST.
	for k, p := range streams.progress {
		if !now.Before(p.expires) {
			delete(streams.progress, k)
		}
	}
	exists := streams.progress[scope] != nil
	full := len(streams.progress) >= maxStreams || streams.stop.Err() != nil
	if !exists && !full {
		streams.progress[scope] = &progress{input: input, expires: now.Add(progressLifetime), done: make(chan struct{})}
	}
	streams.mu.Unlock()
	switch {
	case exists:
		fail(w, http.StatusConflict, "SCOPE_IN_USE")
	case full:
		fail(w, http.StatusServiceUnavailable, "STREAM_LIMIT")
	default:
		w.Header().Set("Location", r.URL.Path)
		respond(w, http.StatusCreated, map[string]string{"status": "PENDING"})
	}
}

// Claiming the scope and checking expiry under one lock prevents concurrent
// releases from authorising twice. Subscriptions never initiate payment work.
func (s *Handler) progressFor(w http.ResponseWriter, r *http.Request, claim bool) *progress {
	if !validScope(r) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return nil
	}
	streams := &s.streams
	streams.mu.Lock()
	p := streams.progress[r.PathValue("scope")]
	if p == nil || !time.Now().Before(p.expires) {
		streams.mu.Unlock()
		fail(w, http.StatusNotFound, "SCOPE_NOT_FOUND")
		return nil
	}
	if claim {
		if p.started {
			streams.mu.Unlock()
			fail(w, http.StatusConflict, "ALREADY_RELEASED")
			return nil
		}
		p.started = true
		p.expires = time.Now().Add(progressLifetime)
	}
	streams.mu.Unlock()
	return p
}

func (s *Handler) release(w http.ResponseWriter, r *http.Request) {
	p := s.progressFor(w, r, true)
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), streamTimeout)
	defer cancel()
	stop := context.AfterFunc(s.streams.stop, cancel)
	defer stop()
	result, _ := s.authorize(ctx, r.Header.Get(correlation), "", p.input)
	p.terminal = result.payment.Status
	if result.code != "" {
		p.terminal = "FAILED"
	}
	close(p.done)
	result.write(w)
}

func (s *Handler) events(w http.ResponseWriter, r *http.Request) {
	p := s.progressFor(w, r, false)
	if p == nil {
		return
	}

	scope := r.PathValue("scope")
	last := r.Header.Get("Last-Event-ID")
	completed := false
	select {
	case <-p.done:
		completed = true
	default:
	}
	if len(r.Header.Values("Last-Event-ID")) > 1 ||
		(last != "" && last != scope+"-1" && !(completed && (last == scope+"-2" || last == scope+"-3"))) {
		fail(w, http.StatusConflict, "UNKNOWN_EVENT_ID")
		return
	}
	if last == scope+"-3" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	event := func(n int, status string) string {
		return fmt.Sprintf("id: %s-%d\nevent: payment\ndata: {\"status\":\"%s\",\ndata: \"label\":\"café\"}\n\n", scope, n, status)
	}
	first := ": heartbeat\n\n"
	if last == "" {
		first += event(1, "PENDING")
	}
	if !flushFirst(w, first) {
		return
	}

	select {
	case <-r.Context().Done():
		return
	case <-p.done:
	}
	rest := ""
	if last != scope+"-2" {
		rest = event(2, "PROCESSING")
	}
	// A final unterminated event must never be dispatched by a subscriber.
	io.WriteString(w, rest+event(3, p.terminal)+"data: incomplete\n")
}

// Split the UTF-8 sequence in café across two flushed writes. The network
// is free to coalesce or split the writes again before the client reads.
func flushFirst(w http.ResponseWriter, text string) bool {
	controller := http.NewResponseController(w)
	if at := strings.Index(text, "é"); at >= 0 {
		if _, err := io.WriteString(w, text[:at+1]); err != nil || controller.Flush() != nil {
			return false
		}
		text = text[at+1:]
	}
	_, err := io.WriteString(w, text)
	return err == nil && controller.Flush() == nil
}
