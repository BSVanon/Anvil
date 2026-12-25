package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/operatorview"
	"github.com/BSVanon/Anvil/internal/withheld"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
)

// cmdInfo prints the node's identity public key and P2PKH funding address.
// Usage: anvil info [-config /etc/anvil/node-a.toml] [-json] [-show-secrets]
//
// Automatically loads the matching .env file (node-a.toml → node-a.env)
// so it works the same way as the systemd service.
func cmdInfo(args []string) {
	fs := flag.NewFlagSet("info", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	jsonOut := fs.Bool("json", false, "output as JSON")
	showSecrets := fs.Bool("show-secrets", false, "show the full operator token")
	_ = fs.Parse(args)

	// Auto-load the matching env file (e.g. node-a.toml → node-a.env)
	loadEnvFile(*configPath)

	cfg, err := loadConfigCLI(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}

	if cfg.Identity.WIF == "" {
		fmt.Fprintln(os.Stderr, "no identity — ANVIL_IDENTITY_WIF not configured")
		os.Exit(1)
	}

	privKey, err := ec.PrivateKeyFromWif(cfg.Identity.WIF)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid WIF: %v\n", err)
		os.Exit(1)
	}

	pubKey := privKey.PubKey()
	identityHex := fmt.Sprintf("%x", pubKey.Compressed())

	addr, err := bsvscript.NewAddressFromPublicKey(pubKey, chainnet.Active().MainnetAddresses())
	if err != nil {
		fmt.Fprintf(os.Stderr, "address derivation failed: %v\n", err)
		os.Exit(1)
	}

	runtime := runtimeNodeInfo(cfg)
	var counters *infoWithheldSends
	if runtime != nil {
		counters = runtime.WithheldSends
	}
	writeInfoWithRuntime(os.Stdout, identityHex, addr.AddressString, cfg.API.AuthToken, *jsonOut, *showSecrets, counters, runtime)
}

func writeInfo(w io.Writer, identity, address, authToken string, jsonOut, showSecrets bool) {
	writeInfoWithRuntime(w, identity, address, authToken, jsonOut, showSecrets, nil)
}

type infoWithheldSends struct {
	EnvelopePush uint64 `json:"envelope_push"`
	EnvelopePull uint64 `json:"envelope_pull"`
	SHIP         uint64 `json:"ship"`
	Messagebox   uint64 `json:"messagebox"`
	TxRelay      uint64 `json:"tx_relay"`
	PEX          uint64 `json:"pex"`
	ACME         uint64 `json:"acme"`
	GASPPublic   uint64 `json:"gasp_public"`
}

type infoRuntime struct {
	operatorview.Topology
	WithheldSends     *infoWithheldSends     `json:"withheld_sends"`
	Features          []infoFeature          `json:"features"`
	Traffic           *counters.OperatorView `json:"traffic"`
	GoodNeighbour     goodneighbour.Snapshot `json:"good_neighbour"`
	RestartNeededKeys []string               `json:"restart_needed_keys"`
	// RestartScheduledAt is when the node restarts itself to apply the saved
	// settings; empty (and left out) when no self-restart is due.
	RestartScheduledAt string `json:"restart_scheduled_at"`
}

func (c *infoWithheldSends) value(name string) uint64 {
	switch name {
	case "envelope_push":
		return c.EnvelopePush
	case "envelope_pull":
		return c.EnvelopePull
	case "ship":
		return c.SHIP
	case "messagebox":
		return c.Messagebox
	case "tx_relay":
		return c.TxRelay
	case "pex":
		return c.PEX
	case "acme":
		return c.ACME
	case "gasp_public":
		return c.GASPPublic
	default:
		return 0
	}
}

func writeInfoWithRuntime(w io.Writer, identity, address, authToken string, jsonOut, showSecrets bool, counters *infoWithheldSends, runtime ...*infoRuntime) {
	token := redactedSecret(authToken, showSecrets)
	var snapshot *infoRuntime
	if len(runtime) > 0 {
		snapshot = runtime[0]
	}
	if jsonOut {
		out := map[string]any{
			"identity_key": identity,
			"address":      address,
			"auth_token":   token,
		}
		if counters != nil {
			out["withheld_sends"] = counters
		}
		if snapshot != nil {
			snapshot.AddJSON(out)
			if len(snapshot.RestartNeededKeys) > 0 {
				out["restart_needed_keys"] = snapshot.RestartNeededKeys
				if snapshot.RestartScheduledAt != "" {
					out["restart_scheduled_at"] = snapshot.RestartScheduledAt
				}
			}
			if len(snapshot.Features) > 0 {
				out["features"] = snapshot.Features
			}
			snapshot.addTrafficJSON(out)
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		_ = enc.Encode(out)
	} else {
		_, _ = fmt.Fprintf(w, "Identity:  %s\nAddress:   %s\nToken:     %s\n", identity, address, token)
		if counters != nil {
			_, _ = fmt.Fprintln(w, "Withheld sends:")
			for _, name := range withheld.Names() {
				_, _ = fmt.Fprintf(w, "  %s: %d\n", name, counters.value(name))
			}
		}
		if snapshot != nil {
			snapshot.WriteText(w)
			if len(snapshot.RestartNeededKeys) > 0 {
				_, _ = fmt.Fprintf(w, "Saved settings waiting for a restart: %s\n", strings.Join(snapshot.RestartNeededKeys, ", "))
				if snapshot.RestartScheduledAt != "" {
					_, _ = fmt.Fprintf(w, "The node restarts itself to apply them at: %s\n", snapshot.RestartScheduledAt)
				}
			}
			writeFeaturesText(w, snapshot.Features)
			snapshot.writeGoodNeighbourText(w)
			snapshot.writeTrafficText(w)
		}
	}
}

func runtimeWithheldSends(cfg *config.Config) *infoWithheldSends {
	runtime := runtimeNodeInfo(cfg)
	if runtime == nil {
		return nil
	}
	return runtime.WithheldSends
}

func runtimeNodeInfo(cfg *config.Config) *infoRuntime {
	if cfg.API.AuthToken == "" {
		return nil
	}
	apiURL := fmt.Sprintf("http://127.0.0.1%s", normalizePort(cfg.Node.APIListen))
	rememberOperatorNode(cfg)
	client := operatorClientFor(apiURL, 5*time.Second)
	request, err := http.NewRequest(http.MethodGet, apiURL+"/admin/node", nil)
	if err != nil {
		return nil
	}
	request.Header.Set("Authorization", "Bearer "+cfg.API.AuthToken)
	response, err := client.Do(request)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil
	}
	var node infoRuntime
	if json.NewDecoder(response.Body).Decode(&node) != nil {
		return nil
	}
	return &node
}

func redactedSecret(secret string, show bool) string {
	if secret == "" {
		return "(none)"
	}
	if show {
		return secret
	}
	return "<redacted> sha256:" + secretFingerprint(secret)
}

func secretFingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return fmt.Sprintf("%x", sum[:])[:12]
}

// defaultConfigPath returns the most likely config file path.
// Checks /etc/anvil/node-a.toml first, then falls back to anvil.toml in cwd.
func defaultConfigPath() string {
	if _, err := os.Stat("/etc/anvil/node-a.toml"); err == nil {
		return "/etc/anvil/node-a.toml"
	}
	return "anvil.toml"
}

// loadEnvFile reads a simple KEY=VALUE env file and sets any values
// not already present in the environment. Derives the env file path
// from the config path: /etc/anvil/node-a.toml → /etc/anvil/node-a.env
func loadEnvFile(configPath string) {
	for _, entry := range envFileEntries(configPath) {
		// Don't override existing env vars
		if os.Getenv(entry[0]) == "" {
			_ = os.Setenv(entry[0], entry[1])
		}
	}
}

// envFileEntries is the KEY=VALUE pairs of the config's env file, in order.
// A missing or unreadable file has none.
func envFileEntries(configPath string) [][2]string {
	configDir := filepath.Dir(configPath)
	configBase := strings.TrimSuffix(filepath.Base(configPath), filepath.Ext(configPath))
	envPath := filepath.Join(configDir, configBase+".env")

	f, err := os.Open(envPath)
	if err != nil {
		return nil // env file is optional
	}
	defer f.Close()

	var entries [][2]string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		entries = append(entries, [2]string{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])})
	}
	return entries
}
