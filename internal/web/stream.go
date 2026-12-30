package web

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"gpurun/internal/server"
)

// ---- SSE plumbing ----

type sseWriter struct {
	w *deadlineWriter
}

// sseWriteIdle is how long one write may block before the client is considered gone.
const sseWriteIdle = 30 * time.Second

// startSSE writes the stream headers; nil if the connection cannot stream.
func startSSE(w http.ResponseWriter) *sseWriter {
	if _, ok := w.(http.Flusher); !ok {
		if http.NewResponseController(w).Flush() != nil {
			return nil
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	dw := newDeadlineWriter(w, sseWriteIdle)
	w.WriteHeader(http.StatusOK)
	s := &sseWriter{w: dw}
	if err := s.raw([]byte("retry: 3000\n\n")); err != nil {
		return nil
	}
	return s
}

func (s *sseWriter) raw(b []byte) error {
	if _, err := s.w.Write(b); err != nil {
		return err
	}
	s.w.Flush()
	return nil
}

func (s *sseWriter) comment(text string) error { return s.raw([]byte(": " + text + "\n\n")) }

func (s *sseWriter) event(name, id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.raw(sseFrame(name, id, b))
}

func sseFrame(name, id string, data []byte) []byte {
	var out []byte
	if id != "" {
		out = append(out, "id: "...)
		out = append(out, id...)
		out = append(out, '\n')
	}
	out = append(out, "event: "...)
	out = append(out, name...)
	out = append(out, "\ndata: "...)
	out = append(out, data...)
	out = append(out, '\n', '\n')
	return out
}

// ---- hub ----

// streamClientQueue is each client's backlog of encoded events. A client that falls this far behind
// is not waited for: its queue is dropped and it gets a single `resync` event, after which it
// refetches what it shows. The server and every other client are unaffected.
const streamClientQueue = 128

type sseClient struct {
	ch      chan []byte
	dropped atomic.Bool
	gone    chan struct{}
	once    sync.Once
}

func (c *sseClient) kill() { c.once.Do(func() { close(c.gone) }) }

// offer queues a message without blocking.
func (c *sseClient) offer(b []byte) {
	if c.dropped.Load() {
		return // already out of sync: skip until the client has been told to resync
	}
	select {
	case c.ch <- b:
	default:
		c.dropped.Store(true)
	}
}

type streamHub struct {
	s *Server

	mu      sync.Mutex
	clients map[*sseClient]struct{}
	perIP   map[string]int
	total   int
	sub     *server.Subscription
	stop    chan struct{}
	dropped atomic.Uint64 // clients that had to resync (tests, stats)
}

func newStreamHub(s *Server) *streamHub {
	return &streamHub{s: s, clients: map[*sseClient]struct{}{}, perIP: map[string]int{}}
}

// acquire reserves a connection slot (any kind of live stream) for the address.
func (h *streamHub) acquire(ip string) (release func(), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.total >= h.s.cfg.MaxStreams || h.perIP[ip] >= h.s.cfg.MaxStreamsPerIP {
		return nil, false
	}
	h.total++
	h.perIP[ip]++
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			h.total--
			if h.perIP[ip]--; h.perIP[ip] <= 0 {
				delete(h.perIP, ip)
			}
			h.mu.Unlock()
		})
	}, true
}

// join adds a broadcast client and starts the dispatcher with the first one.
func (h *streamHub) join(c *sseClient) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	if h.sub == nil {
		h.sub = h.s.srv.Subscribe()
		h.stop = make(chan struct{})
		go h.run(h.sub, h.stop)
	}
	h.mu.Unlock()
}

func (h *streamHub) leave(c *sseClient) {
	h.mu.Lock()
	delete(h.clients, c)
	if len(h.clients) == 0 && h.sub != nil {
		h.sub.Cancel()
		close(h.stop)
		h.sub, h.stop = nil, nil
	}
	h.mu.Unlock()
}

// closeAll ends every stream (server shutdown).
func (h *streamHub) closeAll() {
	h.mu.Lock()
	for c := range h.clients {
		c.kill()
	}
	h.mu.Unlock()
}

func (h *streamHub) run(sub *server.Subscription, stop chan struct{}) {
	for {
		select {
		case ch := <-sub.C:
			h.dispatch(ch)
		case <-stop:
			return
		case <-h.s.srv.Closing():
			return
		}
	}
}

func (h *streamHub) broadcast(frame []byte) {
	h.mu.Lock()
	for c := range h.clients {
		c.offer(frame)
	}
	h.mu.Unlock()
}

// dispatch turns a server Change into encoded events, once, and fans them out.
func (h *streamHub) dispatch(ch server.Change) {
	if ch.Resync {
		h.broadcast(sseFrame("resync", "", []byte(`{"reason":"too many changes"}`)))
	}
	enc := func(name string, v any) {
		if b, err := json.Marshal(v); err == nil {
			h.broadcast(sseFrame(name, "", b))
		}
	}
	if len(ch.Jobs) > 0 {
		for _, r := range h.s.srv.JobRows(ch.Jobs) {
			enc("job", r)
		}
	}
	if len(ch.Workers) > 0 {
		for _, w := range h.s.srv.WorkersByID(ch.Workers) {
			enc("worker", w)
		}
	}
	if ch.Summary || len(ch.Jobs) > 0 || len(ch.Workers) > 0 {
		enc("summary", h.s.srv.Summary())
	}
}

// expiry returns a channel that fires when the request's session expires (nil: it does not).
func (s *Server) expiry(r *http.Request) (<-chan time.Time, func()) {
	if id, res := s.auth.identify(r); res == authOK && !id.expires.IsZero() {
		t := time.NewTimer(id.expires.Sub(s.now()))
		return t.C, func() { t.Stop() }
	}
	return nil, func() {}
}

// handleStream is GET /api/v1/stream: `event: summary|worker|job` (same objects as the REST
// endpoints), `event: resync` when the client must refetch, heartbeat comments every 15 s.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	release, ok := s.hub.acquire(clientIP(r))
	if !ok {
		w.Header().Set("Retry-After", "5")
		writeErr(w, http.StatusTooManyRequests, "too_many_streams", "too many open live connections")
		return
	}
	defer release()
	c := &sseClient{ch: make(chan []byte, streamClientQueue), gone: make(chan struct{})}
	s.hub.join(c) // before the headers: nothing that changes from here on is missed
	defer s.hub.leave(c)
	sse := startSSE(w)
	if sse == nil {
		writeErr(w, http.StatusInternalServerError, "internal", "streaming is not supported here")
		return
	}
	if err := sse.event("summary", "", s.srv.Summary()); err != nil {
		return
	}
	expired, stopExp := s.expiry(r)
	defer stopExp()
	hb := time.NewTicker(s.cfg.heartbeat())
	defer hb.Stop()
	for {
		if c.dropped.Load() {
			s.hub.dropped.Add(1)
			for drained := false; !drained; {
				select {
				case <-c.ch:
				default:
					drained = true
				}
			}
			c.dropped.Store(false)
			if sse.raw(sseFrame("resync", "", []byte(`{"reason":"client too slow"}`))) != nil {
				return
			}
		}
		select {
		case b := <-c.ch:
			if sse.raw(b) != nil {
				return
			}
		case <-hb.C:
			if sse.comment("hb "+strconv.FormatInt(s.now().Unix(), 10)) != nil {
				return
			}
		case <-r.Context().Done():
			return
		case <-c.gone:
			return
		case <-s.srv.Closing():
			return
		case <-expired:
			sse.event("end", "", map[string]any{"reason": "session expired"})
			return
		}
	}
}
