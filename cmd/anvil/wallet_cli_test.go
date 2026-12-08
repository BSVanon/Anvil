package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/wallet"
)

// walletTestConfig writes a node config whose api_listen is the given test
// server and returns its path and the operator token the node derives.
func walletTestConfig(t *testing.T, serverURL string) (string, string, *ec.PrivateKey) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	path := writeGatewayTestConfig(t, t.TempDir(), "api.invalid", key.Wif())
	parsed, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^api_listen = .*$`)
	if !re.Match(raw) {
		t.Fatal("test config has no api_listen line")
	}
	raw = re.ReplaceAll(raw, []byte(fmt.Sprintf("api_listen = %q", "127.0.0.1:"+parsed.Port())))
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.AuthToken == "" {
		t.Fatal("test config has no operator token")
	}
	return path, cfg.API.AuthToken, key
}

// runWallet runs `anvil wallet args...` with a terminal on stdin and returns
// stdout, stderr and the exit code (0 when the command did not exit).
func runWallet(t *testing.T, stdin string, args ...string) (string, string, int) {
	return runWalletTTY(t, true, stdin, args...)
}

func runWalletTTY(t *testing.T, terminal bool, stdin string, args ...string) (string, string, int) {
	t.Helper()
	oldIn, oldExit, oldTTY := walletStdin, commandExit, walletStdinIsTerminal
	walletStdin = strings.NewReader(stdin)
	walletStdinIsTerminal = func() bool { return terminal }
	code := 0
	commandExit = func(c int) { code = c }
	t.Cleanup(func() { walletStdin, commandExit, walletStdinIsTerminal = oldIn, oldExit, oldTTY })

	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldErr := os.Stderr
	os.Stderr = errW
	var out string
	func() {
		defer func() { os.Stderr = oldErr }()
		out = captureStdout(t, func() { cmdWallet(args) })
		_ = errW.Close()
	}()
	var stderr bytes.Buffer
	_, _ = io.Copy(&stderr, errR)
	return out, stderr.String(), code
}

func stubBond(t *testing.T, sats int, err error) {
	t.Helper()
	old := walletBondLookup
	walletBondLookup = func(*config.Config, *ec.PublicKey) (int, error) { return sats, err }
	t.Cleanup(func() { walletBondLookup = old })
}

func walletTestAddress(t *testing.T) string {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := bsvscript.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatal(err)
	}
	return addr.AddressString
}

func walletTestnetAddress(t *testing.T) string {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := bsvscript.NewAddressFromPublicKey(key.PubKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	return addr.AddressString
}

// realWalletServer serves the real wallet routes behind the real operator
// gate, with an empty node wallet and no scanner.
func realWalletServer(t *testing.T, token string, key *ec.PrivateKey) *api.Server {
	t.Helper()
	root := t.TempDir()
	hs, err := headers.NewTestStore(filepath.Join(root, "hdr"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })
	ps, err := spv.NewProofStore(filepath.Join(root, "proof"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	if err := os.MkdirAll(filepath.Join(root, "wallet"), 0o750); err != nil {
		t.Fatal(err)
	}
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), nil, slog.Default())
	nw, err := wallet.New(key.Wif(), filepath.Join(root, "wallet"), hs, ps, broadcaster, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nw.Close() })
	srv := api.NewServer(api.ServerConfig{AuthToken: token})
	nw.RegisterRoutes(srv.Mux(), srv.RequireAuth)
	return srv
}

// The server needs the config's token, and the config needs the server's
// port, so start a listener first and swap its handler in afterwards.
func startSwitchableServer(t *testing.T) (*httptest.Server, func(http.Handler)) {
	t.Helper()
	var mu sync.Mutex
	var handler http.Handler = http.NotFoundHandler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := handler
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts, func(h http.Handler) { mu.Lock(); handler = h; mu.Unlock() }
}

func TestWalletCLIMatchesWalletRoutes(t *testing.T) {
	peer := bondStatusServer(t, 5000)
	front, setHandler := startSwitchableServer(t)
	configPath, token, key := walletTestConfig(t, front.URL)
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := applyDeployAssignments(string(raw), []string{`mesh.seeds=["` + peer.URL + `"]`})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(rendered), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := realWalletServer(t, token, key)
	setHandler(srv.Handler())
	stubBond(t, 12345, nil)

	t.Run("outputs --list matches GET /wallet/outputs", func(t *testing.T) {
		out, _, code := runWallet(t, "", "outputs", "--list", "-config", configPath, "-json")
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		var cli any
		if err := json.Unmarshal([]byte(out), &cli); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		if route := adminRouteValue(t, srv, token, "/wallet/outputs"); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route outputs != CLI outputs\nroute: %#v\nCLI: %#v", route, cli)
		}
	})
	t.Run("bare shows address, exact spendable and bond", func(t *testing.T) {
		out, _, code := runWallet(t, "", "-config", configPath, "-json")
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		var got walletSummary
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		addr, _ := bsvscript.NewAddressFromPublicKey(key.PubKey(), true)
		if got.Address != addr.AddressString || got.SpendableSats != 0 || got.BondSats == nil || *got.BondSats != 12345 {
			t.Fatalf("summary = %#v", got)
		}
		if got.Bond.HeldSats != 0 || got.Bond.RequiredSats != 5000 || got.Bond.PeersChecked != 1 {
			t.Fatalf("bond summary = %#v", got.Bond)
		}
		// The route answers the balance basket with totalOutputs and no listing.
		route := adminRouteValue(t, srv, token, "/wallet/outputs?basket="+walletBalanceBasket).(map[string]any)
		if route["totalOutputs"] != float64(0) {
			t.Fatalf("balance route = %#v", route)
		}
	})
	t.Run("scan reaches POST /wallet/scan", func(t *testing.T) {
		// No scanner on this node: the route's own 503 comes back through the CLI.
		_, stderr, code := runWallet(t, "", "scan", "-config", configPath)
		if code != 1 || !strings.Contains(stderr, "503") || !strings.Contains(stderr, "scanner not available") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
	t.Run("send reaches POST /wallet/send and is refused for funds, not for its description", func(t *testing.T) {
		_, stderr, code := runWallet(t, "", "send", walletTestAddress(t), "1000", "--yes", "-config", configPath)
		if code != 1 || !strings.Contains(stderr, "not enough funds") || strings.Contains(stderr, "description") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
	t.Run("a wrong token is refused by the route", func(t *testing.T) {
		raw, _ := os.ReadFile(configPath)
		bad := filepath.Join(t.TempDir(), "bad.toml")
		_ = os.WriteFile(bad, bytes.Replace(raw, []byte("[api]\n"), []byte("[api]\nauth_token = \"wrong-token\"\n"), 1), 0o644)
		_, stderr, code := runWallet(t, "", "outputs", "-config", bad)
		if code != 1 || !strings.Contains(stderr, "401") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
}

// TestWalletRoutesAllHaveCLIParity pins the wallet routes to the CLI: each
// route the wallet package registers is either called by an `anvil wallet`
// command or listed here as deliberately app-facing or low-level.
func TestWalletRoutesAllHaveCLIParity(t *testing.T) {
	cliRoutes := map[string]string{
		"GET /wallet/outputs": "anvil wallet outputs --list",
		"GET /wallet/summary": "anvil wallet, anvil wallet outputs",
		"POST /wallet/scan":   "anvil wallet scan",
		"POST /wallet/send":   "anvil wallet send",
	}
	notOperatorCLI := map[string]string{
		"POST /wallet/invoice":       "app-facing: apps ask the node for a payment address",
		"GET /wallet/invoice/{id}":   "app-facing: apps poll their invoice",
		"POST /wallet/internalize":   "app-facing: apps hand the node a payment BEEF",
		"POST /wallet/create-action": "low-level toolbox call for apps",
		"POST /wallet/sign-action":   "low-level toolbox call for apps",
	}
	registered := map[string]bool{}
	for pattern := range cliRoutes {
		registered[pattern] = true
	}
	for pattern := range notOperatorCLI {
		registered[pattern] = true
	}
	// Every route in the table is really registered by the wallet package.
	mux := http.NewServeMux()
	var nw *wallet.NodeWallet
	nw.RegisterRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc { return next })
	for pattern := range registered {
		parts := strings.SplitN(pattern, " ", 2)
		request := httptest.NewRequest(parts[0], strings.ReplaceAll(parts[1], "{id}", "x"), nil)
		if _, got := mux.Handler(request); got != pattern {
			t.Fatalf("route %q is not registered as such (mux says %q)", pattern, got)
		}
	}
	// Every route any non-test file in internal/wallet registers, through
	// Handle or HandleFunc, is accounted for: a new route fails here until it
	// gets a command or an explicit reason.
	files, err := filepath.Glob(filepath.Join("..", "..", "internal", "wallet", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("glob wallet sources: %v (%d files)", err, len(files))
	}
	re := regexp.MustCompile(`\.Handle(?:Func)?\(\s*"([A-Z]+ /[^"]+)"`)
	found := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(source), -1) {
			found[m[1]] = true
			if !registered[m[1]] {
				t.Fatalf("%s registers route %q with neither a CLI command nor a stated reason", file, m[1])
			}
		}
	}
	for pattern := range registered {
		if !found[pattern] {
			t.Fatalf("parity table lists %q but no wallet source registers it", pattern)
		}
	}
}
