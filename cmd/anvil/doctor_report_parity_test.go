package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type parityHealthCheck struct {
	name    string
	message string
}

func TestDoctorReportCLIAndAdminParity(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	originalAdminGet := doctorReportAdminGet
	var adminHandler http.Handler
	doctorReportAdminGet = func(_ string, token string) map[string]interface{} {
		if adminHandler == nil {
			return nil
		}
		request := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		adminHandler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			return nil
		}
		var response map[string]interface{}
		if json.NewDecoder(recorder.Body).Decode(&response) != nil {
			return nil
		}
		return response
	}
	t.Cleanup(func() { doctorReportAdminGet = originalAdminGet })
	for _, fixture := range []struct {
		name             string
		closed           bool
		payments         bool
		walletConfigured bool
		walletPresent    bool
		mempool          bool
		healthChecks     []parityHealthCheck
		unhealthyID      string
		allowedIDs       map[string]string
	}{
		{name: "standard node"},
		{name: "closed node with named peers", closed: true, healthChecks: []parityHealthCheck{{name: "overlay_member_sync"}}},
		{name: "payments on", payments: true, walletConfigured: true, allowedIDs: map[string]string{
			"brc121.offered": "the API observes its live payment gate; the CLI has no authenticated BRC-121 state observer",
			"brc121.journal": "journal applicability follows the API's live BRC-121 offer observation",
			"wallet.outputs": "a paid gate needs the node wallet, which only the API has",
			"wallet.balance": "a paid gate needs the node wallet, which only the API has",
		}},
		{name: "wallet with zero spendable outputs", walletConfigured: true, walletPresent: true,
			healthChecks: []parityHealthCheck{{name: "wallet", message: "fixture unhealthy"}}, unhealthyID: "wallet.responding",
			allowedIDs: map[string]string{"wallet.outputs": "only the API has the live wallet", "wallet.balance": "only the API has the live wallet"}},
		{name: "wallet failed to initialize", walletConfigured: true,
			healthChecks: []parityHealthCheck{{name: "wallet", message: "fixture unavailable"}}, unhealthyID: "wallet.responding",
			allowedIDs: map[string]string{"wallet.outputs": "only the API observes wallet initialization", "wallet.balance": "only the API observes wallet initialization"}},
		{name: "disconnected mempool monitor", mempool: true,
			healthChecks: []parityHealthCheck{{name: "mempool_monitor", message: "fixture disconnected"}}, unhealthyID: "mempool.monitor"},
		{name: "unhealthy named-peer sync", closed: true,
			healthChecks: []parityHealthCheck{{name: "overlay_member_sync", message: "fixture unhealthy"}}, unhealthyID: "overlay.member_sync"},
		{name: "unhealthy member peer", closed: true,
			healthChecks: []parityHealthCheck{{name: "overlay_member_sync"}, {name: "overlay_member_peer", message: "fixture refused"}}, unhealthyID: "overlay.member_peer"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := t.TempDir()
			token := rand.Text() + "!operator"
			configPath := writeDoctorParityConfig(t, root, fixture.closed, fixture.payments, fixture.walletConfigured, fixture.mempool, token)
			cfg, err := config.Load(configPath)
			if err != nil {
				t.Fatal(err)
			}
			directories := []string{"headers", "envelopes", "overlay", "proofs"}
			if fixture.walletConfigured {
				directories = append(directories, "wallet", "invoices")
			}
			for _, name := range directories {
				if err := os.MkdirAll(filepath.Join(cfg.Node.DataDir, name), 0700); err != nil {
					t.Fatal(err)
				}
			}

			apiInputs := baseDoctorInputs(cfg)
			setParityOuterEdges(&apiInputs, now)

			serverConfig := api.ServerConfig{AuthToken: token, DataDir: cfg.Node.DataDir, Admin: api.AdminConfig{
				Doctor: apiInputs, DataDir: cfg.Node.DataDir, TxFolder: cfg.Content.TxFolder,
				DoctorRefresh: func() []doctor.Result { return doctorRefreshResults(cfg) },
			}}
			if fixture.walletPresent {
				serverConfig.Wallet = &parityWallet{}
			}
			if fixture.payments {
				// A paid gate needs the wallet that records earnings.
				nodeWallet := newPaymentTestNodeWallet(t)
				serverConfig.Wallet = &fundedParityWallet{Interface: nodeWallet.Wallet()}
				serverConfig.Earnings.PaymentScripts = nodeWallet.PaymentScripts()
				serverConfig.PaymentSatoshis = cfg.API.PaymentSatoshis
				serverConfig.PayeeScriptHex = parityPayeeScript()
			}
			srv := api.NewServer(serverConfig)
			for _, check := range fixture.healthChecks {
				check := check
				srv.RegisterOperatorHealthCheck(check.name, func() string { return check.message })
			}
			srv.SetAdminDoctorSources(func() []string { return nil }, apiInputs.CertificateState, apiInputs.TXTLookup)
			adminHandler = srv.Handler()

			var cliWire bytes.Buffer
			printDoctorReportJSONTo(&cliWire, configPath, func(loaded *config.Config) doctor.Inputs {
				if loaded.Node.DataDir != cfg.Node.DataDir {
					t.Fatalf("CLI loaded data dir %q, want fixture %q", loaded.Node.DataDir, cfg.Node.DataDir)
				}
				inputs := cliDoctorInputs(loaded)
				setParityOuterEdges(&inputs, now)
				inputs.PaymentDiscovery = func(ctx context.Context) bool {
					return parityPaymentDiscovery(ctx, srv.Handler())
				}
				return inputs
			})
			var cliReport doctor.Report
			if err := json.Unmarshal(cliWire.Bytes(), &cliReport); err != nil {
				t.Fatalf("decode CLI report: %v\n%s", err, cliWire.String())
			}
			if fixture.payments {
				result := parityResultByID(t, cliReport.Results, "brc121.offered")
				if result.Status != doctor.StatusSkipped || result.Code != doctor.CodeUnavailable {
					t.Fatalf("CLI missing BRC-121 observer = %#v, want skipped/unavailable", result)
				}
			}

			request := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
			request.Header.Set("X-Anvil-Auth", token)
			recorder := httptest.NewRecorder()
			srv.Handler().ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("GET /admin/doctor = %d: %s", recorder.Code, recorder.Body.String())
			}
			var apiReport struct {
				Healthy bool            `json:"healthy"`
				Results []doctor.Result `json:"results"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &apiReport); err != nil {
				t.Fatal(err)
			}
			if fixture.payments {
				result := parityResultByID(t, apiReport.Results, "brc121.offered")
				if result.Status != doctor.StatusOK || result.Code != "" || result.Fields["enabled"] != false {
					t.Fatalf("API did not preserve observed offered:false: %#v", result)
				}
			}
			if cliReport.Healthy != apiReport.Healthy {
				t.Fatalf("healthy: CLI=%v API=%v", cliReport.Healthy, apiReport.Healthy)
			}
			wantHealthy := fixture.unhealthyID == ""
			if cliReport.Healthy != wantHealthy {
				t.Fatalf("healthy = %v, want %v", cliReport.Healthy, wantHealthy)
			}
			if fixture.unhealthyID != "" {
				if got := parityResultByID(t, cliReport.Results, fixture.unhealthyID).Status; got != doctor.StatusWarn {
					t.Fatalf("CLI %s status = %s, want warn", fixture.unhealthyID, got)
				}
				if got := parityResultByID(t, apiReport.Results, fixture.unhealthyID).Status; got != doctor.StatusWarn {
					t.Fatalf("API %s status = %s, want warn", fixture.unhealthyID, got)
				}
			}

			allowed := map[string]string{
				"api.cors":              "the API observes its own status middleware; the CLI has no in-process route",
				"api.reachable":         "the API is necessarily handling the request; the CLI has only bounded HTTP reachability",
				"overlay.lookup_notify": "the API observes its in-process overlay health counters",
				"status.warning":        "the API observes its in-process warning registry; the CLI observes the local surface",
			}
			for id, reason := range fixture.allowedIDs {
				allowed[id] = reason
			}
			cliSet := canonicalDoctorMultiset(cliReport.Results, allowed)
			apiSet := canonicalDoctorMultiset(apiReport.Results, allowed)
			if !reflect.DeepEqual(cliSet, apiSet) {
				t.Fatalf("canonical CLI/API results differ\nCLI: %#v\nAPI: %#v", cliSet, apiSet)
			}
		})
	}
}

func writeDoctorParityConfig(t *testing.T, root string, closed, payments, walletConfigured, mempool bool, token string) string {
	t.Helper()
	apiValues := fmt.Sprintf("auth_token = %q", token)
	if payments {
		apiValues += "\npayment_satoshis = 5"
	}
	var body string
	if closed {
		body = renderGatewayConfig("a", filepath.Join(root, "data"), root, "api.example", "parity", gatewayDeployArgs{Peers: []gatewayPeer{goldenPeerA}})
		body = insertAPIValue(t, body, apiValues)
	} else {
		body = fmt.Sprintf("[node]\nname = %q\ndata_dir = %q\n\n[mesh]\nseeds = [%q]\n\n[api]\n%s\n", "parity", filepath.Join(root, "data"), "wss://seed.example/mesh", apiValues)
	}
	if walletConfigured {
		wif, _ := testIdentityKey(t)
		body += fmt.Sprintf("\n[identity]\nwif = %q\n", wif)
	}
	if mempool {
		body += "\n[mempool]\nenabled = true\n"
	}
	path := filepath.Join(root, "node-a.toml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

type parityWallet struct{ sdk.Interface }

func (*parityWallet) ListOutputs(context.Context, sdk.ListOutputsArgs, string) (*sdk.ListOutputsResult, error) {
	return &sdk.ListOutputsResult{}, nil
}

// fundedParityWallet is a started node wallet holding one spendable output,
// so a paid fixture's wallet checks stay healthy.
type fundedParityWallet struct{ sdk.Interface }

func (*fundedParityWallet) ListOutputs(context.Context, sdk.ListOutputsArgs, string) (*sdk.ListOutputsResult, error) {
	return &sdk.ListOutputsResult{TotalOutputs: 1, Outputs: []sdk.Output{{Satoshis: 1000, Spendable: true}}}, nil
}

func setParityOuterEdges(inputs *doctor.Inputs, now time.Time) {
	inputs.Now = func() time.Time { return now }
	inputs.CheckOwnership = false
	inputs.StatFS = func(string) (doctor.DiskUsage, error) {
		return doctor.DiskUsage{TotalBytes: 1000, AvailableBytes: 400}, nil
	}
	inputs.Resolver = parityResolver{}
	inputs.DNSCache = doctor.NewDNSCache()
	inputs.TXTLookup = func(context.Context, string) bool { return true }
	inputs.CertificateState = func(context.Context, string) doctor.CertificateState {
		return doctor.CertificateState{Present: true, NotAfter: now.Add(24 * time.Hour)}
	}
	inputs.CertificateCache = doctor.NewCertificateCache()
	inputs.Probe = func(context.Context, string) error { return nil }
	inputs.LatestRelease = func(context.Context) (string, error) { return inputs.Version, nil }
	inputs.ExternalCache = doctor.NewExternalCache()
	inputs.PortBound = func(context.Context, string) bool { return true }
}

func parityPayeeScript() string {
	payee := make([]byte, 25)
	payee[0], payee[1], payee[2], payee[23], payee[24] = 0x76, 0xa9, 0x14, 0x88, 0xac
	return hex.EncodeToString(payee)
}

func parityPaymentDiscovery(ctx context.Context, handler http.Handler) bool {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil).WithContext(ctx)
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		return false
	}
	var discovery struct {
		Endpoints []struct {
			Price int `json:"price"`
		} `json:"endpoints"`
	}
	if json.NewDecoder(recorder.Body).Decode(&discovery) != nil {
		return false
	}
	for _, endpoint := range discovery.Endpoints {
		if endpoint.Price > 0 {
			return true
		}
	}
	return false
}

func parityResultByID(t *testing.T, results []doctor.Result, id string) doctor.Result {
	t.Helper()
	for _, result := range results {
		if result.ID == id {
			return result
		}
	}
	t.Fatalf("result %s is absent", id)
	return doctor.Result{}
}

type parityResolver struct{}

func (parityResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}}, nil
}

func (parityResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	if host == "" {
		return "", errors.New("missing host")
	}
	return host + ".", nil
}

type canonicalDoctorResult struct {
	Section string         `json:"section"`
	ID      string         `json:"id"`
	Item    string         `json:"item"`
	Status  doctor.Status  `json:"status"`
	Fields  map[string]any `json:"fields,omitempty"`
}

func canonicalDoctorMultiset(results []doctor.Result, allowed map[string]string) []string {
	canonical := make([]string, 0, len(results))
	for _, result := range results {
		if result.Status == doctor.StatusRootOnly || allowed[result.ID] != "" {
			continue
		}
		item := ""
		for _, key := range []string{"path_kind", "host", "item", "unit", "seed"} {
			if value, ok := result.Fields[key].(string); ok {
				item = value
				break
			}
		}
		raw, _ := json.Marshal(canonicalDoctorResult{
			Section: result.Section, ID: result.ID, Item: item,
			Status: result.Status, Fields: result.Fields,
		})
		canonical = append(canonical, string(raw))
	}
	sort.Strings(canonical)
	return canonical
}
