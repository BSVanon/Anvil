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
	"github.com/BSVanon/Anvil/internal/push"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// `anvil push list|remove` give what the admin routes give.
func TestPushCLIMatchesAdminRoutes(t *testing.T) {
	const token = "push-cli-operator-token"
	root := t.TempDir()
	queues, err := capbox.Open(filepath.Join(root, "capbox"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { queues.Close() })
	msgStore, err := messaging.NewStore(filepath.Join(root, "messages"), messaging.Options{TTLSeconds: 86400})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { msgStore.Close() })
	pushStore, err := push.Open(filepath.Join(root, "push"), push.Limits{MaxPerOwner: 10, MaxTotal: 100})
	if err != nil {
		t.Fatal(err)
	}
	hub := push.NewHub(pushStore, push.Options{})
	t.Cleanup(func() { _ = hub.Close() })
	nodeKey, _ := ec.NewPrivateKey()
	srv := api.NewServer(api.ServerConfig{
		AuthToken: token, IdentityPub: hex.EncodeToString(nodeKey.PubKey().Compressed()), MsgStore: msgStore,
	})
	t.Cleanup(srv.Close)
	srv.SetQueues(queues)
	srv.SetPush(hub)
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
	for device, scope := range map[string]push.Scope{
		"inbox": {Kind: push.ScopeMessageBox, Name: "inbox"},
		"gone":  {Kind: push.ScopeQueue, Name: strings.Repeat("ab", capbox.IDBytes)},
	} {
		sub := push.Subscription{Owner: owner, DeviceID: device, Endpoint: "https://push.example.net/token", Scope: scope}
		if err := pushStore.Put(sub); err != nil {
			t.Fatal(err)
		}
	}

	listed, _ := cliJSONValue(t, func() { cmdPush([]string{"list", "-json", "-config", configPath}) }).(map[string]any)
	route, _ := adminRouteValue(t, srv, token, "/admin/push").(map[string]any)
	if !reflect.DeepEqual(route, listed) {
		t.Fatalf("route != push list\nroute: %#v\nCLI: %#v", route, listed)
	}
	if listed["count"] != float64(2) || listed["orphans"] != float64(1) {
		t.Fatalf("list = %#v", listed)
	}
	removed, _ := cliJSONValue(t, func() { cmdPush([]string{"remove", "-orphans", "-json", "-config", configPath}) }).(map[string]any)
	if removed["removed"] != float64(1) || removed["status"] != "success" || len(pushStore.List(owner)) != 1 {
		t.Fatalf("remove -orphans = %#v", removed)
	}
	if _, _, err := runPush([]string{"remove", "-owner", owner, "-device", "inbox", "-config", configPath}); err != nil {
		t.Fatalf("remove one: %v", err)
	}
	if len(pushStore.List(owner)) != 0 {
		t.Fatal("device was not removed")
	}
	for name, args := range map[string][]string{
		"none": {}, "unknown": {"nope"}, "list with owner": {"list", "-owner", "k"},
		"remove nothing": {"remove"}, "remove owner only": {"remove", "-owner", "k"},
		"remove both forms": {"remove", "-orphans", "-owner", "k", "-device", "d"},
	} {
		if _, _, err := runPush(append(args, "-config", configPath)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
