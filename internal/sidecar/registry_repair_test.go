package sidecar

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestLostAddIntentReissuesCredentialBeforeActivation(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same registry"
		if restart {
			name = "fresh registry"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			r := New(dir, nil)
			r.SetBindingCatalog(BindingCatalog{AdmissionTopics: map[string]bool{"tm_new": true}})
			entry := DefaultEntry("worker", exampleUpstream)
			entry.AdmissionTopics = []string{"tm_new"}
			orphan := seedLegacyCredential(t, r, entry.Name)
			instance, err := randomHex(16)
			require.NoError(t, err)
			entry.instance, entry.credentialBound = instance, true
			require.NoError(t, writeEntries(r.path, []Entry{entry}))
			intent := keyIntentPath(r.path)
			require.NoError(t, os.Mkdir(intent, 0700))
			require.ErrorIs(t, r.Load(), stateError(StateMigration))
			require.True(t, r.AdmissionPaused("tm_new"))
			req := httptest.NewRequest(http.MethodGet, "/svc/worker/", nil)
			res, failure := r.Reserve(req, entry)
			require.Nil(t, res)
			require.Equal(t, "ERR_SIDECAR_UNAVAILABLE", failure.Code)
			require.NoError(t, os.Remove(intent))
			if restart {
				fresh := New(dir, nil)
				fresh.SetBindingCatalog(r.catalog)
				r = fresh
			}
			require.NoError(t, r.load(t.Context(), restart))
			require.False(t, r.AdmissionPaused("tm_new"))
			require.Equal(t, "credential reissued", r.OperatorEntries()[0].CredentialStatus)
			current, ok := r.Get(entry.Name)
			require.True(t, ok)
			r.services[entry.Name].status.Healthy = true
			res, failure = r.Reserve(req, current)
			require.Nil(t, failure)
			require.True(t, res.secret != orphan, "forwarding used the orphan credential")
			defer res.Release()
			require.NoError(t, r.Load())
			key, ok := r.secrets.Secret(entry.Name)
			require.True(t, ok && key == res.secret, "reload changed the reissued credential")
		})
	}
}

func TestLegacyRegistrationRetainsExistingCredential(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("legacy", exampleUpstream)
	var err error
	entry.instance, err = randomHex(16)
	require.NoError(t, err)
	key := seedLegacyCredential(t, r, entry.Name)
	require.NoError(t, writeEntries(r.path, []Entry{entry}))
	require.NoError(t, r.Load())
	actual, ok := r.secrets.forEntry(entry)
	require.True(t, ok && actual == key)
	require.Empty(t, r.OperatorEntries()[0].CredentialStatus)
}

func TestCommittedAddReadbackRestoresPendingTopic(t *testing.T) {
	for _, fault := range []string{"unreadable", "missing"} {
		t.Run(fault, func(t *testing.T) {
			r := New(t.TempDir(), nil)
			r.SetBindingCatalog(BindingCatalog{AdmissionTopics: map[string]bool{"tm_old": true, "tm_new": true}})
			first := DefaultEntry("first", exampleUpstream)
			first.AdmissionTopics = []string{"tm_old"}
			require.NoError(t, r.Add(first))
			require.True(t, r.HasAdmissionBinding("tm_old"))
			require.False(t, r.AdmissionPaused("tm_old"))
			second := DefaultEntry("second", exampleUpstream)
			second.AdmissionTopics = []string{"tm_new"}
			path := statePath(r.path)
			held := path + ".held"
			r.AfterRegistryWriteForTest(func() {
				require.NoError(t, os.Rename(path, held))
				if fault == "unreadable" {
					require.NoError(t, os.Symlink(held, path))
				}
			})
			require.ErrorIs(t, r.Add(second), ErrRepairPending)
			require.True(t, r.AdmissionPaused("tm_old"))
			require.FileExists(t, held)
			tx := overlaytest.FundingTx()
			beef, err := transaction.NewBeefFromTransaction(tx)
			require.NoError(t, err)
			for range 2 {
				require.True(t, r.AdmissionPaused("tm_new"))
				out, err := r.AdmitOutputs(t.Context(), "tm_new", beef, tx.TxID(), []uint32{0})
				require.ErrorIs(t, err, ErrFilterUnavailable)
				require.Empty(t, out)
				require.Error(t, r.Load())
			}
			require.NoError(t, os.Rename(held, path))
			require.NoError(t, r.Load())
			require.False(t, r.AdmissionPaused("tm_new"))
			require.NoFileExists(t, keyIntentPath(r.path))
		})
	}
}

func TestMissingUnboundRegistryReadbackIsRepairPending(t *testing.T) {
	r := New(t.TempDir(), nil)
	require.NoError(t, r.Add(DefaultEntry("worker", exampleUpstream)))
	entry, ok := r.Get("worker")
	require.True(t, ok)
	path := statePath(r.path)
	held := path + ".held"
	r.AfterRegistryWriteForTest(func() { require.NoError(t, os.Rename(path, held)) })
	entry.Description = "committed"
	require.ErrorIs(t, r.Set(entry), ErrRepairPending)
	require.Error(t, r.Load())
	require.True(t, r.pending)
	require.NoError(t, os.Rename(held, path))
	require.NoError(t, r.Load())
	require.False(t, r.pending)
}
