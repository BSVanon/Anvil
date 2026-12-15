package beefnorm

import (
	"bytes"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm/beefnormtest"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestParseSubjectMatchesAtomicSelection(t *testing.T) {
	body, _, _, unrelated, _ := ts210(t)
	want, err := Parse(beefnormtest.Atomic(unrelated[1], body[36:]))
	if err != nil {
		t.Fatalf("parse explicit atomic fixture: %v", err)
	}
	got, err := ParseSubject(body, *unrelated[1].TxID())
	if err != nil {
		t.Fatalf("ParseSubject: %v", err)
	}
	gotBytes, gotErr := got.Beef.Bytes()
	wantBytes, wantErr := want.Beef.Bytes()
	if gotErr != nil || wantErr != nil || !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("selected graph differs from Atomic BEEF: gotErr=%v wantErr=%v", gotErr, wantErr)
	}
	if !got.Subject.IsEqual(want.Subject) || got.Changed != want.Changed || got.Format != want.Format {
		t.Fatalf("selected metadata = subject %s changed %v format %x; want %s %v %x",
			got.Subject, got.Changed, got.Format, want.Subject, want.Changed, want.Format)
	}
}

func TestParseSubjectFallsBackWhenRequestedTransactionIsMissing(t *testing.T) {
	body, _, _, _, _ := ts210(t)
	want, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	missing := chainhash.DoubleHashH([]byte("missing stored subject"))
	got, err := ParseSubject(body, missing)
	if err != nil {
		t.Fatalf("ParseSubject fallback: %v", err)
	}
	gotBytes, gotErr := got.Beef.Bytes()
	wantBytes, wantErr := want.Beef.Bytes()
	if gotErr != nil || wantErr != nil || !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("fallback differs from Parse: gotErr=%v wantErr=%v", gotErr, wantErr)
	}
	if !got.Subject.IsEqual(want.Subject) || got.Changed != want.Changed || got.Format != want.Format {
		t.Fatalf("fallback metadata = subject %s changed %v format %x; want %s %v %x",
			got.Subject, got.Changed, got.Format, want.Subject, want.Changed, want.Format)
	}
}
