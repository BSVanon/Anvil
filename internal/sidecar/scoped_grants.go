package sidecar

import (
	"context"
	"slices"
)

const maxScopedStreamsPerEntry = 8

// ScopedGrant identifies the live authorization that admitted a scoped call.
type ScopedGrant struct {
	registry *Registry
	svc      *service
	scope    string
	secret   string
}

func (g ScopedGrant) Name() string {
	if g.svc == nil {
		return ""
	}
	return g.svc.entry.Name
}

func (g ScopedGrant) Valid(scope string) bool {
	if g.registry == nil || g.scope != scope {
		return false
	}
	g.registry.mu.RLock()
	defer g.registry.mu.RUnlock()
	return g.validLocked()
}

func (g ScopedGrant) validLocked() bool {
	svc := g.registry.services[g.Name()]
	if svc == nil || svc != g.svc || svc.blocked {
		return false
	}
	secret, found := g.registry.secrets.snapshotSecret(svc.entry)
	return found && g.secret == secret && slices.Contains(svc.entry.Scopes, g.scope)
}

type scopedStream struct {
	grant  ScopedGrant
	cancel context.CancelFunc
}

func (c *Control) reserveScopedStream(ctx context.Context, grant ScopedGrant) (context.Context, func()) {
	c.registry.mu.RLock()
	defer c.registry.mu.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !grant.validLocked() {
		return nil, nil
	}
	count := 0
	for stream := range c.scopedStreams {
		if stream.grant.Name() == grant.Name() {
			count++
		}
	}
	if count >= maxScopedStreamsPerEntry {
		return ctx, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	stream := &scopedStream{grant: grant, cancel: cancel}
	if c.scopedStreams == nil {
		c.scopedStreams = make(map[*scopedStream]struct{})
	}
	c.scopedStreams[stream] = struct{}{}
	return ctx, func() {
		cancel()
		c.mu.Lock()
		delete(c.scopedStreams, stream)
		c.mu.Unlock()
	}
}

// Caller holds Registry.mu and Control.mu in that order. Slots remain held
// until the handlers exit, including while a canceled write unwinds.
func (c *Control) revokeScopedStreamsLocked() {
	for stream := range c.scopedStreams {
		if !stream.grant.validLocked() {
			stream.cancel()
		}
	}
}
