package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func alterAdvertID(id string) string {
	digit := "0"
	if id[0] == '0' {
		digit = "1"
	}
	return digit + id[1:]
}

func TestAdvertRevokeIntegrityBlocksBeforeRecoveryAndReceipt(t *testing.T) {
	for _, mutation := range []string{"duplicate-txid", "changed-txid", "bad-checksum", "tracker-delivered", "unknown-field", "null-journal", "null-delivery"} {
		t.Run(mutation, func(t *testing.T) {
			f := newAdvertAdminFixture(t)
			outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
			other := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_other")
			failTracker := mutation == "tracker-delivered" || mutation == "unknown-field" || mutation == "null-delivery"
			deliveries := 0
			f.ops.Trackers = map[string][]string{"tm_ship": {"https://tracker.invalid"}}
			f.ops.Deliver = func(context.Context, overlay.TaggedBEEF, string) error {
				deliveries++
				if failTracker {
					return errors.New("tracker refused")
				}
				return nil
			}
			first := f.postOutpoint(t, outpoint)
			txid := f.wallet.signable.TxID().String()
			if pendingAdvertID(t, first.Code, first.Body.Bytes()) != txid {
				t.Fatal("wrong pending txid")
			}
			// The withdrawal publishes once it has settled: one delivery,
			// which a failing tracker refuses.
			settleAdvertEntries(t, f.ops.DataDir)
			if err := f.ops.RetryDelivery(t.Context(), ""); (err != nil) != failTracker {
				t.Fatalf("setup delivery: %v", err)
			}
			path := filepath.Join(f.ops.DataDir, publication.JournalFileName)
			good, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			bad := good
			switch mutation {
			case "duplicate-txid":
				bad = bytes.Replace(good, []byte(`"txid":`), []byte(`"txid":"`+txid+`","txid":`), 1)
			case "changed-txid":
				bad = bytes.Replace(good, []byte(txid), []byte(alterAdvertID(txid)), 1)
			case "bad-checksum":
				bad = bytes.Replace(good, []byte(`"checksum":"`), []byte(`"checksum":"0`), 1)
			case "tracker-delivered":
				bad = bytes.Replace(good, []byte(`"delivered":false`), []byte(`"delivered":true`), 1)
			case "unknown-field":
				bad = bytes.Replace(good, []byte(`"signed":`), []byte(`"beeg":`), 1)
			case "null-delivery":
				bad = bytes.Replace(good, []byte(`"delivered":false`), []byte(`"delivered":null`), 1)
			case "null-journal":
				bad = []byte(`null`)
			}
			if bytes.Equal(good, bad) {
				t.Fatal("mutation did not change the file")
			}
			if err := os.WriteFile(path, bad, 0600); err != nil {
				t.Fatal(err)
			}
			if err := f.ops.RecoverRevocation(t.Context()); err == nil {
				t.Error("startup accepted invalid withdrawal journal")
			}
			repeat := f.postOutpoint(t, outpoint)
			refused := f.postOutpoint(t, other)
			if refused.Code != http.StatusServiceUnavailable || !strings.Contains(refused.Body.String(), `"code":"ERR_ADVERT_UNAVAILABLE"`) ||
				!strings.Contains(refused.Body.String(), `"journal":"blocked"`) || f.wallet.createCalls != 1 {
				t.Fatalf("blocked journal accepted a disjoint selection: %d %s, actions %d", refused.Code, refused.Body, f.wallet.createCalls)
			}
			list := f.request(t, "GET", "/admin/adverts", "127.0.0.1:1", advertTestToken, nil)
			for _, response := range []struct {
				code int
				body string
			}{{repeat.Code, repeat.Body.String()}, {list.Code, list.Body.String()}} {
				if response.code != 503 || !strings.Contains(response.body, `"journal":"blocked"`) || strings.Contains(response.body, txid) {
					t.Errorf("invalid journal leaked receipts or missed alarm: %d %s", response.code, response.body)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(bad, after) || f.wallet.abortCalls != 0 || f.wallet.signCalls != 1 || deliveries != 1 {
				t.Fatalf("blocked journal performed side effects, read error %v, aborts %d, signs %d, deliveries %d",
					err, f.wallet.abortCalls, f.wallet.signCalls, deliveries)
			}
			failTracker = false
			if err := os.WriteFile(path, good, 0600); err != nil {
				t.Fatal(err)
			}
			if err := f.ops.RecoverRevocation(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertAdvertDone(t, f.ops.DataDir, txid)
			if f.wallet.abortCalls != 0 || f.wallet.createCalls != 1 || f.wallet.signCalls != 1 {
				t.Fatalf("recovery replaced the original action: create/sign/abort %d/%d/%d", f.wallet.createCalls, f.wallet.signCalls, f.wallet.abortCalls)
			}
			finished := f.postOutpoint(t, outpoint)
			if finished.Code != 200 || !strings.Contains(finished.Body.String(), txid) {
				t.Fatalf("restored journal did not resume its original withdrawal: %d %s", finished.Code, finished.Body)
			}
		})
	}
}
