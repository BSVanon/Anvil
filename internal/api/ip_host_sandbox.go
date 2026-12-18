package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/gateway"
)

const (
	ipHostSandboxHeader = "Content-Security-Policy"
	ipHostSandboxPolicy = "sandbox allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals"
)

func ipHostSandbox(next http.Handler, ips gateway.APIIPSet) http.Handler {
	if len(ips) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/content/") || !ips.MatchHost(r.Host) {
			next.ServeHTTP(w, r)
			return
		}
		writer := &ipHostSandboxWriter{ResponseWriter: w}
		if flush := ipHostSandboxFlush(w); flush != nil {
			next.ServeHTTP(&ipHostSandboxFlusher{ipHostSandboxWriter: writer, flush: flush}, r)
		} else {
			next.ServeHTTP(writer, r)
		}
		writer.commitPolicy() // A handler that writes nothing still gets the policy on its implicit 200.
	})
}

type ipHostSandboxWriter struct {
	http.ResponseWriter
	committed bool
}

// Add the sandbox at final header commitment, after any downstream Header.Set.
func (w *ipHostSandboxWriter) commitPolicy() {
	if w.committed {
		return
	}
	w.committed = true
	if !slices.Contains(w.Header().Values(ipHostSandboxHeader), ipHostSandboxPolicy) {
		w.Header().Add(ipHostSandboxHeader, ipHostSandboxPolicy)
	}
}

func (w *ipHostSandboxWriter) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.commitPolicy()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *ipHostSandboxWriter) Write(p []byte) (int, error) {
	w.commitPolicy()
	return w.ResponseWriter.Write(p)
}

func (w *ipHostSandboxWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Resolve the flush in the same order as http.ResponseController.
func ipHostSandboxFlush(w http.ResponseWriter) func() error {
	for {
		switch writer := w.(type) {
		case interface{ FlushError() error }:
			return writer.FlushError
		case http.Flusher:
			return func() error {
				writer.Flush()
				return nil
			}
		case interface{ Unwrap() http.ResponseWriter }:
			w = writer.Unwrap()
		default:
			return nil
		}
	}
}

type ipHostSandboxFlusher struct {
	*ipHostSandboxWriter
	flush func() error
}

func (w *ipHostSandboxFlusher) Flush() {
	_ = w.FlushError()
}

func (w *ipHostSandboxFlusher) FlushError() error {
	if w.committed {
		return w.flush()
	}
	header := w.Header()
	previous, present := header[ipHostSandboxHeader]
	w.commitPolicy()
	err := w.flush()
	if errors.Is(err, http.ErrNotSupported) {
		w.committed = false
		if present {
			header[ipHostSandboxHeader] = previous
		} else {
			header.Del(ipHostSandboxHeader)
		}
	}
	return err
}
