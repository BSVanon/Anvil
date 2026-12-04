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

// TestBoxCLIActsOnAPoolID runs `anvil box info|suspend|resume -pool` against a
// live API server and checks that each gives what the admin route gives.
func TestBoxCLIActsOnAPoolID(t *testing.T) {
	const token = "box-pool-cli-operator-token"
	root := t.TempDir()
	store, err := capbox.Open(filepath.Join(root, "capbox"), capbox.Options{})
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

	ownerKey, _ := ec.NewPrivateKey()
	owner := hex.EncodeToString(ownerKey.PubKey().Compressed())
	pool, err := store.CreatePool(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishItems(owner, pool.ID, [][]byte{[]byte("abc"), []byte("de")}); err != nil {
		t.Fatal(err)
	}

	infoCall := func() map[string]any {
		value, _ := cliJSONValue(t, func() { cmdBox([]string{"info", "-pool", pool.ID, "-json", "-config", configPath}) }).(map[string]any)
		return value
	}
	info := infoCall()
	route := adminRouteValue(t, srv, token, "/admin/boxes?pool="+pool.ID)
	if !reflect.DeepEqual(route, info) {
		t.Fatalf("route != box info\nroute: %#v\nCLI: %#v", route, info)
	}
	view, _ := info["pool"].(map[string]any)
	if view["owner"] != owner || view["items"] != float64(2) || view["bytes"] != float64(5) || view["suspended"] != false {
		t.Fatalf("pool info = %v", view)
	}

	changed, _ := cliJSONValue(t, func() { cmdBox([]string{"suspend", "-pool", pool.ID, "-json", "-config", configPath}) }).(map[string]any)
	if changed["pool"] != pool.ID || changed["suspended"] != true || changed["status"] != "success" {
		t.Fatalf("pool suspend = %#v", changed)
	}
	if _, err := store.Claim(capbox.ClaimRequest{Pool: pool.ID, Client: "c"}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("claim on the suspended pool = %v", err)
	}
	if _, _, err := runBox([]string{"resume", "-pool", pool.ID, "-config", configPath}); err != nil {
		t.Fatalf("pool resume: %v", err)
	}
	if view, _ := infoCall()["pool"].(map[string]any); view["suspended"] != false {
		t.Fatalf("pool info after resume = %v", view)
	}

	for name, args := range map[string][]string{
		"pool and box":   {"suspend", "-pool", pool.ID, "-box", pool.ID},
		"info no pool":   {"info"},
		"info with box":  {"info", "-pool", pool.ID, "-box", pool.ID},
		"list with pool": {"list", "-pool", pool.ID},
	} {
		if _, _, err := runBox(append(args, "-config", configPath)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, _, err := runBox([]string{"info", "-pool", strings.Repeat("ab", capbox.IDBytes), "-config", configPath}); err == nil ||
		!strings.Contains(err.Error(), "ERR_POOL_NOT_FOUND") {
		t.Fatalf("info on an unknown pool = %v", err)
	}
}
