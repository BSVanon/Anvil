package v3engine

import (
	"context"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type notificationState struct {
	pending int
	started uint64
}

type countingCompleteLookup struct {
	countingLookup
	all   lookupguard.CompleteService
	topic string
	mu    sync.Mutex
	state map[string]notificationState
}

type lookupGeneration interface{ IndexGeneration() uint64 }

func (c *countingCompleteLookup) duringNotification(topic string, notify func() error) error {
	if topic != c.topic {
		return notify()
	}
	c.mu.Lock()
	state := c.state[topic]
	state.pending++
	if _, reportsMutations := c.inner.(lookupGeneration); !reportsMutations {
		state.started++
	}
	c.state[topic] = state
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		state := c.state[topic]
		state.pending--
		c.state[topic] = state
		c.mu.Unlock()
	}()
	return notify()
}

func (c *countingCompleteLookup) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	if payload == nil {
		return c.countingLookup.OutputAdmittedByTopic(ctx, nil)
	}
	return c.duringNotification(payload.Topic, func() error {
		return c.countingLookup.OutputAdmittedByTopic(ctx, payload)
	})
}

func (c *countingCompleteLookup) OutputSpent(ctx context.Context, payload *engine.OutputSpent) error {
	if payload == nil {
		return c.countingLookup.OutputSpent(ctx, nil)
	}
	return c.duringNotification(payload.Topic, func() error {
		return c.countingLookup.OutputSpent(ctx, payload)
	})
}

func (c *countingCompleteLookup) OutputNoLongerRetainedInHistory(ctx context.Context, point *transaction.Outpoint, topic string) error {
	return c.duringNotification(topic, func() error {
		return c.countingLookup.OutputNoLongerRetainedInHistory(ctx, point, topic)
	})
}

func (c *countingCompleteLookup) OutputEvicted(ctx context.Context, point *transaction.Outpoint) error {
	return c.duringNotification(c.topic, func() error {
		return c.countingLookup.OutputEvicted(ctx, point)
	})
}

func (c *countingCompleteLookup) notifications() notificationState {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.state[c.topic]
	if generation, ok := c.inner.(lookupGeneration); ok {
		state.started = generation.IndexGeneration()
	}
	return state
}

func (c *countingCompleteLookup) LookupAll(ctx context.Context, question *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	var source overlayctx.CompletionClaims
	if c.index != nil && c.index.store != nil {
		source = c.index.store
	}
	claim := overlayctx.BeginCompletionClaim(source, c.topic)
	before := c.notifications()
	formulas, total, settled, err := c.all.LookupAll(ctx, question)
	// Bracket snapshot selection. The start count also detects an admission
	// that began and finished while the snapshot was being read.
	return formulas, total, settled && c.topic != "" && before.pending == 0 && before == c.notifications() &&
		!c.index.incomplete(c.topic) && claim(), err
}

func (c *countingCompleteLookup) CompleteExact(question *lookup.LookupQuestion) bool {
	exact, ok := c.inner.(interface {
		CompleteExact(*lookup.LookupQuestion) bool
	})
	return ok && exact.CompleteExact(question)
}

type detachedCompleteLookup struct {
	detachedLookup
	complete *countingCompleteLookup
}

func (d detachedCompleteLookup) LookupAll(ctx context.Context, question *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	return d.complete.LookupAll(ctx, question)
}

func (d detachedCompleteLookup) CompleteExact(question *lookup.LookupQuestion) bool {
	return d.complete.CompleteExact(question)
}

func wrapLookup(name string, counted countingLookup) engine.LookupService {
	all, ok := counted.inner.(lookupguard.CompleteService)
	if !ok {
		return detachedLookup{inner: counted}
	}
	var topic string
	if name == topics.UMPLookupServiceName {
		topic = topics.UMPTopicName
	} else if declared, ok := counted.inner.(declaredLookup); ok {
		topic = declared.DeclaredManager()
	}
	complete := &countingCompleteLookup{
		countingLookup: counted,
		all:            all,
		topic:          topic,
		state:          make(map[string]notificationState),
	}
	return detachedCompleteLookup{detachedLookup{inner: complete}, complete}
}
