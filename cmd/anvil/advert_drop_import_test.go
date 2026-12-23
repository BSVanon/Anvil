package main

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

var errBuildReached = errors.New("fixture build reached")

// unrelatedMintArgs gives the fixture mint the output its change index names.
var unrelatedMintArgs = sdk.CreateActionArgs{Outputs: []sdk.CreateActionOutput{{LockingScript: []byte{script.OpTRUE}, Satoshis: 1}}}

// importLegacyAdvert boots with one unadmitted v3.10.1 SHIP entry.
func importLegacyAdvert(t *testing.T, decodable bool) (*retentionFixture, *automaticAdverts, string) {
	t.Helper()
	f := newRetentionFixture(t, true)
	f.boot(0)
	tagged, txid := mintBeef(t, 1)
	if decodable {
		var err error
		tagged, err = f.adv.CreateAdvertisements([]*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_imported"}})
		if err != nil {
			t.Fatal(err)
		}
		_, _, id, err := transaction.ParseBeef(tagged.Beef)
		if err != nil {
			t.Fatal(err)
		}
		txid = id.String()
	}
	writeLegacyPublicationFixture(t, f.root, tagged, overlay.ProtocolSHIP, []string{"https://tracker.example"}, time.Now())
	a := f.chosenActions()
	entries := automaticTestEntries(t, a)
	if len(entries) != 1 || entries[0].Kind != nodepost.LegacyDelivery || entries[0].LocalAdmitted ||
		entries[0].LegacyNamesUnavailable() == decodable {
		t.Fatalf("fixture import: %+v", entries)
	}
	return f, a, txid
}

// requestUnrelated asks for a withdrawal and then a mint for an unrelated name.
func requestUnrelated(t *testing.T, f *retentionFixture, a *automaticAdverts) (withdrawBuilt, mintBuilt bool) {
	t.Helper()
	names, topics := []string{"tm_unrelated"}, []string{"tm_ship"}
	_, err := a.Withdraw(t.Context(), names, topics, func(func([]byte) error) (overlay.TaggedBEEF, error) {
		withdrawBuilt = true
		return overlay.TaggedBEEF{}, errBuildReached
	})
	if withdrawBuilt != errors.Is(err, errBuildReached) || !withdrawBuilt && !errors.Is(err, nodepost.ErrPending) {
		t.Fatalf("withdrawal returned %v, built %v", err, withdrawBuilt)
	}
	before := f.wallet.mints
	_, err = a.Mint(t.Context(), names, topics, unrelatedMintArgs)
	mintBuilt = f.wallet.mints > before
	if !mintBuilt && !errors.Is(err, nodepost.ErrPending) {
		t.Fatalf("refused mint returned %v", err)
	}
	return withdrawBuilt, mintBuilt
}

func TestDecodableImportBlocksOnlyItsNames(t *testing.T) {
	f, a, txid := importLegacyAdvert(t, true)
	before := f.wallet.mints
	if _, err := a.Mint(t.Context(), []string{"tm_imported"}, []string{"tm_ship"}, unrelatedMintArgs); !errors.Is(err, nodepost.ErrPending) || f.wallet.mints != before {
		t.Fatalf("import did not cover its own name: %v, mints %d", err, f.wallet.mints-before)
	}
	if withdraw, mint := requestUnrelated(t, f, a); !withdraw || !mint {
		t.Fatalf("decodable import blocked unrelated work: withdrawal built %v, mint built %v", withdraw, mint)
	}
	err := runAdvertCommand([]string{"drop-import", txid, "-config", nodePostTestConfig(t, f.root)}, new(bytes.Buffer), new(bytes.Buffer), nil)
	if !errors.Is(err, nodepost.ErrImportNotHeld) {
		t.Fatalf("drop-import accepted a readable import: %v", err)
	}
}

func TestUndecodableImportBlocksUntilDropped(t *testing.T) {
	f, a, txid := importLegacyAdvert(t, false)
	if withdraw, mint := requestUnrelated(t, f, a); withdraw || mint {
		t.Fatalf("unreadable import did not block: withdrawal built %v, mint built %v", withdraw, mint)
	}
	rows := a.poster.DoctorUnknownTip()
	i := slices.IndexFunc(rows, func(r doctor.Result) bool { return r.Code == "legacy_advert_names_unavailable" })
	if i < 0 || rows[i].Fields["txid"] != txid {
		t.Fatalf("doctor rows = %+v", rows)
	}
	row, ok := doctor.SanitizeResult(rows[i])
	if !ok || row.Status != doctor.StatusWarn || !strings.Contains(row.Summary, txid) ||
		!strings.Contains(row.Summary, "anvil advert drop-import "+txid) {
		t.Fatalf("doctor row lacks the txid or recovery: %+v", row)
	}

	config := nodePostTestConfig(t, f.root)
	lock, err := nodepost.LockDataDir(f.root)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = runAdvertCommand([]string{"drop-import", txid, "-config", config}, &out, new(bytes.Buffer), nil)
	lock.Close()
	if !errors.Is(err, nodepost.ErrDaemonRunning) || out.Len() != 0 || len(automaticTestEntries(t, a)) != 1 {
		t.Fatalf("drop-import ran beside the daemon: %v, output %q", err, out.String())
	}
	if err := runAdvertCommand([]string{"drop-import", txid, "-config", config}, &out, new(bytes.Buffer), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Imported advertisement "+txid) || !strings.Contains(out.String(), "tm_ship") ||
		!strings.Contains(out.String(), "https://tracker.example") || nodepost.HasPostingState(f.root) {
		t.Fatalf("drop-import output %q", out.String())
	}
	if withdraw, mint := requestUnrelated(t, f, a); !withdraw || !mint {
		t.Fatalf("work stayed blocked after drop-import: withdrawal built %v, mint built %v", withdraw, mint)
	}
}
