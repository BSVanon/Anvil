package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestTopicAcceptancePrunePreservesOtherTopicBytes(t *testing.T) {
	dataDir := t.TempDir()
	directory, err := anviloverlay.NewDirectory(filepath.Join(dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	store := anvilstorage.New(directory.DB())
	locking := script.Script{0x51}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &locking})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, topic := range []string{"tm_neutral", "tm_other"} {
		if err := store.InsertOutputs(context.Background(), topic, tx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range map[string][]byte{
		v3engine.DeclaredNamespace("tm_neutral", "old") + "\x00p:x": {1},
		v3engine.DeclaredNamespace("tm_other", "same") + "\x00p:x":  {2},
		"lk_uhrp:stable": {3},
	} {
		if err := directory.DB().Put([]byte(key), value, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := preservedTopicBytes(t, directory.DB())
	otherSeq, err := store.TopicSequence("tm_other")
	require.NoError(t, err)
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Node.DataDir = dataDir
	if err := runTopicOffline("prune", "tm_neutral", cfg, filepath.Join(dataDir, "topics")); err != nil {
		t.Fatal(err)
	}
	directory, err = anviloverlay.NewDirectory(filepath.Join(dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	iter := directory.DB().NewIterator(util.BytesPrefix([]byte(v3engine.DeclaredManagerNamespace("tm_neutral"))), nil)
	if iter.First() {
		t.Fatalf("pruned index remains: %q", iter.Key())
	}
	iter.Release()
	target := "tm_neutral"
	store = anvilstorage.New(directory.DB())
	if _, err := store.FindOutput(context.Background(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &target, nil, false); err != engine.ErrNotFound {
		t.Fatalf("pruned storage lookup = %v, want not found", err)
	}
	if got := preservedTopicBytes(t, directory.DB()); !reflect.DeepEqual(got, want) {
		t.Fatalf("unrelated bytes changed\n got=%x\nwant=%x", got, want)
	}
	// Any write to a txid advances the revision of every topic holding an
	// output of it, so pruning tm_neutral's output moves tm_other's revision.
	gotSeq, err := store.TopicSequence("tm_other")
	require.NoError(t, err)
	require.Greater(t, gotSeq, otherSeq, "tm_other revision did not advance")
	require.Zero(t, store.OwedCount(target), "pruned debt survived reopen")
	require.Equal(t, 1, store.OwedCount(), "unrelated topic debt changed")
	topicsDir := filepath.Join(dataDir, "topics")
	require.NoError(t, os.MkdirAll(topicsDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(topicsDir, target+".json"), []byte(acceptanceDeclaration("51")), 0600))
	head, err := headers.NewTestStore(filepath.Join(dataDir, "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	overlaytest.SeedFundingBlock(t, head)
	eng, err := v3engine.New(&v3engine.Config{Storage: store, LookupDB: directory.DB(), HeadersStore: head,
		DeclaredDir: topicsDir, BuiltinTopics: []string{}})
	require.NoError(t, err)
	atomic, err := beef.AtomicBytes(tx.TxID())
	require.NoError(t, err)
	steak, err := v3engine.Submit(t.Context(), eng, overlay.TaggedBEEF{Beef: atomic, Topics: []string{target}}, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	require.Equal(t, []uint32{0}, steak[target].OutputsToAdmit)
	require.Zero(t, store.OwedCount(target), "resubmission failed to clear its debt")
	require.NoError(t, store.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{Topic: "tm_other", Txid: tx.TxID()}))
	require.Zero(t, store.OwedCount())
}

func TestTopicPruneRefusesDanglingDeclarationSymlink(t *testing.T) {
	dataDir := t.TempDir()
	topicsDir := filepath.Join(dataDir, "topics")
	if err := os.Mkdir(topicsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dataDir, "missing.json"), filepath.Join(topicsDir, "tm_neutral.json")); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Node.DataDir = dataDir
	err := runTopicOffline("prune", "tm_neutral", cfg, topicsDir)
	if err == nil || err.Error() != "remove the declaration file before pruning" {
		t.Fatalf("prune with dangling declaration symlink = %v", err)
	}
}

func TestTopicAcceptanceCLIAdminParity(t *testing.T) {
	declaration := acceptanceDeclaration("51")
	source := filepath.Join(t.TempDir(), "declaration.json")
	if err := os.WriteFile(source, []byte(declaration), 0o640); err != nil {
		t.Fatal(err)
	}
	cliData, cliConfig := acceptanceConfig(t)
	apiData, _ := acceptanceConfig(t)
	runTopicCLIAsRoot(t, "add", "-config", cliConfig, source)
	empty := operations.State{Loaded: make([]operations.Entry, 0), Refused: make([]operations.Refusal, 0)}
	srv := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{
		TopicDir: filepath.Join(apiData, "topics"), TopicReserved: v3engine.ReservedTopicNames(), TopicBoot: empty, TopicsEnabled: true,
	}})
	defer srv.Close()
	put := topicAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", declaration)
	if put.Code != http.StatusOK {
		t.Fatalf("admin PUT = %d %s", put.Code, put.Body.String())
	}
	cliBytes, err := os.ReadFile(filepath.Join(cliData, "topics", "tm_neutral.json"))
	if err != nil {
		t.Fatal(err)
	}
	apiBytes, err := os.ReadFile(filepath.Join(apiData, "topics", "tm_neutral.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cliBytes, apiBytes) {
		t.Fatal("CLI and admin wrote different declaration bytes")
	}
	cliState := operations.List(filepath.Join(cliData, "topics"), v3engine.ReservedTopicNames())
	get := topicAdminRequest(srv, http.MethodGet, "/admin/topics", "token", "")
	var response struct {
		OnDisk operations.State `json:"on_disk"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &response); err != nil || !reflect.DeepEqual(response.OnDisk, cliState) {
		t.Fatalf("admin on_disk=%+v CLI=%+v error=%v", response.OnDisk, cliState, err)
	}
	bad := strings.Replace(declaration, `"manager":"tm_neutral"`, `"manager":"bad"`, 1)
	_, _, cliErr := operations.Check([]byte(bad), filepath.Join(cliData, "topics"), v3engine.ReservedTopicNames())
	badPut := topicAdminRequest(srv, http.MethodPut, "/admin/topics/bad", "token", bad)
	var apiRefusal map[string]string
	_ = json.Unmarshal(badPut.Body.Bytes(), &apiRefusal)
	cliRefusal, ok := cliErr.(*operations.RefusalError)
	if !ok || apiRefusal["code"] != cliRefusal.Code {
		t.Fatalf("bad declaration codes: CLI=%v admin=%s", cliErr, badPut.Body.String())
	}
}

func TestTopicCheckRefusalPrintsGrammarLocation(t *testing.T) {
	_, configPath := acceptanceConfig(t)
	source := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(source, []byte(invalidNestedCaptureDeclaration()), 0o640); err != nil {
		t.Fatal(err)
	}
	code, stderr := runDeployStep(t, func() { cmdTopic([]string{"check", "-config", configPath, source}) })
	if code != 1 || !strings.Contains(stderr, "invalid:") || !strings.Contains(stderr, "at admission.rules[0].captures[0].type") {
		t.Fatalf("topic check exit=%d stderr=%q", code, stderr)
	}
}

func TestTopicCheckAndAddMissingFileRefusalsContainNoPath(t *testing.T) {
	_, configPath := acceptanceConfig(t)
	missing := filepath.Join(t.TempDir(), "private-name.json")
	for _, command := range []string{"check", "add"} {
		code, stderr := runDeployStep(t, func() { cmdTopic([]string{command, "-config", configPath, missing}) })
		if code != 1 || stderr != "FATAL: unsafe_file: declaration file cannot be read\n" {
			t.Fatalf("topic %s exit=%d stderr=%q", command, code, stderr)
		}
		if strings.Contains(stderr, missing) || strings.Contains(stderr, "no such file") {
			t.Fatalf("topic %s leaked file error: %q", command, stderr)
		}
	}
}

func TestTopicAcceptanceNonOperatorAdminRoutes(t *testing.T) {
	nodeKey, _ := ec.NewPrivateKey()
	nonOperatorKey, _ := ec.NewPrivateKey()
	nodeWallet := wallet.NewTestWallet(t, nodeKey)
	nonOperatorWallet := wallet.NewTestWallet(t, nonOperatorKey)
	dir := filepath.Join(t.TempDir(), "private", "topics")
	srv := api.NewServer(api.ServerConfig{Wallet: nodeWallet, IdentityPub: hex.EncodeToString(nodeKey.PubKey().Compressed()), Admin: api.AdminConfig{TopicDir: dir, TopicsEnabled: true}})
	defer srv.Close()
	client := authhttp.New(nonOperatorWallet, authhttp.WithHttpClientTransport(topicAdminTransport{handler: srv.Handler()}))
	for _, test := range []struct{ method, path string }{
		{http.MethodGet, "/admin/topics"},
		{http.MethodPut, "/admin/topics/tm_neutral"},
		{http.MethodDelete, "/admin/topics/tm_neutral"},
	} {
		response, err := client.Fetch(context.Background(), "http://admin.invalid"+test.path, &authhttp.SimplifiedFetchRequestOptions{Method: test.method, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(acceptanceDeclaration("51"))})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusForbidden || bytes.Contains(body, []byte(dir)) || bytes.Contains(body, []byte(filepath.Dir(dir))) {
			t.Fatalf("%s %s = %d %s", test.method, test.path, response.StatusCode, body)
		}
	}
}

type topicAdminTransport struct{ handler http.Handler }

func (t topicAdminTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request.RequestURI = request.URL.RequestURI()
	request.RemoteAddr = "127.0.0.1:1"
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

func topicAdminRequest(srv *api.Server, method, path, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Anvil-Auth", token)
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	return response
}

func acceptanceConfig(t *testing.T) (string, string) {
	t.Helper()
	dataDir := t.TempDir()
	path := filepath.Join(t.TempDir(), "anvil.toml")
	if err := os.WriteFile(path, []byte("[node]\ndata_dir = "+strconv.Quote(dataDir)+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	return dataDir, path
}

func preservedTopicBytes(t *testing.T, db *leveldb.DB) map[string][]byte {
	t.Helper()
	result := make(map[string][]byte)
	iter := db.NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		key := append([]byte(nil), iter.Key()...)
		if bytes.HasPrefix(key, []byte("seq:")) {
			continue // revision rows are checked by the caller
		}
		if bytes.Contains(key, []byte("tm_other")) || bytes.HasPrefix(key, []byte("lk_uhrp:")) || bytes.HasPrefix(key, []byte("beef3:")) {
			result[string(key)] = append([]byte(nil), iter.Value()...)
		}
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return result
}
