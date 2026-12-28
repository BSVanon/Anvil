package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

const maxControlBody = 64 << 10

type Control struct {
	registry  *Registry
	journal   *Journal
	apiListen string
	config    string

	mu       sync.Mutex
	enabled  bool
	closed   bool
	server   *http.Server
	listener net.Listener
	replays  map[string]*replayCache
	reads    map[string]int
	warned   atomic.Bool

	scopedRoutes  func(*http.Request) ScopedRoute
	scopesEnabled atomic.Bool
	scopedBuckets map[string]scopedBucket
	scopedReads   map[string]int
	scopedBytes   int64
	scopedStreams map[*scopedStream]struct{}
}

// EnableControl attaches control before Run. If the registry has already
// loaded, ActivateControl starts its subscriptions after the hooks are wired.
func (r *Registry) EnableControl(dataDir, apiListen string) *Control {
	c := &Control{
		registry: r, journal: newJournal(dataDir, r.logger), apiListen: apiListen,
		config:  filepath.Join(dataDir, "sidecar-control.json"),
		replays: make(map[string]*replayCache), reads: make(map[string]int),
	}
	r.control = c
	r.journal.Store(c.journal)
	return c
}

func (c *Control) Journal() *Journal { return c.journal }

func (r *Registry) ActivateControl() {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := make([]Entry, 0, len(r.services))
	for _, svc := range r.services {
		if !svc.blocked {
			entries = append(entries, svc.entry)
		}
	}
	r.secrets.refreshIfChanged()
	r.control.reload(entries)
}

func needsControl(entry Entry) bool {
	return len(entry.Events) != 0 || len(entry.Scopes) != 0
}

func (c *Control) reload(entries []Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return // A reload after Close restarts nothing.
	}
	c.revokeScopedStreamsLocked()
	c.journal.subscribe(entries)
	c.enabled = false
	scoped := false
	for _, entry := range entries {
		c.enabled = c.enabled || needsControl(entry)
		scoped = scoped || len(entry.Scopes) != 0
	}
	c.scopesEnabled.Store(scoped)
	for name := range c.replays {
		if c.registry.services[name] == nil {
			delete(c.replays, name)
			delete(c.scopedBuckets, name)
		}
	}
	if !c.enabled {
		c.warned.Store(false)
		c.stopLocked()
	}
	c.startLocked()
}

// An existing sidecar-control.json takes precedence over the API port plus 1000.
func (c *Control) address() (string, error) {
	var config struct {
		Listen string `json:"listen"`
	}
	stamp, err := readSidecarJSON(c.config, &config, false, false)
	if err != nil {
		return "", err
	}
	if stamp != (fileStamp{}) {
		host, port, err := net.SplitHostPort(config.Listen)
		n, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || host != "127.0.0.1" || portErr != nil || n == 0 {
			return "", errors.New("invalid sidecar control address")
		}
		return net.JoinHostPort(host, strconv.FormatUint(n, 10)), nil
	}
	if _, port, err := net.SplitHostPort(c.apiListen); err == nil {
		if n, err := strconv.ParseUint(port, 10, 16); err == nil && n > 0 && n <= 65535-1000 {
			return net.JoinHostPort("127.0.0.1", strconv.FormatUint(n+1000, 10)), nil
		}
	}
	return "", errors.New("invalid sidecar control address")
}

func (c *Control) retryListener() {
	if !c.warned.Load() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startLocked()
}

func (c *Control) controlMux() *http.ServeMux {
	mux := http.NewServeMux()
	events := c.withAuth(c.serveEvents)
	mux.HandleFunc("/sidecar/v1/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			controlError(w, http.StatusMethodNotAllowed, "ERR_SIDECAR_METHOD_NOT_ALLOWED")
			return
		}
		events(w, r)
	})
	return mux
}

func (c *Control) startLocked() {
	if !c.enabled || c.closed || c.server != nil {
		return
	}
	addr, err := c.address()
	var listener net.Listener
	if err == nil {
		listener, err = net.Listen("tcp4", addr)
	}
	if err != nil {
		if !c.warned.Swap(true) {
			c.registry.logger.Warn("sidecar control listener unavailable", "code", "ERR_SIDECAR_CONTROL_LISTEN")
		}
		return
	}
	c.warned.Store(false)
	mux := c.controlMux()
	server := &http.Server{
		ErrorLog:                     logaddr.ErrorLog(),
		DisableGeneralOptionsHandler: true, // Scopes can be activated by reload.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scoped := c.scopesEnabled.Load()
			if r.Method == http.MethodOptions && r.RequestURI == "*" {
				if scoped {
					c.serveScoped(w, r)
				} else {
					// Match net/http's default response and bounded body read.
					w.Header().Set("Content-Length", "0")
					if r.ContentLength != 0 {
						_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 4<<10))
					}
				}
				return
			}
			if scoped && c.scopedRoutes != nil && !strings.HasPrefix(r.URL.Path, "/sidecar/v1/") {
				c.serveScoped(w, r)
				return
			}
			mux.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 45 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	c.server, c.listener = server, listener
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.server == server {
				c.warned.Store(true)
				c.stopLocked()
			}
		}
	}()
}

func (c *Control) stopLocked() {
	if c.server == nil {
		return
	}
	_ = c.listener.Close()
	_ = c.server.Close()
	c.server, c.listener = nil, nil
}

// Close is idempotent. After it, reloads are no-ops.
func (c *Control) Close() {
	c.mu.Lock()
	c.closed, c.enabled = true, false
	c.stopLocked()
	c.mu.Unlock()
	c.journal.close()
}

func (c *Control) withAuth(next func(http.ResponseWriter, *http.Request, Entry, context.Context)) http.HandlerFunc {
	return c.withBoundedAuth(maxControlBody, next)
}

func (c *Control) withBoundedAuth(maxBody int64, next func(http.ResponseWriter, *http.Request, Entry, context.Context)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := readControlBody(w, r, maxBody)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				controlError(w, http.StatusRequestEntityTooLarge, "ERR_SIDECAR_BODY_TOO_LARGE")
			} else {
				controlError(w, http.StatusUnauthorized, "ERR_SIDECAR_AUTH")
			}
			return
		}
		entry, generation, ok := c.authenticate(r, body, time.Now())
		if !ok {
			controlError(w, http.StatusUnauthorized, "ERR_SIDECAR_AUTH")
			return
		}
		if r.Body != nil {
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next(w, r, entry, generation)
	}
}

func controlJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func controlError(w http.ResponseWriter, status int, code string) {
	controlJSON(w, status, map[string]string{"status": "error", "code": code})
}
