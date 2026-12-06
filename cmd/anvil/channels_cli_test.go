package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type channelsCLIChain struct{ height uint32 }

func (channelsCLIChain) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}
func (c channelsCLIChain) CurrentHeight(context.Context) (uint32, error) { return c.height, nil }

type channelsCLIProofs struct{}

func (channelsCLIProofs) FetchBEEF(string) ([]byte, string, error) { return nil, "", nil }
func (channelsCLIProofs) TxStatus(string) (*spv.TxStatusResult, error) {
	return nil, errors.New("no proofs in this test")
}

// channelsCLIService opens a channel service on a fresh store with one opened
// (unfunded) channel, enough for the operator's list, show and return paths.
func channelsCLIService(t *testing.T, dataDir string) (*channels.Service, string) {
	t.Helper()
	ctx := context.Background()
	nodeKey, _ := ec.NewPrivateKey()
	nodeWallet, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: nodeKey})
	if err != nil {
		t.Fatal(err)
	}
	payerKey, _ := ec.NewPrivateKey()
	store, err := channels.OpenStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	service, err := channels.NewService(ctx, channels.Config{
		Enabled: true, CloseMarginBlocks: 10, DefaultLockBlocks: 50, MaxLockBlocks: 100, MinFeeSatoshis: 10,
	}, store, nodeWallet, channelsCLIChain{height: 100}, channelsCLIProofs{})
	if err != nil {
		t.Fatal(err)
	}
	channelID := strings.Repeat("7a", 32)
	if _, err := service.Open(ctx, channels.OpenRequest{
		ChannelID: channelID, PayerIdentityKey: payerKey.PubKey().ToDERHex(), DepositTxID: strings.Repeat("1b", 32),
		DepositValue: 10_000, RefundLockTime: 150, Fee: 100,
	}); err != nil {
		t.Fatal(err)
	}
	return service, channelID
}

// `anvil channels list|show` give exactly what GET /admin/channels and GET
// /admin/channels/{id} give; close and return reach the action routes; the
// human output names the channel and its state and never a key.
func TestChannelsCLIMatchesAdminRoutes(t *testing.T) {
	const token = "channels-cli-operator-token"
	root := t.TempDir()
	service, channelID := channelsCLIService(t, filepath.Join(root, "data"))
	srv := api.NewServer(api.ServerConfig{AuthToken: token})
	t.Cleanup(srv.Close)
	srv.SetChannels(service)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	configPath := filepath.Join(root, "anvil.toml")
	body := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n" +
		"[api]\nauth_token = \"" + token + "\"\n[bsv]\nnodes = []\n[arc]\nenabled = false\n"
	if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"list"}, "/admin/channels"},
		{[]string{"list", "-limit", "5"}, "/admin/channels?limit=5"},
		{[]string{"show", channelID}, "/admin/channels/" + channelID},
	} {
		cli := cliJSONValue(t, func() { cmdChannels(append(tc.args, "-json", "-config", configPath)) })
		if route := adminRouteValue(t, srv, token, tc.path); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route %s != channels %v\nroute: %#v\nCLI: %#v", tc.path, tc.args, route, cli)
		}
	}
	list, _, err := runChannels([]string{"list", "-config", configPath})
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	printChannelsResult(&text, list)
	assertContainsAll(t, "list text", text.String(), []string{channelID, "opened", "deposit 10000", "1 channel"})
	for _, leak := range []string{"payerKey", "nodeKey", "Beef", "Sig"} {
		if strings.Contains(text.String(), leak) {
			t.Fatalf("list text leaks %s: %s", leak, text.String())
		}
	}
	// An opened channel is not active: return and close are refused with the code.
	if _, _, err := runChannels([]string{"return", channelID, "-config", configPath}); err == nil || !strings.Contains(err.Error(), "not-credited") {
		t.Fatalf("return on an opened channel = %v", err)
	}
	if _, _, err := runChannels([]string{"close", channelID, "-config", configPath}); err == nil || !strings.Contains(err.Error(), "not-credited") {
		t.Fatalf("close on an opened channel = %v", err)
	}
	if _, _, err := runChannels([]string{"show", "not-a-channel", "-config", configPath}); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("show malformed = %v", err)
	}
	if _, _, err := runChannels([]string{"bogus", "-config", configPath}); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("bogus subcommand = %v", err)
	}
	if code := adminRouteStatus(t, srv, "", "/admin/channels"); code != http.StatusUnauthorized {
		t.Fatalf("anonymous list = %d", code)
	}
}

func adminRouteStatus(t *testing.T, srv *api.Server, token, path string) int {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		request.Header.Set("X-Anvil-Auth", token)
	}
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	return response.Code
}

// CH2-C5: the return mark is irreversible in this release, and the operator
// learns it where it matters: the `return` help text, the text view of a
// marked channel, and the operator section of API_REFERENCE.md, which also says
// that `POST /admin/channels/{id}/close` still closes a marked channel at the
// latest accepted split.
func TestReturnMarkIrreversibilityIsDocumented(t *testing.T) {
	_, _, err := runChannels([]string{"return"})
	if err == nil {
		t.Fatal("return without a channel id was accepted")
	}
	assertContainsAll(t, "return help", err.Error(), []string{"usage:", "irreversible", "no unmark", "anvil channels close", "latest accepted split"})
	var text bytes.Buffer
	printChannelsResult(&text, map[string]any{
		"channelId": strings.Repeat("ab", 32), "state": channels.StateActive, "depositValue": float64(10_000),
		"lastAmount": float64(100), "lastSeq": float64(1), "returnMarked": true,
	})
	assertContainsAll(t, "marked channel text", text.String(), []string{"return-marked", "irreversible", "anvil channels close"})
	var plain bytes.Buffer
	printChannelsResult(&plain, map[string]any{"channelId": strings.Repeat("ab", 32), "state": channels.StateActive, "returnMarked": false})
	if strings.Contains(plain.String(), "irreversible") {
		t.Fatalf("an unmarked channel carries the return note: %s", plain.String())
	}

	reference, err := os.ReadFile(filepath.Join("..", "..", "docs", "API_REFERENCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	marker := "- `POST /admin/channels/{id}/return`:"
	_, bullet, found := strings.Cut(string(reference), marker)
	if !found {
		t.Fatal("the operator return route is not documented")
	}
	bullet, _, _ = strings.Cut(bullet, "\n- ")
	assertContainsAll(t, "return route docs", bullet, []string{"irreversible", "no unmark route", "`POST /admin/channels/{id}/close`", "latest accepted split"})
}
