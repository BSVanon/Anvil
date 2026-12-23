package main

import (
	"context"
	"log/slog"
	"sync"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
)

type gaspTopicSizeReader interface {
	RebuiltTopicStoredSize(topic string) (anvilstorage.TopicSize, bool, error)
}

// gaspTopicQuotaGate remembers transition state across sync cycles so a full
// declared topic logs once when it starts skipping and once when it resumes.
type gaspTopicQuotaGate struct {
	store gaspTopicSizeReader
	quota int64

	mu       sync.Mutex
	skipping map[string]bool
}

func newGASPTopicQuotaGate(store gaspTopicSizeReader, quota int64) *gaspTopicQuotaGate {
	return &gaspTopicQuotaGate{store: store, quota: quota, skipping: make(map[string]bool)}
}

func (g *gaspTopicQuotaGate) skip(topic string, logger *slog.Logger) (bool, error) {
	if g == nil || g.store == nil || g.quota <= 0 {
		return false, nil
	}
	size, counted, err := g.store.RebuiltTopicStoredSize(topic)
	if err != nil || !counted {
		return false, err
	}
	full := size.Charged() >= uint64(g.quota)
	g.mu.Lock()
	wasSkipping := g.skipping[topic]
	if full {
		g.skipping[topic] = true
	} else {
		delete(g.skipping, topic)
	}
	g.mu.Unlock()
	if full && !wasSkipping {
		logger.Info("GASP sync skipping topic at stored-bytes quota", "topic", topic)
	} else if !full && wasSkipping {
		logger.Info("GASP sync resuming topic below stored-bytes quota", "topic", topic)
	}
	return full, nil
}

type gaspTopicQuotaGateKey struct{}

func withGASPTopicQuotaGate(ctx context.Context, gate *gaspTopicQuotaGate) context.Context {
	return context.WithValue(ctx, gaspTopicQuotaGateKey{}, gate)
}

func gaspTopicQuotaGateFrom(ctx context.Context) *gaspTopicQuotaGate {
	gate, _ := ctx.Value(gaspTopicQuotaGateKey{}).(*gaspTopicQuotaGate)
	return gate
}
