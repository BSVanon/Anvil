package main

import (
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// Row 371b: the operator reads the total bytes every pool on the node holds,
// with its caps, from the box list and `anvil box list`.
func TestBoxListShowsTotalPoolBytes(t *testing.T) {
	const token = "box-pool-bytes-operator-token"
	root := t.TempDir()
	store, err := capbox.Open(filepath.Join(root, "capbox"), capbox.Options{PoolOwnerMaxBytes: 1000, PoolMaxStoreBytes: 5000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	msgStore, err := messaging.NewStore(filepath.Join(root, "messages"), messaging.Options{TTLSeconds: 86400})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { msgStore.Close() })
	nodeKey, _ := ec.NewPrivateKey()
	srv := api.NewServer(api.ServerConfig{
		AuthToken: token, IdentityPub: hex.EncodeToString(nodeKey.PubKey().Compressed()), MsgStore: msgStore,
	})
	t.Cleanup(srv.Close)
	srv.SetQueues(store)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	configPath := filepath.Join(root, "anvil.toml")
	config := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n" +
		"[api]\nauth_token = \"" + token + "\"\n[identity]\nwif = \"" + nodeKey.Wif() + "\"\n[bsv]\nnodes = []\n[arc]\nenabled = false\n"
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		ownerKey, _ := ec.NewPrivateKey()
		owner := hex.EncodeToString(ownerKey.PubKey().Compressed())
		pool, err := store.CreatePool(owner)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.PublishItems(owner, pool.ID, [][]byte{[]byte("abc"), []byte("de")}); err != nil {
			t.Fatal(err)
		}
	}

	route, _ := adminRouteValue(t, srv, token, "/admin/boxes").(map[string]any)
	totals, _ := route["pool_bytes"].(map[string]any)
	if totals["bytes"] != float64(10) || totals["cap"] != float64(5000) || totals["owner_cap"] != float64(1000) {
		t.Fatalf("GET /admin/boxes pool_bytes = %#v", route["pool_bytes"])
	}
	list, _ := cliJSONValue(t, func() { cmdBox([]string{"list", "-json", "-config", configPath}) }).(map[string]any)
	if !reflect.DeepEqual(route, list) {
		t.Fatalf("route != box list\nroute: %#v\nCLI: %#v", route, list)
	}
}
