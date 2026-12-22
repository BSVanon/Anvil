package sidecar

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	StreamResponse        = "response"
	InvalidStreamCode     = "ERR_SIDECAR_INVALID_STREAM"
	defaultStreamSecs     = 300
	defaultStreamIdleSecs = 30
	defaultEntryStreams   = 8
	maxNodeStreams        = 64
	maxStreamSecs         = 3600
)

var ErrInvalidStream = errors.New(InvalidStreamCode)

func (e Entry) validateStream() error {
	switch e.Stream {
	case "", "none", StreamResponse:
	default:
		return ErrInvalidStream
	}
	if e.WebSocket && !e.openStreamAllowed() || !e.validWebSocketOrigins() {
		return ErrInvalidStream
	}
	if e.MaxStreamSecs < 0 || e.MaxStreamSecs > maxStreamSecs ||
		e.StreamIdleSecs < 0 || e.StreamIdleSecs > e.streamSeconds() ||
		e.MaxStreams < 0 || e.MaxStreams > maxNodeStreams {
		return ErrInvalidStream
	}
	return nil
}

func (e Entry) openStreamAllowed() bool {
	return e.Auth == "none" && e.PriceSats == 0 && e.Pricing != PricingSidecar
}

func (e Entry) streamSeconds() int {
	if e.MaxStreamSecs != 0 {
		return e.MaxStreamSecs
	}
	return defaultStreamSecs
}

func (e Entry) idleSeconds() int {
	if e.StreamIdleSecs != 0 {
		return e.StreamIdleSecs
	}
	return min(defaultStreamIdleSecs, e.streamSeconds())
}

func (e Entry) streamLimit() int {
	if e.MaxStreams != 0 {
		return e.MaxStreams
	}
	return defaultEntryStreams
}

type bufferedResponseKey struct{}

// WithBufferedResponse preserves the full-body signature on an authenticated
// BRC-104 HTTP response.
func WithBufferedResponse(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), bufferedResponseKey{}, true))
}

func (e Entry) usesStream(req *http.Request) bool {
	return (e.WebSocket && WebSocketRequested(req)) ||
		(e.Stream == StreamResponse && req.Context().Value(bufferedResponseKey{}) != true)
}

type streamSlots struct {
	total int
	names map[string]int
}

func (s *streamSlots) available(e Entry) bool {
	return s.total < maxNodeStreams && s.names[e.Name] < e.streamLimit()
}

// Active streams share the registry's admission lock across generations.
func (s *streamSlots) acquire(e Entry) {
	if s.names == nil {
		s.names = make(map[string]int)
	}
	s.total++
	s.names[e.Name]++
}

func (s *streamSlots) release(name string) {
	s.total--
	s.names[name]--
	if s.names[name] == 0 {
		delete(s.names, name)
	}
}

type streamLifetime struct {
	context.Context
	end                 context.CancelFunc
	retireAfterResponse context.Context
	stop                func()
	idle                time.Duration
	timer               *time.Timer
	mu                  sync.Mutex
	last                time.Time
}

func sidecarBusy() *Failure {
	return &Failure{http.StatusServiceUnavailable, "ERR_SIDECAR_BUSY", "Sidecar busy."}
}

func cancelOnRetirement(generation context.Context, cancel context.CancelFunc) func() bool {
	stop := context.AfterFunc(generation, cancel)
	if generation.Err() != nil {
		cancel()
	}
	return stop
}

func (res *Reservation) startStream(req *http.Request, paid bool) *streamLifetime {
	entry := res.service.entry
	r := res.registry
	r.mu.Lock()
	if !r.streams.available(entry) {
		r.mu.Unlock()
		return nil
	}
	r.streams.acquire(entry)
	node := r.ctx
	generation := res.service.generation
	var retireAfterResponse context.Context
	if paid {
		// A settled payment owns an attempt on the admitted generation.
		// If the generation was still active at slot acquisition, retire
		// its stream once the worker has received the request and responded.
		if generation.Err() == nil {
			retireAfterResponse = generation
		}
		generation = context.Background()
	}
	r.mu.Unlock()
	deadline, end := context.WithTimeout(generation, time.Duration(entry.streamSeconds())*time.Second)
	ctx, cancel := context.WithCancelCause(deadline)
	stopClient := context.AfterFunc(req.Context(), func() { cancel(req.Context().Err()) })
	if node == nil {
		node = context.Background()
	}
	stopNode := context.AfterFunc(node, func() { cancel(node.Err()) })
	if req.Context().Err() != nil || node.Err() != nil {
		cancel(context.Canceled)
	}
	s := &streamLifetime{
		Context: ctx, end: end, retireAfterResponse: retireAfterResponse,
		idle: time.Duration(entry.idleSeconds()) * time.Second, last: time.Now(),
	}
	s.mu.Lock()
	s.timer = time.AfterFunc(s.idle, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		remaining := s.idle - time.Since(s.last)
		if remaining > 0 {
			s.timer.Reset(remaining)
			return
		}
		cancel(context.DeadlineExceeded)
	})
	s.mu.Unlock()
	s.stop = func() {
		s.end()
		stopClient()
		stopNode()
		s.mu.Lock()
		s.timer.Stop()
		s.mu.Unlock()
		r.mu.Lock()
		r.streams.release(entry.Name)
		r.mu.Unlock()
	}
	return s
}

func (s *streamLifetime) activity() {
	s.mu.Lock()
	s.last = time.Now()
	s.mu.Unlock()
}

func (s *streamLifetime) failure() *Failure {
	if errors.Is(context.Cause(s.Context), context.DeadlineExceeded) {
		return &Failure{http.StatusGatewayTimeout, "ERR_SIDECAR_TIMEOUT", "Sidecar request timed out."}
	}
	return Unavailable(http.StatusBadGateway)
}

type streamReader struct {
	io.Reader
	stream *streamLifetime
}

func (r streamReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n != 0 {
		r.stream.activity()
	}
	return n, err
}

// streamUpload keeps the transport's asynchronous writer from reading the
// inbound body after forwarding returns.
type streamUpload struct {
	streamReader
	rc   *http.ResponseController
	mu   sync.Mutex
	done atomic.Bool
}

func (r *streamUpload) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done.Load() {
		return 0, io.EOF
	}
	n, err := r.streamReader.Read(p)
	if err != nil {
		r.done.Store(true)
	}
	return n, err
}

func (r *streamUpload) Close() error {
	if !r.done.Swap(true) {
		_ = r.rc.SetReadDeadline(time.Now())
	}
	// Join a read interrupted by our deadline before returning.
	r.mu.Lock()
	r.mu.Unlock()
	return nil
}

func (s *streamLifetime) upload(w http.ResponseWriter, req *http.Request) (io.ReadCloser, func()) {
	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex()
	_ = rc.SetReadDeadline(time.Time{})
	upload := &streamUpload{rc: rc, streamReader: streamReader{Reader: req.Body, stream: s}}
	done := make(chan struct{})
	stop := context.AfterFunc(s.Context, func() {
		_ = rc.SetReadDeadline(time.Now())
		close(done)
	})
	return upload, func() {
		if !stop() {
			<-done
		}
		_ = upload.Close()
	}
}

func (s *streamLifetime) streamResponse(w http.ResponseWriter, req *http.Request, resp *http.Response, headers http.Header, maxBytes int64) *Failure {
	if s.retireAfterResponse != nil {
		defer cancelOnRetirement(s.retireAfterResponse, s.end)()
	}
	stripWebSocketHeaders(headers)
	rc := http.NewResponseController(w)
	body := io.LimitedReader{R: streamReader{Reader: resp.Body, stream: s}, N: maxBytes + 1}
	buf := make([]byte, 32<<10)
	committed := false
	for {
		// On a scoped node, an upstream failure before the first body bytes
		// can still be returned as the neutral 404.
		var n int
		var err error
		if committed || hidesUpstreamFailures(req) {
			n, err = body.Read(buf)
		}
		if s.Err() != nil || (err != nil && err != io.EOF) || body.N == 0 {
			if !committed {
				return s.failure()
			}
			panic(http.ErrAbortHandler)
		}
		if !committed || n != 0 {
			writeErr := s.flush(rc, func() error {
				if !committed {
					appendResponseHeaders(w.Header(), headers)
					w.WriteHeader(resp.StatusCode)
					committed = true
				}
				if n == 0 {
					return nil
				}
				_, err := w.Write(buf[:n])
				return err
			})
			if writeErr != nil {
				if !committed {
					return s.failure()
				}
				panic(http.ErrAbortHandler)
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

// The listener deadline is replaced for an active stream. Each downstream
// write has its own bound, and cancellation interrupts a blocked flush.
func (s *streamLifetime) flush(rc *http.ResponseController, write func() error) error {
	if err := s.Err(); err != nil {
		return err
	}
	deadline, _ := s.Deadline()
	_ = rc.SetWriteDeadline(minTime(deadline, time.Now().Add(s.idle)))
	done := make(chan struct{})
	stop := context.AfterFunc(s.Context, func() {
		_ = rc.SetWriteDeadline(time.Now())
		close(done)
	})
	defer func() {
		if !stop() {
			<-done
		}
		_ = rc.SetWriteDeadline(time.Time{})
	}()
	if err := write(); err != nil {
		return err
	}
	return rc.Flush()
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
