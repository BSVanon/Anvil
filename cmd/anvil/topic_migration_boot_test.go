package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	migrationdata "github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migrationrun"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestTopicMigrationUpgradeBootAndRemovalStick(t *testing.T) {
	node := newAcceptanceNode(t, "topic-migration-upgrade")
	fixtures := seedPreMigrationRouteFixtures(t, node.dataDir)
	declaration := fixtures["offer"].declaration
	legacyKey, legacyValue := []byte("lk_dexswap:item:upgrade-fixture"), []byte("unchanged")
	directory, err := anviloverlay.NewDirectory(filepath.Join(node.dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	if err := directory.DB().Put(legacyKey, legacyValue, nil); err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}

	node.start(t)
	node.waitForReady(t)
	assertMigrationFiles(t, node.dataDir)
	assertMigrationRouteParity(t, node, fixtures)
	services := acceptanceGET(t, node, "/overlay/services", "")
	for _, fixture := range fixtures {
		if !strings.Contains(services, fixture.declaration.Service) || !strings.Contains(services, fixture.declaration.Manager) {
			t.Fatalf("declared compatibility service missing: %s", services)
		}
	}

	times := migrationFileTimes(t, node.dataDir)
	node.stop(t)
	namespaceBefore := migrationNamespaceBytes(t, node.dataDir, declaration.Manager)
	restartAcceptanceNode(t, node)
	if got := migrationFileTimes(t, node.dataDir); !sameMigrationTimes(times, got) {
		t.Fatalf("second boot rewrote declarations: before=%v after=%v", times, got)
	}
	node.stop(t)
	assertLegacyMigrationKey(t, node.dataDir, legacyKey, legacyValue)

	runTopicCLIAsRoot(t, "remove", "-config", node.configPath, declaration.Manager)
	restartAcceptanceNode(t, node)
	removedPath := filepath.Join(node.dataDir, "topics", declaration.Manager+".json")
	if _, err := os.Stat(removedPath); !os.IsNotExist(err) {
		t.Fatalf("removed declaration returned: %v", err)
	}
	if got := acceptanceGET(t, node, "/overlay/services", ""); strings.Contains(got, declaration.Service) {
		t.Fatalf("removed service is still registered: %s", got)
	}
	node.stop(t)
	if after := migrationNamespaceBytes(t, node.dataDir, declaration.Manager); !bytes.Equal(after, namespaceBefore) {
		t.Fatal("remove changed declared namespace before prune")
	}
}

func TestTopicMigrationFreshBootHasNoSeededTopics(t *testing.T) {
	node := newAcceptanceNode(t, "topic-migration-fresh")
	if err := os.RemoveAll(filepath.Join(node.dataDir, "overlay")); err != nil {
		t.Fatal(err)
	}
	node.start(t)
	node.waitForReady(t)
	if _, err := os.Stat(migrationrun.MarkerPath(node.dataDir)); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(node.dataDir, "topics"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("fresh boot installed %d declaration files", len(entries))
	}
	services := acceptanceGET(t, node, "/overlay/services", "")
	for _, forbidden := range []string{"ls_dex_swap", "ls_ordlock_listings", "ls_ordlock_buy_vaults"} {
		if strings.Contains(services, forbidden) {
			t.Fatalf("fresh boot registered %s: %s", forbidden, services)
		}
	}
}

func TestBootSkipsDamagedTradingTopicBEEF(t *testing.T) {
	node := newAcceptanceNode(t, "damaged-trading-topic")
	fixtures := seedPreMigrationRouteFixtures(t, node.dataDir)
	fixture := fixtures["offer"]
	directory, err := anviloverlay.NewDirectory(filepath.Join(node.dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	store := anvilstorage.New(directory.DB())
	tx := transaction.NewTransaction()
	tx.LockTime = 391
	locking := script.Script{script.OpTRUE}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(context.Background(), fixture.declaration.Manager, tx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	overlaytest.DamageStoredBEEFForTransaction(t, directory.DB(), tx.TxID())
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}

	node.start(t)
	node.waitForReady(t)
	if !node.statusOK() {
		t.Fatal("status endpoint did not return 200")
	}
	assertMigrationOfferRoutes(t, node, fixture)
	logs := node.output.String()
	if !strings.Contains(logs, "overlay GASP node-size backfill skipped unreadable records") || !strings.Contains(logs, "skipped_records=1") {
		t.Fatalf("missing damaged-record skip count:\n%s", lastLines(logs))
	}
}

func migrationRouteQuery(t testing.TB, node *bootNode, path, service string, query any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"service": service, "query": query})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := bootHTTPClient.Post("http://"+node.apiListen+path, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("query status=%d body=%s", resp.StatusCode, raw)
	}
	return raw
}

func assertMigrationFiles(t testing.TB, dataDir string) {
	t.Helper()
	if _, err := os.Stat(migrationrun.MarkerPath(dataDir)); err != nil {
		t.Fatal(err)
	}
	entries, err := migrationdata.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := migrationdata.FS.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		declaration, err := declared.Parse(data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "topics", declaration.Manager+".json")); err != nil {
			t.Fatal(err)
		}
	}
}

func migrationFileTimes(t testing.TB, dataDir string) map[string]time.Time {
	t.Helper()
	result := make(map[string]time.Time)
	entries, err := os.ReadDir(filepath.Join(dataDir, "topics"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		result[entry.Name()] = info.ModTime()
	}
	return result
}

func sameMigrationTimes(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for name, stamp := range a {
		if !stamp.Equal(b[name]) {
			return false
		}
	}
	return true
}

func migrationNamespaceBytes(t testing.TB, dataDir, manager string) []byte {
	t.Helper()
	directory, err := anviloverlay.NewDirectory(filepath.Join(dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	iter := directory.DB().NewIterator(util.BytesPrefix([]byte(v3engine.DeclaredManagerNamespace(manager))), nil)
	defer iter.Release()
	var result []byte
	for iter.Next() {
		result = append(result, iter.Key()...)
		result = append(result, iter.Value()...)
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return result
}

func assertLegacyMigrationKey(t testing.TB, dataDir string, key, want []byte) {
	t.Helper()
	directory, err := anviloverlay.NewDirectory(filepath.Join(dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	got, err := directory.DB().Get(key, nil)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("legacy key=%q err=%v, want %q", got, err, want)
	}
}
