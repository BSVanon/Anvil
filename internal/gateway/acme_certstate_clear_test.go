package gateway

// A recorded issuance error stops describing a domain once a certificate
// for it is stored (Cache.Put) or present with a NotBefore after the note.

import (
	"context"
	"os"
	"testing"
	"time"
)

// writeNoteAt writes domain's "+lasterror" note with an explicit timestamp,
// in the exact shape RecordIssuanceError writes.
func writeNoteAt(t *testing.T, c *Cache, domain string, at time.Time, text string) {
	t.Helper()
	path, err := errorNotePath(string(c.dir), domain)
	if err != nil {
		t.Fatal(err)
	}
	note := at.UTC().Format(time.RFC3339) + " " + text + "\n"
	if err := os.WriteFile(path, []byte(note), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPut_CertificateClearsIssuanceError(t *testing.T) {
	const domain = "clears.example.org"
	ctx := context.Background()
	cache := NewCache(t.TempDir(), nil, nil, nil, nil)

	cache.RecordIssuanceError(domain, "acme: transient failure")
	if got := cache.SiteCertState(ctx, domain).LastError; got == "" {
		t.Fatal("LastError empty right after RecordIssuanceError")
	}

	if err := cache.Put(ctx, domain, generateTestCertBlob(t, domain)); err != nil {
		t.Fatal(err)
	}
	state := cache.SiteCertState(ctx, domain)
	if !state.Present {
		t.Fatal("Present = false after the certificate was stored")
	}
	if state.LastError != "" {
		t.Fatalf("LastError = %q after a successful issuance, want empty", state.LastError)
	}
	path, err := errorNotePath(string(cache.dir), domain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("note file still present after Put (stat err = %v)", err)
	}
}

func TestPut_OtherKeysLeaveTheNote(t *testing.T) {
	const domain = "keeps.example.org"
	ctx := context.Background()
	cache := NewCache(t.TempDir(), nil, nil, nil, nil)
	cache.RecordIssuanceError(domain, "acme: transient failure")

	for _, key := range []string{domain + "+token", "tok+http-01", "acme_account+key", "other.example.org"} {
		if err := cache.Put(ctx, key, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if got := cache.SiteCertState(ctx, domain).LastError; got == "" {
		t.Fatal("note was cleared by a Put that stored no certificate for the domain")
	}
}

func TestSiteCertState_ErrorAfterSuccessStillShows(t *testing.T) {
	const domain = "again.example.org"
	ctx := context.Background()
	cache := NewCache(t.TempDir(), nil, nil, nil, nil)

	if err := cache.Put(ctx, domain, generateTestCertBlob(t, domain)); err != nil {
		t.Fatal(err)
	}
	cache.RecordIssuanceError(domain, "acme: renewal failed later")
	if got := cache.SiteCertState(ctx, domain).LastError; got == "" {
		t.Fatal("an error recorded after the success was hidden")
	}
}

// A certificate that arrives without Put (replicated from a peer, or a
// data dir older than the note) hides only a note older than its NotBefore.
func TestSiteCertState_NoteOlderThanCertificateIsIgnored(t *testing.T) {
	const domain = "peer.example.org"
	ctx := context.Background()
	cache := NewCache(t.TempDir(), nil, nil, nil, nil)

	// generateTestCertBlob's NotBefore is one hour ago.
	writeNoteAt(t, cache, domain, time.Now().Add(-2*time.Hour), "acme: old failure")
	if err := cache.dir.Put(ctx, domain, generateTestCertBlob(t, domain)); err != nil {
		t.Fatal(err)
	}
	state := cache.SiteCertState(ctx, domain)
	if !state.Present {
		t.Fatal("Present = false for the replicated certificate")
	}
	if state.LastError != "" {
		t.Fatalf("LastError = %q for a note older than the certificate, want empty", state.LastError)
	}

	writeNoteAt(t, cache, domain, time.Now().Add(-30*time.Minute), "acme: failure after the certificate")
	if got := cache.SiteCertState(ctx, domain).LastError; got == "" {
		t.Fatal("a note newer than the certificate's NotBefore was hidden")
	}
}

func TestSiteCertState_NoteWithoutCertificateAlwaysShows(t *testing.T) {
	const domain = "none.example.org"
	cache := NewCache(t.TempDir(), nil, nil, nil, nil)
	writeNoteAt(t, cache, domain, time.Now().Add(-100*24*time.Hour), "acme: very old failure")
	if got := cache.SiteCertState(context.Background(), domain).LastError; got == "" {
		t.Fatal("an old note was hidden although no certificate is present")
	}
}
