package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

type legacyOutputKey struct {
	Function string
	Ordinal  int
}

type legacyOutputRegistration struct {
	Printer string
	IDs     []string
}

var storageDoctorIDs = []string{"storage.cap_exceeds_disk", "storage.floor_reached", "storage.public_url_missing", "storage.blocklist", "storage.draining", "storage.price_zero"}

// Every legacy output call transitively reached by cmdDoctor has one entry.
// Ordinals are per function and count pass/warn/fail/skip calls in source order.
var legacyDoctorRegistrations = buildLegacyDoctorRegistry(map[string][]legacyOutputRegistration{
	"cmdDoctor": {
		r("fail", "config.load"), r("pass", "config.load"),
		r("fail", "identity.wif"), r("fail", "identity.wif"), r("pass", "identity.wif"),
		r("fail", "api.auth_token"), r("pass", "api.auth_token"),
		r("warn", "mesh.seeds"), r("pass", "mesh.seeds"), r("warn", "mesh.seed_scheme"),
		r("pass", "version.running"),
		r("fail", dataDirectoryIDs...), r("fail", dataDirectoryIDs...), r("pass", dataDirectoryIDs...), r("warn", "data_dir.owner"),
		r("pass", "systemd.service_active"), r("fail", "systemd.service_active"), r("warn", "systemd.service_active"), r("warn", "systemd.service_active"),
		r("pass", "api.reachable"),
		r("pass", "spv.proofs_stored"), r("warn", "spv.invalid"), r("warn", "status.warning"), r("fail", "api.reachable"),
		r("warn", doctor.IndexCompletionPendingID), r("warn", "overlay.lookup_notify"), r("warn", "overlay.lookup_notify"), r("pass", "overlay.lookup_notify"),
		r("pass", "overlay.lookup_notify"), r("pass", "overlay.lookup_notify"), r("skip", "overlay.lookup_notify"),
		r("pass", "arc.policy"), r("warn", "arc.policy"), r("pass", "whatsonchain.chain_info"), r("warn", "whatsonchain.chain_info"),
		r("pass", "envelope.store"), r("skip", "envelope.store"),
		r("pass", "mesh.seed"), r("warn", "mesh.seed"), r("skip", "wallet.responding"),
		r("skip", "brc121.offered", "brc121.journal"), r("skip", "payment_paths.arc_enabled", "payment_paths.discovery"),
	},
	"writeDoctorLatestRelease": {
		r("warn", "version.latest_release"), r("pass", "version.latest_release"),
		r("pass", "version.latest_release"), r("warn", "version.latest_release"),
	},
	"printDoctorAutomaticUpdateChecks": {
		r("pass", automaticUpdateIDs...), r("warn", automaticUpdateIDs...), r("fail", automaticUpdateIDs...),
	},
	"doctorBRC121": {
		r("warn", "brc121.offered"), r("fail", "brc121.offered"), r("fail", "brc121.offered"),
		r("pass", "brc121.offered"), r("fail", "brc121.journal"), r("pass", "brc121.journal"),
	},
	"doctorConfigWarnings": {r("warn", "config.warnings")}, "printNetworkDoctor": {r("warn", doctor.NetworkID), r("pass", doctor.NetworkID)},
	"doctorDataDirPrivacy": {r("skip", "data_dir.private"), r("skip", "data_dir.private")},
	"doctorDataDirOne": {
		r("skip", "data_dir.private"), r("warn", "data_dir.private"), r("fail", "data_dir.private"), r("pass", "data_dir.private"), r("fail", "data_dir.private"),
		r("warn", "data_dir.private"), r("fail", "data_dir.private"), r("fail", "data_dir.private"), r("pass", "data_dir.private"),
	},
	"doctorConfigFileOne": {
		r("skip", "config.file_secret"), r("pass", "config.file_secret"), r("fail", "config.file_secret"),
		r("warn", "config.file_secret"), r("warn", "config.file_secret"), r("fail", "config.file_secret"), r("pass", "config.file_secret"),
	},
	"doctorBondDisplay": {
		r("warn", "wallet.balance"), r("pass", "wallet.balance"), r("pass", "wallet.balance"),
	},
	"doctorWalletChecks": {r("warn", "wallet.responding")},
	"doctorWalletReport": {
		r("pass", "wallet.responding", "wallet.outputs"),
		r("pass", "wallet.balance"), r("pass", "wallet.balance"), r("warn", "wallet.balance"),
		r("warn", "wallet.funding"),
		r("warn", "wallet.funding"), r("warn", "wallet.funding"), r("warn", "wallet.funding"), r("warn", "wallet.funding"),
		r("pass", "wallet.funding"),
		r("warn", "wallet.responding"), r("pass", "wallet.responding"), r("pass", "wallet.responding"),
		r("warn", "wallet.responding"), r("warn", "wallet.responding"), r("warn", "wallet.responding"), r("warn", "wallet.responding"),
		r("pass", "wallet.responding"), r("pass", "wallet.responding"),
	},
	"doctorNetChecks":           {r("pass", netIDs...), r("warn", netIDs...), r("skip", netIDs...)},
	"doctorGoodNeighbourChecks": {r("skip", "good_neighbour.outbound"), r("skip", "good_neighbour.outbound")},
	"doctorAdvertChecks":        {r("skip", "federation.advert_url"), r("skip", "federation.advert_url")},
	"printNodePostDoctor":       {r("warn", doctor.NodePostID)}, "printRestartScheduledDoctor": {r("pass", doctor.RestartScheduledID)}, "printPeerSilenceDoctor": {r("warn", doctor.PeerSilenceID)},
	"doctorStorageChecks": {
		r("skip", storageDoctorIDs...), r("skip", storageDoctorIDs...), r("skip", storageDoctorIDs...),
		r("skip", storageDoctorIDs...), r("skip", storageDoctorIDs...),
	},
	"doctorChannelsChecks": {
		r("skip", channelDoctorIDs...), r("skip", channelDoctorIDs...), r("skip", channelDoctorIDs...),
	},
	"printSidecarDoctor": {
		r("pass", "sidecar.sample"),
		r("warn", "sidecar.sample"),
	},
	"printChannelsDoctorResults": {
		r("warn", "channels.scheduler"), r("pass", "channels.scheduler"), r("skip", "channels.scheduler"),
		r("warn", "channels.overdue"), r("pass", "channels.overdue"), r("skip", "channels.overdue"),
		r("warn", "channels.near_lock"), r("pass", "channels.near_lock"), r("skip", "channels.near_lock"),
		r("warn", "channels.stale_tip"), r("pass", "channels.stale_tip"), r("skip", "channels.stale_tip"),
		r("skip", "channels.terminal"), r("pass", "channels.terminal"),
		r("warn", "channels.write_uncertain"), r("pass", "channels.write_uncertain"), r("skip", "channels.write_uncertain"),
		r("warn", "channels.recheck"), r("pass", "channels.recheck"), r("skip", "channels.recheck"),
		r("warn", "channels.earnings_refused"), r("pass", "channels.earnings_refused"), r("skip", "channels.earnings_refused"),
	},
	"printStorageDoctorResults": {
		r("warn", "storage.cap_exceeds_disk"), r("pass", "storage.cap_exceeds_disk"), r("skip", "storage.cap_exceeds_disk"),
		r("warn", "storage.floor_reached"), r("pass", "storage.floor_reached"), r("skip", "storage.floor_reached"),
		r("warn", "storage.public_url_missing"), r("pass", "storage.public_url_missing"), r("skip", "storage.public_url_missing"),
		r("fail", "storage.blocklist"), r("pass", "storage.blocklist"), r("skip", "storage.blocklist"),
		r("skip", "storage.draining"), r("pass", "storage.draining"), r("pass", "storage.draining"), r("pass", "storage.draining"),
		r("pass", "storage.price_zero"), r("pass", "storage.price_zero"), r("pass", "storage.price_zero"), r("pass", "storage.price_zero"), r("skip", "storage.price_zero"),
	},
	"printGoodNeighbourResults": {
		r("fail", "good_neighbour.outbound"), r("warn", "good_neighbour.outbound"),
		r("pass", "good_neighbour.outbound"), r("skip", "good_neighbour.outbound"),
		r("warn", "good_neighbour.repeated_logs"), r("warn", "good_neighbour.repeated_logs"),
	},
	"printAdvertResults": {
		r("warn", "federation.advert_url"), r("pass", "federation.advert_url"), r("skip", "federation.advert_url"),
	},
	"doctorDeclaredReindexSuggestions":     {r("warn", "overlay.declared_reindex")},
	"doctorOverlayCompletionStep":          {r("warn", "overlay.index_completion_abandoned"), r("warn", "overlay.index_completion_abandoned"), r("warn", "overlay.index_completion_abandoned"), r("warn", "overlay.index_completion_abandoned"), r("warn", "overlay.index_completion_abandoned")},
	"printDeclaredAdvertRetentionWarnings": {r("warn", "overlay.declared_advert_retention"), r("warn", "overlay.declared_advert_retention")},
	"doctorDeclaredTopicCheck": {
		r("pass", "config.declared_topic"), r("fail", "config.declared_topic"), r("fail", "config.declared_topic"), r("warn", "config.declared_topic"),
	},
	"doctorContentChecks": {
		r("skip", contentIDs...), r("pass", "content.serving"), r("pass", "content.serving"), r("pass", "content.serving"),
		r("warn", "content.scoped_empty"), r("warn", "content.scan_incomplete"), r("warn", "content.origin_cap"),
	},
	"writeDoctorContentIsolationResult": {
		r("skip", "content.isolated_host"), r("pass", "content.isolated_host"),
		r("warn", "content.isolated_host"), r("warn", "content.isolated_host"),
		r("warn", "content.isolated_host"), r("warn", "content.isolated_host"),
	},
	"doctorGatewayChecksWithAPI": {
		r("pass", "gateway.mode"), r("pass", "gateway.enabled"), r("fail", "gateway.sites_file"),
		r("pass", "gateway.sites_file"), r("pass", "gateway.sites_file"), r("skip", "gateway.ordfs_txt"), r("pass", "gateway.ordfs_txt"), r("warn", "gateway.ordfs_txt"),
		r("warn", "gateway.content_scope"), r("warn", "gateway.public_url"), r("pass", "gateway.public_url"), r("pass", "gateway.public_url"), r("warn", "gateway.named_peers"),
		r("pass", "gateway.allowed_peers"), r("warn", "gateway.allowed_peers"), r("warn", "gateway.default_header_fallback"),
	},
	"doctorGatewayScopeTruncated": {
		r("skip", "gateway.scope_truncated"), r("skip", "gateway.scope_truncated"),
		r("warn", "gateway.scope_truncated"), r("pass", "gateway.scope_truncated"),
		r("skip", "gateway.scope_truncated"), r("skip", "gateway.scope_truncated"),
	},
	"doctorGatewayIPs": {
		r("warn", "gateway.api_ips"), r("fail", "gateway.api_ips"), r("pass", "gateway.api_ips"),
		r("warn", "gateway.api_ips"), r("warn", "gateway.api_ips"),
	},
	"doctorGatewayIPCerts": {
		r("fail", "gateway.ip_cert"), r("fail", "gateway.ip_cert"), r("warn", "gateway.ip_cert"), r("pass", "gateway.ip_cert"),
	},
	"doctorBSVNodeChecks": {
		r("skip", "bsv.peer"), r("pass", "bsv.peer"), r("warn", "bsv.peer"), r("fail", "bsv.any_peer"),
	},
	"doctorGatewayMeshChecks": {
		r("pass", "gateway.port_443"), r("warn", "gateway.port_443"), r("pass", "gateway.port_443"), r("warn", "gateway.port_443"),
		r("pass", "mesh.seed_scheme"), r("pass", "mesh.seed_scheme"), r("warn", "mesh.seed_scheme"),
	},
	"doctorGatewayTLSChecksWithAPI": {
		r("pass", "gateway.port_443", "gateway.port_80"), r("fail", "gateway.port_443", "gateway.port_80"),
		r("pass", "gateway.acme_tos"), r("warn", "gateway.acme_tos"),
		r("pass", "gateway.certificate"), r("warn", "gateway.certificate"), r("pass", "gateway.certificate"), r("warn", "gateway.certificate"),
		r("pass", "gateway.acme_replication"), r("warn", "gateway.acme_replication"), r("skip", "gateway.acme_replication"),
	},
	"doctorAcmeDirOwnershipAndMode":      {r("fail", "gateway.acme_dir_mode"), r("fail", "gateway.acme_dir_owner")},
	"doctorHeaderRules":                  {r("pass", "headers.rules_enforced"), r("warn", "headers.rules_enforced")},
	"doctorHeaderStatus":                 {r("pass", "headers.height"), r("pass", "headers.sync_lag"), r("warn", "headers.sync_lag")},
	"doctorAvailableAPIExtras":           {r("warn", "overlay.member_sync", "overlay.member_peer"), r("pass", "api.cors"), r("warn", "api.cors")},
	"doctorUnavailableAPIExtras":         {r("skip", "api.cors"), r("skip", "x402.discovery")},
	"doctorLiveMeshPeers":                {r("skip", "mesh.live_peers"), r("skip", "mesh.live_peers"), r("pass", "mesh.live_peers"), r("warn", "mesh.live_peers")},
	"doctorX402DiscoveryCheckWithReport": {r("pass", "x402.discovery"), r("fail", "x402.discovery"), r("skip", "x402.discovery"), r("skip", "x402.discovery")},
	"doctorPaymentPathCheckWithReport": {
		r("warn", "payment_paths.arc_enabled"), r("pass", "payment_paths.arc_enabled", "payment_paths.discovery"),
		r("pass", "payment_paths.discovery"), r("warn", "payment_paths.discovery"),
		r("skip", "payment_paths.discovery"), r("skip", "payment_paths.discovery"),
	},
	"reportDoctorConnectedPeers": {
		r("warn", "mesh.live_peers"), r("warn", "mesh.live_peers"), r("warn", "mesh.live_peers"), r("pass", "mesh.live_peers"),
	},
	"doctorPaymentPathCheckWithDiscovery": {
		r("warn", "payment_paths.arc_enabled"), r("pass", "payment_paths.arc_enabled", "payment_paths.discovery"),
		r("warn", "payment_paths.discovery"),
	},
	"doctorX402DiscoveryCheck": {
		r("pass", "x402.discovery"), r("fail", "x402.discovery"), r("pass", "x402.discovery"),
	},
	"doctorRemovedProofSchemeCheck": {r("warn", "config.deprecated_proof_scheme")},
	"runSelfHealingChecksWithAPI": {
		r("warn", "process.orphan"), r("pass", "process.orphan"), r("fail", "process.orphan"),
		r("warn", "systemd.crash_loop"), r("fail", "systemd.crash_loop"), r("fail", "headers.prev_hash_mismatch"),
		r("skip", headerIntegrityIDs...), r("fail", "systemd.private_tmp"), r("fail", "binary.version_match"), r("pass", "binary.version_match"), r("skip", "binary.version_match"),
	},
	"checkHeaderIntegrity": {r("fail", headerIntegrityIDs...)},
})
var dataDirectoryIDs = []string{
	"data_dir.headers", "data_dir.envelopes", "data_dir.overlay", "data_dir.wallet", "data_dir.invoices", "data_dir.proofs",
}

var automaticUpdateIDs = []string{
	"automatic_update.units", "automatic_update.desired_state", "automatic_update.observation", "automatic_update.trusted_key",
	"automatic_update.generation", "automatic_update.node_agreement", "automatic_update.drop_ins", "automatic_update.remediation",
}

var netIDs = []string{"net.proxy_mode", "net.proxy_answering", "net.onion_endpoints", "net.local_endpoints"}

var channelDoctorIDs = []string{"channels.scheduler", "channels.overdue", "channels.near_lock", "channels.stale_tip", "channels.terminal", "channels.write_uncertain", "channels.recheck", "channels.earnings_refused"}
var contentIDs = []string{"content.serving", "content.scoped_empty", "content.scan_incomplete", "content.origin_cap"}
var headerIntegrityIDs = []string{"headers.prev_hash_mismatch", "headers.checkpoint", "headers.rules_damage"}

func r(printer string, ids ...string) legacyOutputRegistration {
	return legacyOutputRegistration{Printer: printer, IDs: ids}
}

func buildLegacyDoctorRegistry(functions map[string][]legacyOutputRegistration) map[legacyOutputKey]legacyOutputRegistration {
	registry := make(map[legacyOutputKey]legacyOutputRegistration)
	for function, registrations := range functions {
		for index, registration := range registrations {
			registry[legacyOutputKey{Function: function, Ordinal: index + 1}] = registration
		}
	}
	return registry
}

func TestEveryLegacyDoctorCheckHasStructuredRegistration(t *testing.T) {
	sources := legacyDoctorSources(t)
	if problems := validateLegacyDoctorRegistry(sources); len(problems) > 0 {
		t.Fatal(strings.Join(problems, "\n"))
	}
}

func TestLegacyDoctorRegistryRejectsUnregisteredOutputCall(t *testing.T) {
	t.Run("direct call", func(t *testing.T) {
		sources := legacyDoctorSources(t)
		for path, source := range sources {
			marker := "func cmdDoctor(args []string) {"
			if !strings.Contains(source, marker) {
				continue
			}
			sources[path] = strings.Replace(source, marker, marker+"\n\tpass(\"unregistered fixture\")", 1)
			if problems := validateLegacyDoctorRegistry(sources); len(problems) == 0 {
				t.Fatal("an added legacy output call passed the registry gate")
			}
			return
		}
		t.Fatal("cmdDoctor source was not found")
	})
	t.Run("transitive helper in another file", func(t *testing.T) {
		sources := legacyDoctorSources(t)
		marker := "func doctorAvailableAPIExtras(apiURL string, response map[string]interface{}) {"
		inserted := false
		for path, source := range sources {
			if !strings.Contains(source, marker) {
				continue
			}
			sources[path] = strings.Replace(source, marker, marker+"\n\tregistryTransitiveFixture()", 1)
			inserted = true
			break
		}
		if !inserted {
			t.Fatal("doctorAvailableAPIExtras source was not found")
		}
		sources["registry_transitive_fixture.go"] = "package main\nfunc registryTransitiveFixture() { pass(\"unregistered transitive fixture\") }\n"
		problems := validateLegacyDoctorRegistry(sources)
		if len(problems) == 0 {
			t.Fatal("an added transitive legacy output call passed the registry gate")
		}
		if !strings.Contains(strings.Join(problems, "\n"), "registryTransitiveFixture#1") {
			t.Fatalf("registry rejected the fixture for the wrong reason: %v", problems)
		}
	})
}

func validateLegacyDoctorRegistry(sources map[string]string) []string {
	sites, err := legacyDoctorOutputSites(sources)
	if err != nil {
		return []string{err.Error()}
	}
	known := make(map[string]doctor.Definition)
	for _, def := range doctor.Manifest() {
		known[def.ID] = def
	}
	registeredIDs := make(map[string]bool)
	problems := make([]string, 0)
	for key, printer := range sites {
		registration, ok := legacyDoctorRegistrations[key]
		if !ok {
			problems = append(problems, fmt.Sprintf("unregistered legacy output %s#%d (%s)", key.Function, key.Ordinal, printer))
			continue
		}
		if registration.Printer != printer {
			problems = append(problems, fmt.Sprintf("legacy output %s#%d uses %s, registry says %s", key.Function, key.Ordinal, printer, registration.Printer))
		}
		if len(registration.IDs) == 0 {
			problems = append(problems, fmt.Sprintf("legacy output %s#%d has no structured ID", key.Function, key.Ordinal))
		}
		for _, id := range registration.IDs {
			_, knownStatic := known[id]
			// The side-car family has no fallback row. Check a concrete ID
			// against the same sanitizer that handles configured rows.
			_, knownSidecar := doctor.SanitizeResult(doctor.Result{ID: id, Status: doctor.StatusOK})
			if !knownStatic && (id != "sidecar.sample" || !knownSidecar) {
				problems = append(problems, fmt.Sprintf("legacy output %s#%d registers unknown ID %s", key.Function, key.Ordinal, id))
			}
			registeredIDs[id] = true
		}
	}
	for key := range legacyDoctorRegistrations {
		if _, ok := sites[key]; !ok {
			problems = append(problems, fmt.Sprintf("stale legacy output registration %s#%d", key.Function, key.Ordinal))
		}
	}
	for id, def := range known {
		if registeredIDs[id] || def.RootOnly {
			continue
		}
		if def.FallbackCode != doctor.CodeNotApplicable && def.FallbackCode != doctor.CodeNotConfigured && def.FallbackCode != doctor.CodeUnavailable {
			problems = append(problems, fmt.Sprintf("structured ID %s has neither a legacy call site nor a closed fallback", id))
		}
	}
	sort.Strings(problems)
	return problems
}

func legacyDoctorSources(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sources := make(map[string]string)
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sources[path] = string(raw)
	}
	return sources
}

func legacyDoctorOutputSites(sources map[string]string) (map[legacyOutputKey]string, error) {
	functions := make(map[string]*ast.FuncDecl)
	for path, source := range sources {
		parsed, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
		if err != nil {
			return nil, err
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if ok && function.Recv == nil && function.Body != nil {
				functions[function.Name.Name] = function
			}
		}
	}
	printers := map[string]bool{"pass": true, "warn": true, "fail": true, "skip": true}
	sites := make(map[legacyOutputKey]string)
	seen := make(map[string]bool)
	queue := []string{"cmdDoctor"}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		function := functions[name]
		if function == nil {
			continue
		}
		ordinal := 0
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			if printers[callee.Name] {
				ordinal++
				sites[legacyOutputKey{Function: name, Ordinal: ordinal}] = callee.Name
			}
			if functions[callee.Name] != nil && !seen[callee.Name] {
				queue = append(queue, callee.Name)
			}
			return true
		})
	}
	return sites, nil
}
