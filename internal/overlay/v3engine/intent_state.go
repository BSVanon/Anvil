package v3engine

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"sync"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

var errAttemptBoundaryUnavailable = errors.New("v3engine: submit attempt boundary unavailable")

// intentCoordinator owns the live submit tokens for one canonical engine.
// Durable records use the token directly, so callbacks never infer ownership
// from a transaction, context identity, topic order, or script pointer.
type intentCoordinator struct {
	storage  engine.Storage
	services map[string]*declaredlookup.LookupService

	mu     sync.Mutex
	active map[declaredlookup.IntentToken]struct{}
}

func newIntentCoordinator(storage engine.Storage, services map[string]*declaredlookup.LookupService) *intentCoordinator {
	return &intentCoordinator{
		storage: storage, services: services,
		active: make(map[declaredlookup.IntentToken]struct{}),
	}
}

// begin creates and registers a unique token while holding the same lock used
// to check uniqueness, then installs it as an unexported context value.
func (c *intentCoordinator) begin(ctx context.Context) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		var token declaredlookup.IntentToken
		if _, err := cryptorand.Read(token[:]); err != nil {
			return nil, err
		}
		if _, collision := c.active[token]; collision {
			continue
		}
		c.active[token] = struct{}{}
		return declaredlookup.WithIntentToken(ctx, token), nil
	}
}

func (c *intentCoordinator) owns(token declaredlookup.IntentToken) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.active[token]
	return ok
}

func (c *intentCoordinator) recordStoredBytesRefusal(err error, fallbackTopics []string) {
	var full *declaredStorageFullError
	if errors.As(err, &full) {
		if service := c.services[full.topic]; service != nil {
			service.RecordStoredBytesRefusal()
		}
		return
	}
	// A caller-supplied manager can return the public sentinel directly. A
	// single submitted topic is still unambiguous; a multi-topic refusal is not.
	if len(fallbackTopics) == 1 {
		if service := c.services[fallbackTopics[0]]; service != nil {
			service.RecordStoredBytesRefusal()
		}
	}
}

// finish reconciles exactly the context's token and always retires its live
// registration. A panic in the canonical call still runs this from defer; the
// caller then re-panics naturally.
func (c *intentCoordinator) finish(ctx context.Context) error {
	token, ok := declaredlookup.IntentTokenFromContext(ctx)
	if !ok {
		return errAttemptBoundaryUnavailable
	}
	defer func() {
		c.mu.Lock()
		delete(c.active, token)
		c.mu.Unlock()
	}()
	return c.reconcile(token)
}

func (c *intentCoordinator) reconcile(token declaredlookup.IntentToken) error {
	var result error
	for manager, service := range c.services {
		manager, service := manager, service
		err := service.ReconcileAttempt(token, func(outpoint *transaction.Outpoint, removal bool) (bool, error) {
			output, findErr := c.storage.FindOutput(context.Background(), outpoint, &manager, nil, false)
			if errors.Is(findErr, engine.ErrNotFound) {
				return removal, nil
			}
			if findErr != nil {
				return true, findErr
			}
			if removal {
				return output == nil || output.Spent, nil
			}
			return output != nil, nil
		}, func() { markDeclaredDirty(manager, service) })
		result = errors.Join(result, err)
	}
	return result
}
