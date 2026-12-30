package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func submitTBootClaims(t *testing.T, _ string) error {
	dir := t.TempDir()
	tx := newIdentityTFixture(t).tx(t, 72, true)
	submitT3103Partial(t, dir, identityTTopic, tx, nil, false)
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	defer db.Close()
	head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	defer head.Close()
	store := storage.New(db)
	var bootClaim func() bool
	var before, during bool
	calls := 0
	point := identityTPoint(tx, 0)
	_, err = v3engine.New(&v3engine.Config{
		Storage: store, LookupDB: db, HeadersStore: head, HostingURL: "https://node.invalid",
		BeforeCompletionBoot: func(eng *engine.Engine) {
			bootClaim = store.BeginCompletionClaim(identityTTopic)
			before = bootClaim()
			eng.RegisterLookupService(submitTFake, &submitTAdmissionObserver{
				LookupService: &submitTLookup{topic: identityTTopic},
				topic:         identityTTopic, point: point,
				admit: func(context.Context, *engine.OutputAdmittedByTopic) error {
					calls++
					during = store.BeginCompletionClaim(identityTTopic)() || store.BeginCompletionClaim()()
					return nil
				},
			})
		},
	})
	require.NoError(t, err)
	return errors.Join(
		faultCheckRule("ER3", "claim was current before the sweep", !before),
		faultCheckRule("ER3", "claim was current during sweep replay", calls == 1 && !during),
		faultCheckRule("ER3", "boot snapshot was certified after counter load", !bootClaim()),
		faultCheckRule("ER3", "new claim was not current after counter load", store.BeginCompletionClaim(identityTTopic)() && store.BeginCompletionClaim()()),
	)
}
