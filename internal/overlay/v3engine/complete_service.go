package v3engine

import (
	"context"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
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

func (c *countingCompleteLookup) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	if payload == nil {
		return c.countingLookup.OutputAdmittedByTopic(ctx, nil)
	}
	topic := payload.Topic
	c.mu.Lock()
	state := c.state[topic]
	state.pending++
	state.started++
	c.state[topic] = state
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		state := c.state[topic]
		state.pending--
		c.state[topic] = state
		c.mu.Unlock()
	}()
	return c.countingLookup.OutputAdmittedByTopic(ctx, payload)
}

func (c *countingCompleteLookup) notifications() notificationState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state[c.topic]
}

func (c *countingCompleteLookup) LookupAll(ctx context.Context, question *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	before := c.notifications()
	formulas, total, settled, err := c.all.LookupAll(ctx, question)
	// Bracket snapshot selection. The start count also detects an admission
	// that began and finished while the snapshot was being read.
	return formulas, total, settled && c.topic != "" && before.pending == 0 && before == c.notifications() &&
		!c.index.incomplete(c.topic), err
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
