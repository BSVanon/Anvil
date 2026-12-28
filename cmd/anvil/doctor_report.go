package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

var lookupDoctorDaemonUser = user.Lookup

// lookupDoctorDaemonGroup finds the group the unit runs with (Group=anvil).
var lookupDoctorDaemonGroup = user.LookupGroup

func baseDoctorInputs(cfg *config.Config) doctor.Inputs {
	inputs := doctor.Inputs{
		Configured:          true,
		ConfigLoaded:        true,
		Version:             anvilversion.Version,
		ConfigWarnings:      len(cfg.Warnings),
		DeprecatedSettings:  len(config.RemovedProofSchemeSettingsAtNonDefault(cfg)),
		WIFPresent:          cfg.Identity.WIF != "",
		AuthTokenPresent:    cfg.API.AuthToken != "",
		MeshSeeds:           append([]string(nil), cfg.Mesh.Seeds...),
		BSVNodes:            append([]string(nil), cfg.BSV.Nodes...),
		HeaderRulesEnforced: cfg.BSV.HeaderRulesEnforce,
		DataDir:             cfg.Node.DataDir,
		TxFolder:            cfg.Content.TxFolder,
		CheckOwnership:      true,
		DaemonUID:           uint32(os.Geteuid()), // #nosec G115 -- Unix uid is non-negative and bounded.
		WalletConfigured:    cfg.Identity.WIF != "",
		MempoolConfigured:   cfg.Mempool.Enabled,
		PaymentsConfigured:  hasConfiguredRoutePrice(cfg, api.HandlerPricedPaths()...),
		GatewayEnabled:      cfg.Gateway.Enabled,
		Mode:                cfg.Node.Mode,
		APIHost:             cfg.Gateway.APIHost,
		APIIPs:              append([]string(nil), cfg.Gateway.APIIPs...),
		GatewayInterfaceIPs: readGatewayInterfaceIPs,
		HTTPSListen:         cfg.Gateway.HTTPSListen,
		HTTPListen:          cfg.Gateway.HTTPListen,
		ACMETOSAccepted:     cfg.Gateway.AcceptTOS,
		IPACMEEnabled:       cfg.Gateway.IPTLS == "acme",
		NamedPeerCount:      len(cfg.Overlay.NamedPeers),
		AllowedPeerCount:    len(cfg.Mesh.AllowedPeers),
		MeshClosed:          cfg.Mesh.Closed,
		PublicURLPresent:    cfg.Node.PublicURL != "",
		ContentMode:         cfg.Content.Serve,
		ContentIsolatedHost: cfg.Content.IsolatedHost,
		NodeIdentity:        doctorContentIsolationIdentity(cfg.Identity.WIF),
		IsolationProbe:      probeContentIsolationIdentity,
		GatewayContentScope: cfg.Gateway.ContentScope,
		PortBound:           reportPortBound,
		Probe:               reportHTTPProbe,
		LatestRelease:       reportLatestRelease,
		UpgradeObservation:  readDoctorUpdateObservation,
		UpgradePolicyMatch:  doctorUpgradePolicyCurrent,
		ExternalCache:       doctor.NewExternalCache(),
		ARCEnabled:          cfg.ARC.Enabled,
		ARCPolicyURL:        strings.TrimRight(cfg.ARC.URL, "/") + "/v1/policy",
		ChainInfoURL:        cfg.Chain().WhatsOnChainURL + "/chain/info",
		SeedProbeURLs: func(seed string) []string {
			endpoints := meshSeedAPIs(seed, cfg.Overlay.NamedPeers, cfg.BSV.HeaderFallbackPeers)
			for i := range endpoints {
				endpoints[i] += "/status"
			}
			return endpoints
		},
		LocalResults: doctorConfigResults(cfg),
		KnownSecrets: doctorKnownSecrets(cfg),
	}
	for _, peer := range cfg.BSV.HeaderFallbackPeers {
		if config.IsDefaultHeaderFallbackPeer(peer) {
			inputs.DefaultFallback = true
			break
		}
	}
	inputs.PublicURLPublishers, inputs.PublicURLUnchosen = publicURLPublishers(cfg)
	return inputs
}

func doctorConfigResults(cfg *config.Config) []doctor.Result {
	results := []doctor.Result{doctorOHTTPKeyResult(cfg)}
	state := operations.List(filepath.Join(cfg.Node.DataDir, "topics"), v3engine.ReservedTopicNames())
	if len(state.Loaded) == 0 && len(state.Refused) == 0 {
		return append(results, doctor.Result{ID: "config.declared_topic", Status: doctor.StatusOK, Summary: "declared topics are valid"})
	}
	for _, item := range state.Loaded {
		results = append(results, doctorDeclaredTopicResult(item))
	}
	for _, refused := range state.Refused {
		results = append(results, doctor.Result{
			ID: "config.declared_topic", Status: doctor.StatusFail, Summary: "a declared topic was refused",
			Fields: map[string]any{"item": filepath.Base(refused.File), "code": refused.Code},
		})
	}
	return results
}

func doctorOHTTPKeyResult(cfg *config.Config) doctor.Result {
	if !cfg.OHTTP.Enabled {
		return doctor.Result{ID: "ohttp.key_unreadable", Status: doctor.StatusSkipped, Code: doctor.CodeNotApplicable}
	}
	if err := ohttpgateway.CheckKeyFile(filepath.Join(cfg.Node.DataDir, "ohttp")); err != nil {
		return doctor.Result{ID: "ohttp.key_unreadable", Status: doctor.StatusFail, Summary: "OHTTP key file cannot be read or decoded"}
	}
	return doctor.Result{ID: "ohttp.key_unreadable", Status: doctor.StatusOK, Summary: "OHTTP key file is readable"}
}

func cliDoctorInputs(cfg *config.Config) doctor.Inputs {
	inputs := baseDoctorInputs(cfg)
	inputs.Sidecars = cliSidecarDiagnostics(cfg)
	inputs.SidecarStateCode, inputs.SidecarHeld = cliSidecarState(cfg)
	inputs.LocalResults = append(inputs.LocalResults, doctorAutomaticResults(cfg)...)
	inputs.LocalResults = append(inputs.LocalResults, doctorNetResults(cfg)...)
	inputs.LocalResults = append(inputs.LocalResults, doctorNetworkResults(cfg)...)
	inputs.LocalResults = append(inputs.LocalResults, doctorReportRegisteredHealth(cfg, inputs)...)
	txtResolver := gateway.NewResolver(gateway.ResolverConfig{})
	inputs.TXTLookup = func(ctx context.Context, host string) bool {
		_, ok := txtResolver.Lookup(ctx, host, false)
		return ok
	}
	// The CLI may be running under sudo, so it always resolves the daemon
	// account instead of comparing ownership with the caller.
	account, lookupErr := lookupDoctorDaemonUser("anvil")
	var uid uint64
	var parseErr error
	if lookupErr == nil {
		uid, parseErr = strconv.ParseUint(account.Uid, 10, 32)
	}
	if lookupErr != nil || parseErr != nil {
		inputs.CheckOwnership = false
	} else {
		inputs.CheckOwnership = true
		inputs.DaemonUID = uint32(uid)
	}
	entries, err := gatewaySiteEntries(
		cfg.Gateway.SitesFile,
		gateway.RegistrationFile(cfg.Node.DataDir),
		gateway.OperatorSitesFile(cfg.Node.DataDir),
	)
	if err == nil {
		inputs.SiteHostsKnown = true
		for _, entry := range entries {
			if entry.Kind == "domain" {
				inputs.SiteHosts = append(inputs.SiteHosts, entry.Value)
			}
		}
	}
	if cache, ok := gateway.OpenCacheIfExists(filepath.Join(cfg.Node.DataDir, "acme")); ok {
		inputs.CertificateState = func(ctx context.Context, host string) doctor.CertificateState {
			state := cache.SiteCertState(ctx, host)
			return doctor.CertificateState{Present: state.Present, NotAfter: state.NotAfter, LastError: state.LastError}
		}
	}
	return inputs
}

func reportPortBound(ctx context.Context, address string) bool {
	connection, err := netguard.LoopbackDialer(500*time.Millisecond)(ctx, "tcp", "127.0.0.1"+normalizePort(address))
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}

func reportHTTPProbe(ctx context.Context, endpoint string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := probeHTTP(endpoint, 2*time.Second).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 400 {
		return errors.New("probe failed")
	}
	return nil
}

func reportLatestRelease(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI, nil)
	if err != nil {
		return "", err
	}
	response, err := trustedHTTP(2 * time.Second).Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", errors.New("release probe failed")
	}
	var value struct {
		Tag string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&value); err != nil || value.Tag == "" {
		return "", errors.New("release metadata invalid")
	}
	return value.Tag, nil
}

func printDoctorReportJSON(configPath string) {
	printDoctorReportJSONTo(os.Stdout, configPath, func(cfg *config.Config) doctor.Inputs {
		inputs := cliDoctorInputs(cfg)
		inputs.RootObservation = cliRootObservation(configPath, cfg) // nil unless run as root
		return inputs
	})
}

func printDoctorReportJSONTo(out io.Writer, configPath string, inputsFor func(*config.Config) doctor.Inputs) {
	loadEnvFile(configPath)
	cfg, err := config.Load(configPath)
	err = withRootHint(err)
	if err != nil {
		fatal("config: " + err.Error())
	}
	mustConfigureNetwork(cfg)
	rememberOperatorNode(cfg)
	report := doctor.Collect(context.Background(), inputsFor(cfg))
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(true)
	_ = encoder.Encode(report)
}
