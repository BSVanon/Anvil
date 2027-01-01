package lookups

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/passlife"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type identityVerifyReadDB struct {
	*leveldb.DB
	beforeGet func(string) error
	beforeHas func(string)
}

func (db identityVerifyReadDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if db.beforeGet != nil {
		if err := db.beforeGet(string(key)); err != nil {
			return nil, err
		}
	}
	return db.DB.Get(key, opts)
}

func (db identityVerifyReadDB) Has(key []byte, opts *opt.ReadOptions) (bool, error) {
	if db.beforeHas != nil {
		db.beforeHas(string(key))
	}
	return db.DB.Has(key, opts)
}

func TestIdentityVerifyStalledStorageReads(t *testing.T) {
	for _, fixture := range []struct {
		name     string
		legacy   bool
		lightGet int32
		sweep    bool
	}{
		{name: "exact-protection"},
		{name: "rewrite-protection", legacy: true},
		{name: "light-state", legacy: true, lightGet: 1},
		{name: "light-state-reread", legacy: true, lightGet: 2},
		{name: "reverse-sweep-state", lightGet: 1, sweep: true},
	} {
		for _, sameOutput := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/same=%t", fixture.name, sameOutput), func(t *testing.T) {
				f := NewIdentityServeFixture(t)
				f.BootLookup(t)
				tx, subject, certifier := IdentityServeCertificate(t, 129)
				op := f.Admit(t, tx, false)
				if fixture.legacy {
					f.LegacyRows(t, op, subject, certifier, false)
				}
				incoming := tx
				if !sameOutput {
					incoming, _, _ = IdentityServeCertificate(t, 131)
				}
				event, incomingPoint := identityEventPayload(t, incoming)
				beef, _ := writerBEEF(t, incoming)

				entered, release := make(chan struct{}), make(chan struct{})
				var reads atomic.Int32
				pause := func() {
					if reads.Add(1) == max(1, fixture.lightGet) {
						close(entered)
						<-release
					}
				}
				db := identityVerifyReadDB{DB: f.DB}
				if fixture.lightGet > 0 {
					db.beforeGet = func(key string) error {
						if key == "ovl3:"+writerIdentityTopic+":"+keySuffix(op) {
							pause()
						}
						return nil
					}
				} else {
					db.beforeHas = func(key string) {
						if key == "prot3:"+writerIdentityTopic+":"+keySuffix(op) {
							pause()
						}
					}
				}
				store := storage.NewForBoot(db)
				f.Service.writer.store = store
				result := make(chan error, 1)
				go func() {
					if fixture.sweep {
						_, err := f.Service.writer.sweepIdentityKey(t.Context(), identityReversePrefix, identityReversePrefix+keySuffix(op))
						result <- err
						return
					}
					_, err := f.Service.verifyIdentityPrimary(t.Context(), op, false, false, false, topics.CheckIdentityOutput)
					result <- err
				}()
				select {
				case err := <-result:
					// The first state read already supplies the revision-fenced
					// live state. A second read is no longer needed.
					require.EqualValues(t, 2, fixture.lightGet)
					require.NoError(t, err)
					require.EqualValues(t, 1, reads.Load())
					close(release)
					return
				case <-entered:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatal("verify did not reach the storage read")
				}

				admission := make(chan error, 1)
				go func() {
					if !sameOutput {
						err := store.InsertOutputs(t.Context(), writerIdentityTopic, &incomingPoint.Txid, []uint32{0}, nil, beef, nil)
						if err != nil {
							admission <- err
							return
						}
					}
					admission <- f.Service.OutputAdmittedByTopic(t.Context(), event)
				}()
				select {
				case err := <-admission:
					assert.NoError(t, err)
					close(release)
				case <-time.After(time.Second):
					t.Error("admission waited on a stalled verification read")
					close(release)
					require.NoError(t, <-admission)
				}
				require.NoError(t, <-result)
				require.Equal(t, identityRecordRules, writerRecord(t, f.Service.writer, incomingPoint).Rules)
			})
		}
	}
}

func TestIdentityVerifyScanReadFailure(t *testing.T) {
	for _, mode := range []string{"boot", "retry"} {
		t.Run(mode, func(t *testing.T) {
			f := NewIdentityServeFixture(t)
			s := f.Service
			tx, subject, certifier := IdentityServeCertificate(t, 132)
			var reads atomic.Int32
			var armed atomic.Bool
			s.writer.store = storage.NewForBoot(identityVerifyReadDB{DB: f.DB, beforeGet: func(key string) error {
				if armed.Load() && key == "beef3:"+tx.TxID().String() && reads.Add(1) == 1 {
					return errIdentityWriterTestIO
				}
				return nil
			}})
			f.Store = s.writer.store
			f.Store.LoadCompletionCounts(true, nil)
			op := f.Admit(t, tx, false)
			f.LegacyRows(t, op, subject, certifier, false)
			require.NoError(t, f.Store.SettleOwed(t.Context(), &overlay.AppliedTransaction{
				Topic: writerIdentityTopic, Txid: &op.Txid,
			}, false))
			require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
			s.RunIdentitySweeps(t.Context())

			assertIncomplete := func(t *testing.T) {
				t.Helper()
				status := s.IdentityIndexStatus()
				assert.Equal(t, "incomplete", status.Outcome)
				assert.Equal(t, 1, status.Transient)
				assert.False(t, s.IdentityIndexReady())
				_, err := f.DB.Get([]byte(identityConvertedKey), nil)
				assert.ErrorIs(t, err, leveldb.ErrNotFound)
			}
			if mode == "boot" {
				armed.Store(true)
				require.ErrorIs(t, s.RunIdentityConversion(t.Context()), storage.ErrRead)
				assertIncomplete(t)
			}
			armed.Store(true)

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.VerifyIdentityIndex(ctx, IdentityVerifyOptions{Backoff: passlife.Backoff{First: time.Second}})
				}()
				defer func() {
					cancel()
					<-done
				}()
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				if mode == "retry" {
					assertIncomplete(t)
					require.EqualValues(t, 1, reads.Load())
					time.Sleep(2 * time.Second)
					synctest.Wait()
				}
				require.True(t, s.IdentityIndexReady(), "%+v", s.IdentityIndexStatus())
				require.Equal(t, "complete", s.IdentityIndexStatus().Outcome)
				require.Zero(t, s.IdentityIndexStatus().Transient)
			})
		})
	}
}
