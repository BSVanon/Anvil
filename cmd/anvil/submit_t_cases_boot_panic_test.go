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
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func submitTBootPanic(t *testing.T, _ string) error {
	submitTSetup(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "overlay")
	tx := submitTTx(t, 2300)
	tx.AddOutput(submitTOutput(900, script.OpTRUE))
	first, second := identityTPoint(tx, 0), identityTPoint(tx, 1)
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	seedErr := storage.New(db).InsertOutputs(t.Context(), submitTX, tx.TxID(), []uint32{0, 1}, nil, beef, nil)
	require.NoError(t, db.Close())
	require.NoError(t, seedErr)

	type bootResult struct {
		err       error
		panicRuns int
		sibling   bool
		owed      bool
	}
	run := func(panicOnAdmission bool) bootResult {
		result := make(chan bootResult, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			outcome := bootResult{}
			outcome.err = func() error {
				db, err := leveldb.OpenFile(path, nil)
				if err != nil {
					return err
				}
				defer db.Close()
				head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
				if err != nil {
					return err
				}
				defer head.Close()
				store := storage.New(db)
				sibling := &submitTLookup{topic: submitTX, target: second, rows: make(map[transaction.Outpoint]struct{})}
				_, err = v3engine.New(&v3engine.Config{
					Storage: store, LookupDB: db, HeadersStore: head, HostingURL: "https://node.invalid",
					BeforeCompletionBoot: func(eng *engine.Engine) {
						eng.RegisterLookupService(submitTFake, sibling)
						eng.RegisterLookupService("ls_submit_boot_probe", &submitTAdmissionObserver{
							LookupService: &submitTLookup{topic: submitTX, target: first, rows: make(map[transaction.Outpoint]struct{})},
							topic:         submitTX, point: first,
							admit: func(context.Context, *engine.OutputAdmittedByTopic) error {
								if panicOnAdmission {
									outcome.panicRuns++
									panic("boot callback fixture")
								}
								return nil
							},
						})
					},
				})
				if err != nil {
					return err
				}
				// A later vout proves replay progressed past the panic even
				// if the sibling ran first for the panicking vout.
				_, outcome.sibling = sibling.rows[second]
				outcome.owed, err = store.HasOwed(submitTX, tx.TxID())
				return err
			}()
			result <- outcome
		}()
		if err := faultAwait(t.Context(), done); err != nil {
			return bootResult{err: err}
		}
		return <-result
	}
	boot := run(true)
	if boot.err != nil {
		return faultCheckRule("ER9", "boot with a panicking callback did not finish: "+boot.err.Error(), false)
	}
	restart := run(false)
	return errors.Join(
		faultCheckRule("ER9", "the panicking boot callback did not run once", boot.panicRuns == 1),
		faultCheckRule("ER9", "boot failed to finish the sibling or lost the panicking callback's debt", boot.sibling && boot.owed),
		faultCheckRule("ER9", "restart did not finish the sibling and settle the debt", restart.err == nil && restart.sibling && !restart.owed),
	)
}
