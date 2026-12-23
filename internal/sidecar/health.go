package sidecar

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	probeInterval = 15 * time.Second
	probeTimeout  = 3 * time.Second
)

type HealthStatus struct {
	Healthy     bool
	LastChecked time.Time
	LastError   string
}

func (r *Registry) Healthy(name string) bool {
	status, _ := r.Status(name)
	return status.Healthy
}

// Status contains operator-only diagnostic detail.
func (r *Registry) Status(name string) (HealthStatus, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if svc := r.services[name]; svc != nil {
		return svc.status, true
	}
	return HealthStatus{}, false
}

func (r *Registry) startProbe(svc *service) {
	if r.ctx == nil || r.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	stop := context.AfterFunc(svc.generation, cancel)
	r.probes.Go(func() {
		defer cancel()
		defer stop()
		ticker := time.NewTicker(svc.entry.healthInterval())
		defer ticker.Stop()
		for {
			r.probe(ctx, svc)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (r *Registry) probe(ctx context.Context, svc *service) {
	message := r.checkHealth(ctx, svc.entry)
	r.mu.Lock()
	if ctx.Err() != nil || r.services[svc.entry.Name] != svc {
		r.mu.Unlock()
		return
	}
	svc.status = HealthStatus{Healthy: message == "", LastChecked: time.Now(), LastError: message}
	if message != "" {
		r.logger.Debug("sidecar health check failed", "name", svc.entry.Name, "upstream", svc.entry.Upstream, "detail", message)
	}
	r.mu.Unlock()
	if message == "" {
		r.envelopeReachable(svc) // a passing probe recovers the topics it filters
	} else {
		r.envelopeUnreachable(svc) // a failing probe is the outage evidence
	}
}

func (r *Registry) checkHealth(ctx context.Context, entry Entry) string {
	ctx, cancel := context.WithTimeout(ctx, entry.healthTimeout())
	defer cancel()
	path := (&url.URL{Path: entry.HealthPath}).EscapedPath()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.Upstream+path, nil)
	if err != nil {
		return "could not create health request"
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if netguard.ErrorClass(err) == netguard.ClassTimeout {
			return "health request timed out"
		}
		return "upstream health request failed"
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Sprintf("health check returned HTTP %d", resp.StatusCode)
	}
	return ""
}
