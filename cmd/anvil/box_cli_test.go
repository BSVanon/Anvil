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

// TestBoxCLIMatchesAdminRoutes runs `anvil box` against a live API server
// and checks that every command gives what the admin route gives.
func TestBoxCLIMatchesAdminRoutes(t *testing.T) {
	const token = "box-cli-operator-token"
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
	config := "[node]\n" +
		"data_dir = \"" + filepath.Join(root, "data") + "\"\n" +
		"api_listen = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n" +
		"[api]\n" +
		"auth_token = \"" + token + "\"\n" +
		"[identity]\n" +
		"wif = \"" + nodeKey.Wif() + "\"\n" +
		"[bsv]\n" +
		"nodes = []\n" +
		"[arc]\n" +
		"enabled = false\n"
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}

	ownerKey := func() string {
		key, _ := ec.NewPrivateKey()
		return hex.EncodeToString(key.PubKey().Compressed())
	}
	ownerA, ownerB := ownerKey(), ownerKey()
	boxA, _, err := store.Create(ownerA, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Create(ownerB, capbox.QueueOptions{}); err != nil {
		t.Fatal(err)
	}

	listMatches := func(t *testing.T) map[string]any {
		t.Helper()
		cli := cliJSONValue(t, func() { cmdBox([]string{"list", "-json", "-config", configPath}) })
		route := adminRouteValue(t, srv, token, "/admin/boxes")
		if !reflect.DeepEqual(route, cli) {
			t.Fatalf("route /admin/boxes != box list\nroute: %#v\nCLI: %#v", route, cli)
		}
		return route.(map[string]any)
	}
	boxState := func(list map[string]any, id string) map[string]any {
		for _, raw := range list["boxes"].([]any) {
			if b := raw.(map[string]any); b["id"] == id {
				return b
			}
		}
		t.Fatalf("box %s not listed: %v", id, list)
		return nil
	}

	if got := len(listMatches(t)["boxes"].([]any)); got != 2 {
		t.Fatalf("listed %d boxes, want 2", got)
	}

	changed := cliJSONValue(t, func() { cmdBox([]string{"suspend", "-box", boxA.ID, "-json", "-config", configPath}) })
	want := map[string]any{"status": "success", "box": boxA.ID, "owner": "", "suspended": true}
	if !reflect.DeepEqual(changed, want) {
		t.Fatalf("box suspend = %#v", changed)
	}
	if b := boxState(listMatches(t), boxA.ID); b["suspended"] != true {
		t.Fatalf("box A after suspend = %v", b)
	}

	if _, _, err := runBox([]string{"suspend", "-owner", strings.ToUpper(ownerB), "-config", configPath}); err != nil {
		t.Fatalf("owner suspend: %v", err)
	}
	list := listMatches(t)
	if owners := list["suspended_owners"].([]any); len(owners) != 1 || owners[0] != ownerB {
		t.Fatalf("suspended owners = %v", owners)
	}

	for _, args := range [][]string{{"resume", "-box", boxA.ID}, {"resume", "-owner", ownerB}} {
		if _, _, err := runBox(append(args, "-config", configPath)); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	list = listMatches(t)
	if b := boxState(list, boxA.ID); b["suspended"] != false || len(list["suspended_owners"].([]any)) != 0 {
		t.Fatalf("after resume = %v", list)
	}

	for name, args := range map[string][]string{
		"both targets": {"suspend", "-box", boxA.ID, "-owner", ownerA},
		"no target":    {"resume"},
		"unknown":      {"bogus"},
		"stray arg":    {"list", "extra"},
	} {
		if _, _, err := runBox(append(args, "-config", configPath)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, _, err := runBox([]string{"suspend", "-box", strings.Repeat("ab", 16), "-config", configPath}); err == nil ||
		!strings.Contains(err.Error(), "ERR_QUEUE_NOT_FOUND") {
		t.Fatalf("unknown box suspend = %v", err)
	}
}
