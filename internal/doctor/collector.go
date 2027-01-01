package doctor

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// Inputs contains daemon-safe facts and bounded probes. Its zero value produces skipped and root-only results.
type Inputs struct {
	Now                 func() time.Time
	Configured          bool
	Version             string
	ConfigLoaded        bool
	ConfigWarnings      int
	DeprecatedSettings  int
	WIFPresent          bool
	AuthTokenPresent    bool
	MeshSeeds           []string
	BSVNodes            []string
	HeaderRulesEnforced bool
	DataDir             string
	TxFolder            string
	CheckOwnership      bool
	DaemonUID           uint32
	WalletConfigured    bool
	MempoolConfigured   bool
	PaymentsConfigured  bool
	BRC121Observed      bool
	GatewayEnabled      bool
	Mode                string
	APIHost             string
	APIIPs              []string
	GatewayInterfaceIPs func() ([]netip.Addr, error)
	SiteHosts           []string
	SiteHostsKnown      bool
	HTTPSListen         string
	HTTPListen          string
	ACMETOSAccepted     bool
	IPACMEEnabled       bool
	NamedPeerCount      int
	AllowedPeerCount    int
	MeshClosed          bool
	PublicURLPresent    bool
	PublicURLPublishers []string // gateway.public_url: the paths that publish node.public_url
	PublicURLUnchosen   []string // gateway.public_url: those a closed-intent node did not choose (warn)
	DefaultFallback     bool
	ContentMode         string
	ContentIsolatedHost string
	NodeIdentity        string
	IsolationProbe      func(context.Context, string) (string, error)
	GatewayContentScope string
	ContentObserved     bool
	ContentOrigins      int
	ContentIncomplete   int
	ContentRefused      int
	StatFS              StatFSFunc
	Resolver            DNSResolver
	DNSCache            *DNSCache
	TXTLookup           func(context.Context, string) bool
	CertificateState    CertificateStateFunc
	CertificateCache    *CertificateCache
	Probe               ProbeFunc
	LatestRelease       LatestReleaseFunc
	UpgradeObservation  func() *updatepolicy.Observed
	UpgradePolicyMatch  func(context.Context, updatepolicy.Effective) bool
	ExternalCache       *ExternalCache
	ARCEnabled          bool
	ARCPolicyURL        string
	ChainInfoURL        string
	SeedProbeURLs       func(string) []string
	PortBound           func(context.Context, string) bool
	Sidecars            []sidecar.Diagnostic
	SidecarStateCode    string
	SidecarHeld         sidecar.HeldEnvelopeTopics // envelope topics held while the state is unavailable
	LocalResults        []Result
	IdentityEvidence    func() health.IdentityEvidenceStatus
	IdentityIndex       func() health.IdentityIndexStatus
	RootObservation     []Result
	KnownSecrets        []string
	// PaymentDiscovery observes whether any route charges and whether discovery covers every charged route.
	PaymentDiscovery func(context.Context) (configured, present bool)
}

// Collect evaluates the shared manifest and returns sanitized results in order.
func Collect(ctx context.Context, inputs Inputs) Report {
	now := time.Now().UTC()
	if inputs.Now != nil {
		now = inputs.Now().UTC()
	}
	if inputs.StatFS == nil {
		inputs.StatFS = systemStatFS
	}
	overrides := make(map[string][]Result)
	put := func(result Result) { overrides[result.ID] = append(overrides[result.ID], result) }
	putOne := func(result Result) { overrides[result.ID] = []Result{result} }
	if inputs.Configured {
		collectConfig(inputs, putOne)
		collectDirectories(inputs, putOne)
		collectGateway(ctx, inputs, putOne)
		collectContent(inputs, putOne)
		putOne(ContentIsolationResult(ctx, inputs))
		collectApplicability(inputs, putOne)
		collectPayments(ctx, inputs, putOne)
		put(diskResult("data_dir", inputs.DataDir, inputs.StatFS))
		put(diskResult("tx_folder", inputs.TxFolder, inputs.StatFS))
	}
	externalCtx, cancelExternal := context.WithTimeout(ctx, 5*time.Second)
	defer cancelExternal()
	if inputs.Configured {
		if inputs.GatewayEnabled {
			collectGatewayIPChecks(inputs, now, put)
			for _, result := range dnsResults(inputs.APIHost, inputs.SiteHosts, inputs.Resolver, inputs.DNSCache, now, externalCtx) {
				put(result)
			}
			for _, result := range txtResults(externalCtx, inputs.SiteHosts, inputs.TXTLookup) {
				put(result)
			}
			hosts, _ := normalizedHosts(inputs.APIHost, inputs.SiteHosts)
			for _, result := range inputs.CertificateCache.results(externalCtx, hosts, inputs.CertificateState, now) {
				put(result)
			}
		}
		for _, result := range collectExternal(externalCtx, inputs, now) {
			put(result)
		}
		for _, result := range collectBSVPeers(externalCtx, inputs, now) {
			put(result)
		}
	}
	externalIDs := make(map[string]bool)
	addObservation := func(result Result, root bool) {
		def, known := definition(result.ID)
		if !known || def.RootOnly && !root {
			return
		}
		if !externalIDs[result.ID] {
			overrides[result.ID] = nil
			externalIDs[result.ID] = true
		}
		overrides[result.ID] = append(overrides[result.ID], result)
	}
	for _, result := range inputs.LocalResults {
		addObservation(result, false)
	}
	for _, result := range inputs.RootObservation {
		addObservation(result, true)
	}
	results := make([]Result, 0, len(manifest)+len(inputs.SiteHosts)*2)
	variants := secretVariants(inputs.KnownSecrets)
	for _, def := range manifest {
		items := overrides[def.ID]
		if len(items) == 0 {
			if def.Optional {
				continue
			}
			items = []Result{fallbackResult(def, inputs.Configured)}
		}
		for _, item := range items {
			if safe, ok := sanitizeResult(item, variants); ok {
				results = append(results, safe)
			}
		}
	}
	results = append(results, sidecarResults(inputs.Sidecars, inputs.SidecarStateCode, inputs.SidecarHeld, variants)...)
	sortResults(results)
	return Report{Healthy: HealthyResults(results), GeneratedAt: now.Truncate(time.Second), Results: results}
}

func collectConfig(inputs Inputs, put func(Result)) {
	configStatus, configSummary := StatusFail, "configuration is unavailable"
	if inputs.ConfigLoaded {
		configStatus, configSummary = StatusOK, "configuration is loaded"
	}
	put(Result{ID: "config.load", Status: configStatus, Summary: configSummary})
	warningStatus, warningSummary := StatusOK, "configuration has no recorded warnings"
	if inputs.ConfigWarnings > 0 {
		warningStatus, warningSummary = StatusWarn, "configuration has recorded warnings"
	}
	put(Result{ID: "config.warnings", Status: warningStatus, Summary: warningSummary, Fields: map[string]any{"count": inputs.ConfigWarnings}})
	deprecatedStatus, deprecatedSummary := StatusOK, "removed proof settings are absent"
	if inputs.DeprecatedSettings > 0 {
		deprecatedStatus, deprecatedSummary = StatusWarn, "removed proof settings remain configured"
	}
	put(Result{ID: "config.deprecated_proof_scheme", Status: deprecatedStatus, Summary: deprecatedSummary, Fields: map[string]any{"count": inputs.DeprecatedSettings}})
	put(optionalPresenceResult("identity.wif", inputs.WIFPresent))
	put(optionalPresenceResult("api.auth_token", inputs.AuthTokenPresent))
	seedStatus, seedSummary := StatusOK, "mesh seeds are configured"
	if len(inputs.MeshSeeds) == 0 {
		seedStatus, seedSummary = StatusWarn, "no mesh seeds are configured"
	}
	put(Result{ID: "mesh.seeds", Status: seedStatus, Summary: seedSummary, Fields: map[string]any{"count": len(inputs.MeshSeeds)}})
	nonWSS := 0
	if !inputs.GatewayEnabled {
		for _, seed := range inputs.MeshSeeds {
			if !strings.HasPrefix(strings.ToLower(seed), "wss://") {
				nonWSS++
			}
		}
	}
	schemeStatus, schemeSummary := StatusOK, "mesh seed schemes are secure"
	if nonWSS > 0 {
		schemeStatus, schemeSummary = StatusWarn, "one or more mesh seeds do not use wss"
	}
	put(Result{ID: "mesh.seed_scheme", Status: schemeStatus, Summary: schemeSummary, Fields: map[string]any{"count": nonWSS}})
	rulesStatus, rulesSummary := StatusOK, "header rules are enforced"
	if !inputs.HeaderRulesEnforced {
		rulesStatus, rulesSummary = StatusWarn, "header rules are not enforced"
	}
	put(Result{ID: "headers.rules_enforced", Status: rulesStatus, Summary: rulesSummary, Fields: map[string]any{"enabled": inputs.HeaderRulesEnforced}})
	if inputs.Version != "" {
		put(Result{ID: "version.running", Status: StatusOK, Summary: "running version is available", Fields: map[string]any{"version": inputs.Version}})
	}
}

func optionalPresenceResult(id string, present bool) Result {
	status := StatusWarn
	code := CodeNotConfigured
	if present {
		status = StatusOK
		code = ""
	}
	return Result{ID: id, Status: status, Code: code, Fields: map[string]any{"present": present}}
}

func collectDirectories(inputs Inputs, put func(Result)) {
	for _, name := range []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs"} {
		id := "data_dir." + name
		if (name == "wallet" || name == "invoices") && !inputs.WalletConfigured {
			put(skippedResult(id, CodeNotApplicable))
			continue
		}
		path := filepath.Join(inputs.DataDir, name)
		info, err := os.Stat(path)
		present := err == nil && info.IsDir()
		status, summary := StatusOK, "data directory is present"
		if !present {
			status, summary = StatusFail, "data directory is absent or invalid"
		}
		put(Result{ID: id, Status: status, Summary: summary, Fields: map[string]any{"present": present}})
	}
	if !inputs.CheckOwnership {
		put(skippedResult("data_dir.owner", CodeUnavailable))
		return
	}
	info, err := os.Stat(inputs.DataDir)
	matches := false
	if err == nil {
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			matches = stat.Uid == inputs.DaemonUID
		}
	}
	status, summary := StatusOK, "data directory ownership matches the daemon"
	if !matches {
		status, summary = StatusWarn, "data directory ownership differs from the daemon"
	}
	put(Result{ID: "data_dir.owner", Status: status, Summary: summary, Fields: map[string]any{"matches_daemon": matches}})
}

func collectGatewayAPIIPs(inputs Inputs, put func(Result)) {
	const id = "gateway.api_ips"
	if len(inputs.APIIPs) == 0 {
		put(skippedResult(id, CodeNotConfigured))
		return
	}
	var local []netip.Addr
	var readable bool
	if inputs.GatewayInterfaceIPs != nil {
		var err error
		local, err = inputs.GatewayInterfaceIPs()
		readable = err == nil
	}
	for _, value := range inputs.APIIPs {
		ip, _ := netip.ParseAddr(value)
		result := Result{ID: id, Status: StatusWarn}
		if ip.IsValid() {
			result.Fields = map[string]any{"ip": ip.WithZone("").String()}
		}
		switch {
		case !config.IsPublicGatewayIP(ip):
			result.Status = StatusFail
		case !readable:
			result.Code = CodeUnavailable
		case slices.Contains(local, ip):
			result.Status = StatusOK
		}
		put(result)
	}
}

func collectGateway(ctx context.Context, inputs Inputs, put func(Result)) {
	mode := inputs.Mode
	if mode == "" {
		mode = "standard"
	}
	put(Result{ID: "gateway.mode", Status: StatusOK, Summary: "node mode is configured", Fields: map[string]any{"mode": mode}})
	put(Result{ID: "gateway.enabled", Status: StatusOK, Summary: "gateway state is configured", Fields: map[string]any{"enabled": inputs.GatewayEnabled}})
	if !inputs.GatewayEnabled {
		skipGateway(put)
		return
	}
	siteStatus, siteSummary := StatusOK, "live gateway site set is available"
	if !inputs.SiteHostsKnown {
		siteStatus, siteSummary = StatusWarn, "live gateway site set is unavailable"
	}
	put(Result{ID: "gateway.sites_file", Status: siteStatus, Summary: siteSummary, Fields: map[string]any{"count": len(inputs.SiteHosts)}})
	put(warnWhenZero("gateway.named_peers", inputs.NamedPeerCount, "named overlay peers are configured", "no named overlay peers are configured"))
	put(gatewayAllowedPeers(inputs))
	put(gatewayPublicURL(inputs))
	fallbackStatus, fallbackSummary := StatusOK, "default header fallback is absent"
	if inputs.NamedPeerCount > 0 && inputs.DefaultFallback {
		fallbackStatus, fallbackSummary = StatusWarn, "default header fallback is configured"
	}
	put(Result{ID: "gateway.default_header_fallback", Status: fallbackStatus, Summary: fallbackSummary, Fields: map[string]any{"present": inputs.DefaultFallback}})
	tosStatus, tosSummary := StatusOK, "ACME terms are accepted"
	if !inputs.ACMETOSAccepted {
		tosStatus, tosSummary = StatusWarn, "ACME terms are not accepted"
	}
	put(Result{ID: "gateway.acme_tos", Status: tosStatus, Summary: tosSummary, Fields: map[string]any{"accepted": inputs.ACMETOSAccepted}})
	scope := inputs.GatewayContentScope
	if scope == "" {
		scope = "site"
	}
	scopeStatus, scopeSummary := StatusOK, "gateway content scope is restricted"
	if scope == "any" {
		scopeStatus, scopeSummary = StatusWarn, "gateway content scope is unrestricted"
	}
	put(Result{ID: "gateway.content_scope", Status: scopeStatus, Summary: scopeSummary, Fields: map[string]any{"mode": scope}})
	put(warnWhenZero("gateway.acme_replication", inputs.AllowedPeerCount, "ACME challenge replication has peers", "ACME challenge replication has no peers"))
	collectACMEDirectory(inputs, put)
	for _, port := range []struct{ id, address string }{{"gateway.port_443", inputs.HTTPSListen}, {"gateway.port_80", inputs.HTTPListen}} {
		if port.address == "" || inputs.PortBound == nil {
			code := CodeUnavailable
			if port.address == "" {
				code = CodeNotConfigured
			}
			put(Result{ID: port.id, Status: StatusSkipped, Code: code, Fields: map[string]any{"configured": port.address != ""}})
			continue
		}
		bound := inputs.PortBound(ctx, port.address)
		status, summary := StatusOK, "configured gateway listener is bound"
		if !bound {
			status, summary = StatusFail, "configured gateway listener is unbound"
		}
		put(Result{ID: port.id, Status: status, Summary: summary, Fields: map[string]any{"configured": true, "bound": bound}})
	}
}

func collectACMEDirectory(inputs Inputs, put func(Result)) {
	info, err := os.Stat(filepath.Join(inputs.DataDir, "acme"))
	if err != nil {
		put(skippedResult("gateway.acme_dir_mode", CodeNotConfigured))
		put(skippedResult("gateway.acme_dir_owner", CodeNotConfigured))
		return
	}
	compliant := info.IsDir() && info.Mode().Perm() == 0700
	modeStatus, modeSummary := StatusOK, "certificate cache mode is restricted"
	if !compliant {
		modeStatus, modeSummary = StatusFail, "certificate cache mode is not restricted"
	}
	put(Result{ID: "gateway.acme_dir_mode", Status: modeStatus, Summary: modeSummary, Fields: map[string]any{"compliant": compliant}})
	if !inputs.CheckOwnership {
		put(skippedResult("gateway.acme_dir_owner", CodeUnavailable))
		return
	}
	matches := false
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		matches = stat.Uid == inputs.DaemonUID
	}
	ownerStatus, ownerSummary := StatusOK, "certificate cache owner matches the daemon"
	if !matches {
		ownerStatus, ownerSummary = StatusFail, "certificate cache owner differs from the daemon"
	}
	put(Result{ID: "gateway.acme_dir_owner", Status: ownerStatus, Summary: ownerSummary, Fields: map[string]any{"matches_daemon": matches}})
}

func warnWhenZero(id string, count int, yes, no string) Result {
	status, summary := StatusOK, yes
	if count == 0 {
		status, summary = StatusWarn, no
	}
	return Result{ID: id, Status: status, Summary: summary, Fields: map[string]any{"count": count}}
}

func contentServingResult(mode string) Result {
	if mode == "" {
		mode = "all"
	}
	return Result{ID: "content.serving", Status: StatusOK, Summary: "content serving mode is configured", Fields: map[string]any{"mode": mode}}
}
