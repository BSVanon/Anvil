package v3engine

import (
	"context"
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/stretchr/testify/require"
)

type identityCompletePolicyFixture struct{ *lookups.IdentityLookupService }

func (identityCompletePolicyFixture) LookupAll(context.Context, *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	return nil, 0, false, lookupguard.ErrCompleteUnsupported
}

func TestIdentityLookupWrappedPagePolicy(t *testing.T) {
	var raw *lookups.IdentityLookupService
	eng, _ := newTestEngineWith(t, func(cfg *Config) {
		var err error
		raw, err = lookups.NewIdentityLookupService(cfg.Storage, cfg.LookupDB)
		require.NoError(t, err)
		cfg.IdentityLookup = raw
	})
	service, ok := eng.GetLookupService(topics.IdentityLookupServiceName)
	require.True(t, ok)
	assertPolicy := func(t *testing.T, outer engine.LookupService) {
		t.Helper()
		hydration, declares := outer.(interface{ LookupHydration() (string, bool) })
		require.True(t, declares, "the outermost service forwards hydration")
		topic, unspent := hydration.LookupHydration()
		require.Equal(t, topics.IdentityTopicName, topic)
		require.True(t, unspent)
		method := reflect.ValueOf(outer).MethodByName("LookupPageCheck")
		require.True(t, method.IsValid(), "the outermost service forwards the terminal check")
		require.False(t, method.Call(nil)[0].IsNil())
	}
	t.Run("daemon", func(t *testing.T) {
		assertPolicy(t, service)
	})
	t.Run("completeness-wrapper", func(t *testing.T) {
		counted := countingLookup{inner: identityCompletePolicyFixture{raw}}
		outer := wrapLookup(topics.IdentityLookupServiceName, counted)
		require.Implements(t, (*lookupguard.CompleteService)(nil), outer)
		assertPolicy(t, outer)
	})
}
