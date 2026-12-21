package sidecar

import (
	"crypto/sha256"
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
			orphan, err := r.secrets.Ensure(entry.Name)
			require.NoError(t, err)
			original, digest := commitTestAdd(t, r, entry)
			intent := keyIntentPath(r.path)
			require.NoError(t, os.Remove(intent))
			require.NoError(t, os.Mkdir(intent, 0700))
			require.ErrorIs(t, r.finishMutation(t.Context(), original, digest, nil, nil), ErrRepairPending)
			require.True(t, r.AdmissionPaused("tm_new"))
			req := httptest.NewRequest(http.MethodGet, "/svc/worker/", nil)
			current, ok := r.Get(entry.Name)
			require.True(t, ok)
			r.services[entry.Name].status.Healthy = true
			res, failure := r.Reserve(req, current)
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
			current, ok = r.Get(entry.Name)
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
	key, err := r.secrets.Ensure(entry.Name)
	require.NoError(t, err)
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
			original, digest := commitTestAdd(t, r, second)
			held := r.path + ".held"
			require.NoError(t, os.Rename(r.path, held))
			if fault == "unreadable" {
				require.NoError(t, os.Symlink(held, r.path))
			}
			require.ErrorIs(t, r.finishMutation(t.Context(), original, digest, nil, nil), ErrRepairPending)
			require.True(t, r.AdmissionPaused("tm_old"))
			require.FileExists(t, keyIntentPath(r.path))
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
			require.NoError(t, os.Rename(held, r.path))
			require.NoError(t, r.Load())
			require.False(t, r.AdmissionPaused("tm_new"))
			require.NoFileExists(t, keyIntentPath(r.path))
		})
	}
}

func TestMissingUnboundRegistryReadbackIsRepairPending(t *testing.T) {
	r := New(t.TempDir(), nil)
	require.NoError(t, r.Add(DefaultEntry("worker", exampleUpstream)))
	entries, original, err := r.read()
	require.NoError(t, err)
	entries[0].Description = "committed"
	data, err := encodeEntries(entries)
	require.NoError(t, err)
	require.NoError(t, writeSidecarJSON(r.path, data))
	require.NoError(t, os.Remove(r.path))
	require.ErrorIs(t, r.finishMutation(t.Context(), original, sha256.Sum256(data), nil, nil), ErrRepairPending)
	require.Error(t, r.Load())
	require.True(t, r.pending)
	require.NoError(t, writeSidecarJSON(r.path, data))
	require.NoError(t, r.Load())
	require.False(t, r.pending)
}

// Use the real Add encoding, then place the target registry at the point
// immediately after its rename but before readback or credential repair.
func commitTestAdd(t *testing.T, r *Registry, entry Entry) (fileStamp, [sha256.Size]byte) {
	t.Helper()
	staged := New(t.TempDir(), nil)
	staged.SetBindingCatalog(r.catalog)
	require.NoError(t, staged.Add(entry))
	entry, ok := staged.Get(entry.Name)
	require.True(t, ok)
	key, ok := staged.secrets.Secret(entry.Name)
	require.True(t, ok)
	entries, original, err := r.read()
	require.NoError(t, err)
	entries = append(entries, entry)
	names := decisionBindingNames(entries)
	intent := keyIntent{Name: entry.Name, Instance: entry.instance, Secret: key, Bindings: &names}
	require.NoError(t, writeJSON(keyIntentPath(r.path), intent))
	data, err := encodeEntries(entries)
	require.NoError(t, err)
	require.NoError(t, writeSidecarJSON(r.path, data))
	return original, sha256.Sum256(data)
}
