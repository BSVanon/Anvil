package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

// A publish counts a transaction as sent only on a bound acceptance, and
// as refused only on a bound REJECTED or a refusal error; any other answer
// leaves it pending and is tried again.
func TestBroadcastJournalSeparatesRefusalFromAmbiguity(t *testing.T) {
	tx := chainBTransaction(t, []byte("payload"), "application/octet-stream", "binary", "part.zst.001")
	txid := tx.TxID().String()
	ef := tx.Bytes()
	digest := sha256.Sum256(ef)
	type answer struct {
		resp *txrelay.ARCResponse
		err  error
	}
	bound := func(status string) answer { return answer{resp: &txrelay.ARCResponse{TxID: txid, Status: status}} }
	for _, c := range []struct {
		name      string
		answers   []answer
		wantCalls int
		wantErr   string // "" means accepted
		wantState string
	}{
		{"non-final then accepted", []answer{bound("STORED"), bound("SEEN_ON_NETWORK")}, 2, "", "accepted"},
		{"mined", []answer{bound("MINED")}, 1, "", "accepted"},
		{"never final", []answer{bound("UNKNOWN"), bound("STORED"), bound("UNKNOWN")}, 3, "remained ambiguous (last answer: status \"UNKNOWN\"", "pending"},
		{"errors", []answer{{err: errors.New("timeout")}, {err: errors.New("timeout")}, {err: errors.New("HTTP 503")}}, 3, "remained ambiguous (last answer:", "pending"},
		{"REJECTED for another txid", []answer{{resp: &txrelay.ARCResponse{TxID: strings.Repeat("2", 64), Status: "REJECTED"}}, bound("SEEN_ON_NETWORK")}, 2, "", "accepted"},
		{"bound REJECTED", []answer{bound("REJECTED")}, 1, "refused", "pending"},
		{"refusal error", []answer{{err: &txrelay.ARCHTTPError{StatusCode: 465}}}, 1, "refused", "pending"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			sidecars := filepath.Join(dir, publishSidecarDirectory)
			if err := os.Mkdir(sidecars, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sidecarPath(sidecars, txid), ef, 0600); err != nil {
				t.Fatal(err)
			}
			journal := &publishJournal{Version: publishJournalVersion, Transactions: []journalTransaction{{Kind: "part", Name: "part 1", Txid: txid, State: "pending", SidecarSHA256: hex.EncodeToString(digest[:]), SidecarSize: int64(len(ef))}}}
			calls := 0
			submit := func(context.Context, []byte) (*txrelay.ARCResponse, error) {
				a := c.answers[calls]
				calls++
				return a.resp, a.err
			}
			err := broadcastJournal(context.Background(), filepath.Join(dir, "journal.json"), sidecars, journal, []byte("test mac key"), newJournalStorage(), submit, 0)
			if c.wantErr == "" && err != nil {
				t.Fatalf("err = %v, want accepted", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
			}
			if c.wantErr != "refused" && err != nil && strings.Contains(err.Error(), "refused") {
				t.Fatalf("an ambiguous answer was reported as a refusal: %v", err)
			}
			if calls != c.wantCalls || journal.Transactions[0].State != c.wantState {
				t.Fatalf("calls = %d, state = %q; want %d, %q", calls, journal.Transactions[0].State, c.wantCalls, c.wantState)
			}
		})
	}
}
