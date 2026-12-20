package admission

import (
	"context"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func (m *TopicManager) SetSidecar(registry *sidecar.Registry) { m.sidecars = registry }

func (m *TopicManager) AdmissionPaused() bool {
	return m.sidecars.AdmissionPaused(m.declaration.Manager)
}

type inputDiscoveryKey struct{}

// WithInputDiscovery marks the BRC-76 graph walk's input discovery pass.
// The filter sees the assembled BEEF at anchor validation and final submit.
func WithInputDiscovery(ctx context.Context) context.Context {
	return context.WithValue(ctx, inputDiscoveryKey{}, true)
}

func isInputDiscovery(ctx context.Context) bool {
	discovery, _ := ctx.Value(inputDiscoveryKey{}).(bool)
	return discovery
}

func (m *TopicManager) HasAdmissionFilter() bool {
	return m.sidecars.HasAdmissionBinding(m.declaration.Manager)
}

// AdmissionSnapshot fixes the binding for one GASP page. A concurrent reload
// can retire that binding, while a new binding takes effect on the next page.
func (m *TopicManager) AdmissionSnapshot(ctx context.Context) (context.Context, bool) {
	if m.sidecars == nil {
		return ctx, false
	}
	ctx = m.sidecars.WithAdmissionSnapshot(ctx)
	return ctx, m.sidecars.AdmissionBound(ctx, m.declaration.Manager)
}

type submitFiltersKey struct{}

type submitFilters struct {
	pending map[string]int
	check   func() error
}

func HasSubmitFilters(ctx context.Context) bool {
	_, ok := ctx.Value(submitFiltersKey{}).(*submitFilters)
	return ok
}

// WithSubmitFilters delays an ARC acceptance check until all bound managers
// in the same BRC-22 submit finish filtering. The pinned engine calls each
// manager serially before entering its commit or propagation phases.
func WithSubmitFilters(ctx context.Context, topics []string, registry *sidecar.Registry) context.Context {
	var pending map[string]int
	for _, topic := range topics {
		if registry.AdmissionBound(ctx, topic) {
			if pending == nil {
				pending = make(map[string]int)
			}
			pending[topic]++
		}
	}
	if pending == nil {
		return ctx
	}
	return context.WithValue(ctx, submitFiltersKey{}, &submitFilters{pending: pending})
}

func networkCheckAfterFilters(ctx context.Context, txid *chainhash.Hash, check func() error) error {
	filters, _ := ctx.Value(submitFiltersKey{}).(*submitFilters)
	if filters == nil || len(filters.pending) == 0 {
		return runNetworkCheck(ctx, txid, check)
	}
	if filters.check == nil {
		filters.check = func() error { return runNetworkCheck(ctx, txid, check) }
	}
	return nil
}

// CompleteSubmitFilter also handles an already-applied topic which the engine
// skips. A failed filter returns before clearing its pending decision.
func CompleteSubmitFilter(ctx context.Context, topic string) error {
	filters, _ := ctx.Value(submitFiltersKey{}).(*submitFilters)
	if filters == nil || filters.pending[topic] == 0 {
		return nil
	}
	filters.pending[topic]--
	if filters.pending[topic] == 0 {
		delete(filters.pending, topic)
	}
	if len(filters.pending) == 0 && filters.check != nil {
		return filters.check()
	}
	return nil
}
