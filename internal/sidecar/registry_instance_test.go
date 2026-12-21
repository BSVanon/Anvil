package sidecar

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvalidInstanceDoesNotPoisonOtherCredentials(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	other := DefaultEntry("other", exampleUpstream)
	bad := DefaultEntry("bad", exampleUpstream)
	require.NoError(t, r.Add(other))
	require.NoError(t, r.Add(bad))
	key := reserveCredential(t, r, other)
	_, before, err := r.secrets.readStamped()
	require.NoError(t, err)
	other, _ = r.Get(other.Name)
	bad, _ = r.Get(bad.Name)
	damaged := bad
	damaged.credentialBound = false
	damaged.instance = damaged.instance[:31]
	writeHandEditedEntries(t, r, other, damaged)

	require.ErrorIs(t, r.load(t.Context(), false), errRegistry)
	require.Empty(t, r.List(), "invalid registry without bindings must pause forwarding")
	require.ErrorIs(t, r.Set(other), errRegistry)
	require.NoFileExists(t, keyIntentPath(r.path))
	restarted := New(dir, nil)
	require.ErrorIs(t, restarted.Load(), errRegistry)
	_, after, err := restarted.secrets.readStamped()
	require.NoError(t, err)
	require.Equal(t, before, after, "the rejected edit wrote credentials")

	writeHandEditedEntries(t, r, other, bad)
	require.NoError(t, restarted.Load())
	require.True(t, key == reserveCredential(t, restarted, other), "restart lost the healthy worker's key")
	other.Description = "updated"
	require.NoError(t, restarted.Set(other))
	require.True(t, key == reserveCredential(t, restarted, other), "Set changed the healthy worker's key")
}

func TestOpaqueInstanceRefusesSetAndReconcilesAfterCorrection(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	entry := DefaultEntry("legacy", exampleUpstream)
	key, err := r.secrets.Ensure(entry.Name)
	require.NoError(t, err)
	damaged := entry
	damaged.instance = "opaque"
	writeHandEditedEntries(t, r, damaged)
	require.ErrorIs(t, r.Set(entry), errRegistry)
	require.NoFileExists(t, keyIntentPath(r.path))
	require.NoError(t, r.load(t.Context(), false)) // Set already recorded this rejected snapshot.
	require.Empty(t, r.List())
	restarted := New(dir, nil)
	require.ErrorIs(t, restarted.Load(), errRegistry)

	writeHandEditedEntries(t, r, entry)
	require.NoError(t, r.load(t.Context(), false))
	require.NoError(t, restarted.Load())
	require.True(t, key == reserveCredential(t, restarted, entry), "legacy bare key did not survive correction")
	require.NoError(t, restarted.Remove(entry.Name))
	_, found := restarted.secrets.Secret(entry.Name)
	require.False(t, found)
}

func TestLegacyBareCredentialSurvivesSetTickAndRestart(t *testing.T) {
	for _, fixture := range []string{"plain", "with instance"} {
		t.Run(fixture, func(t *testing.T) {
			dir := t.TempDir()
			r := New(dir, nil)
			entry := DefaultEntry("legacy", exampleUpstream)
			if fixture == "with instance" {
				entry.instance = "0123456789abcdef0123456789abcdef"
			}
			key, err := r.secrets.Ensure(entry.Name)
			require.NoError(t, err)
			writeHandEditedEntries(t, r, entry)
			require.NoError(t, r.Load())
			require.True(t, key == reserveCredential(t, r, entry))
			entry.Description = "updated"
			require.NoError(t, r.Set(entry))
			require.True(t, key == reserveCredential(t, r, entry))
			require.NoError(t, r.load(t.Context(), false))
			require.True(t, key == reserveCredential(t, r, entry))
			r = New(dir, nil)
			require.NoError(t, r.Load())
			require.True(t, key == reserveCredential(t, r, entry))
			require.Empty(t, r.OperatorEntries()[0].CredentialStatus)
		})
	}
}
