package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

func cmdDoctor(args []string) {
	options := parseDoctorOptions(args)
	if options.locksOnly {
		runLocksOnly()
		return
	}
	if options.writeRootObservation {
		cmdDoctorWriteRootObservation()
		return
	}
	if options.reportJSON {
		printDoctorReportJSON(options.configPath)
		finishDoctorCommandObservation(options)
		return
	}
	if options.jsonOut {
		loadEnvFile(options.configPath)
		cfg, err := config.Load(options.configPath)
		err = withRootHint(err)
		if err != nil {
			fatal("config: " + err.Error())
		}
		mustConfigureNetwork(cfg)
		rememberOperatorNode(cfg)
		result := map[string]any{"warnings": cfg.Warnings}
		apiURL := fmt.Sprintf("http://127.0.0.1%s", normalizePort(cfg.Node.APIListen))
		if rows := jsonDeclaredAdvertRetentionResults(cfg, apiURL); len(rows) != 0 {
			result["advertisement_retention"] = rows
		}
		if rows := cliSidecarDiagnostics(cfg); len(rows) != 0 {
			result["sidecars"] = rows
		}
		if code := cliSidecarStateCode(cfg); code != "" {
			result["sidecar_state"] = code
		}
		if rows := cliNodePostDoctor(cfg); len(rows) != 0 {
			result["results"] = rows
		}
		_ = json.NewEncoder(os.Stdout).Encode(result)
		finishDoctorRootObservation(false)
		return
	}

	// Default mode since v2.3.0: fix-interactive. Operator gets y/N per
	// finding unless they explicitly pass --no-fix OR they pass --yes
	// (apply all).
	fix := !options.noFix

	loadEnvFile(options.configPath)

	fmt.Println("=== Anvil Doctor ===")
	switch {
	case options.noFix:
		fmt.Println("  mode: diagnose only")
	case options.yes:
		fmt.Println("  mode: diagnose + auto-fix (no prompts)")
	default:
		fmt.Println("  mode: diagnose + interactive fix (y/N per finding)")
	}
	issues := 0

	// ── 1. Config ──
	section("Config")
	cfg, err := config.Load(options.configPath)
	err = withRootHint(err)
	if err != nil {
		fail("config load: %v", err)
		issues++
		fmt.Println("\nCannot proceed without valid config.")
		os.Exit(1)
	}
	pass("config loaded from %s", options.configPath)
	mustConfigureNetwork(cfg)
	rememberOperatorNode(cfg)
	doctorRemovedProofSchemeCheck(cfg)
	doctorConfigWarnings(cfg)
	issues += doctorDeclaredTopicCheck(cfg, true)

	if cfg.Identity.WIF == "" {
		// Check if the env file exists but wasn't loaded (e.g. permissions)
		configDir := filepath.Dir(options.configPath)
		configBase := strings.TrimSuffix(filepath.Base(options.configPath), filepath.Ext(options.configPath))
		envPath := filepath.Join(configDir, configBase+".env")
		if _, err := os.Stat(envPath); err == nil {
			fail("no identity WIF in environment, but env file exists at %s — check file permissions or run under systemd", envPath)
		} else {
			fail("no identity WIF configured (set ANVIL_IDENTITY_WIF or create %s)", envPath)
		}
		issues++
	} else {
		pass("identity WIF present (%s)", doctorSecretFingerprint(cfg.Identity.WIF))
	}

	if cfg.API.AuthToken == "" {
		fail("auth token not derived (WIF missing or invalid)")
		issues++
	} else {
		pass("auth token derived (%s)", doctorSecretFingerprint(cfg.API.AuthToken))
	}
	if len(cfg.Mesh.Seeds) == 0 {
		warn("no mesh seeds configured — this node will not auto-connect to the mesh")
	} else {
		pass("%d mesh seed(s) configured", len(cfg.Mesh.Seeds))
		for _, seed := range cfg.Mesh.Seeds {
			if !cfg.Gateway.Enabled && !strings.HasPrefix(seed, "wss://") {
				warn("mesh seed is not wss:// — %s", seed)
			}
		}
	}
	doctorHeaderRules(cfg.BSV) // doctor_headers.go

	// ── 1b. Version ──
	section("Version")
	pass("running v%s", anvilversion.Version)
	writeDoctorLatestRelease(anvilversion.Version, doctorCheckLatest(), readDoctorUpdateObservation(), time.Now())

	// ── 2. Data directories ──
	section("Data Directories")
	requiredDirs := []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs"}
	for _, sub := range requiredDirs {
		dir := filepath.Join(cfg.Node.DataDir, sub)
		if info, err := os.Stat(dir); err != nil {
			fail("%s: does not exist", dir)
			issues++
		} else if !info.IsDir() {
			fail("%s: not a directory", dir)
			issues++
		} else {
			pass("%s", dir)
		}
	}

	// Check ownership
	dataOwner := fileOwner(cfg.Node.DataDir)
	if dataOwner != "anvil" && dataOwner != "" {
		warn("%s owned by %q, expected \"anvil\"", cfg.Node.DataDir, dataOwner)
	}

	// ── 3. Systemd service ──
	section("Systemd Service")
	svcName := guessServiceName(cfg)
	if svcName != "" {
		status := serviceStatus(svcName)
		switch serviceActiveStatus(status) {
		case doctor.StatusOK:
			pass("%s is running", svcName)
		case doctor.StatusFail:
			fail("%s is %s — run: sudo systemctl start %s", svcName, status, svcName)
			issues++
		default:
			warn("%s status: %s", svcName, status)
		}
	} else {
		warn("could not determine systemd service name")
	}

	// ── 4. Local API ──
	section("Local API")
	apiURL := fmt.Sprintf("http://127.0.0.1%s", normalizePort(cfg.Node.APIListen))
	doctorOverlayCompletionStep(options, cfg, apiURL)
	statusResp, statusErr := doctorStatusProbe(apiURL)
	apiAvailable := statusErr == nil
	operatorResponse := fetchDoctorOperatorResponse(cfg, apiURL)
	issues += printDeclaredAdvertRetentionWarnings(declaredAdvertRetentionDoctorResults(cfg, doctorOperatorResults(operatorResponse), operatorResponse != nil))
	printRestartScheduledDoctor(doctorOperatorResults(operatorResponse))
	issues += printPeerSilenceDoctor(doctorOperatorResults(operatorResponse))
	if apiAvailable {
		pass("API responding at %s", apiURL)
		if h, ok := statusResp["headers"].(map[string]interface{}); ok {
			doctorHeaderStatus(h)
		}
		if spvInfo, ok := statusResp["spv"].(map[string]interface{}); ok {
			if proofs, ok := spvInfo["proofs_stored"].(float64); ok {
				pass("stored proofs: %d", int(proofs))
			}
			if validations, ok := spvInfo["validations"].(map[string]interface{}); ok {
				if invalid, ok := validations["invalid"].(float64); ok && invalid > 0 {
					warn("SPV invalid count observed: %d", int(invalid))
				}
			}
		}
		if warnings, ok := statusResp["warnings"].([]interface{}); ok {
			for _, warning := range warnings {
				warn("node warning: %v", warning)
			}
		}
		reportDoctorConnectedPeers(cfg, apiURL)
	} else {
		fail("API not responding at %s: %v — check: systemctl status %s", apiURL, statusErr, svcName)
		issues++
	}

	if apiAvailable {
		doctorAvailableAPIExtras(apiURL, operatorResponse)
	} else {
		doctorUnavailableAPIExtras(operatorResponse == nil)
	}

	if apiAvailable || operatorResponse != nil {
		issues += doctorX402DiscoveryCheckWithReport(cfg, apiURL, operatorResponse)
	}

	// ── Overlay Health ──
	// Surfaces the node's own lookup-notify error rate (from /status), so a
	// broken submit→lookup path — like the V1-BEEF indexing bug an external dev
	// had to report twice — trips OUR check in seconds instead of landing only
	// in logs nobody watches.
	section("Overlay Health")
	pendingSummary := "index completion pending"
	var pendingTotal float64
	for _, row := range doctorOperatorResults(operatorResponse) {
		if row.ID == doctor.IndexCompletionPendingID && row.Code == doctor.CodeIndexCompletionBuiltinWaiting {
			if count, ok := row.Fields["count"].(float64); ok && count > 0 {
				pendingTotal = count
				pendingSummary = doctor.IndexCompletionBuiltinWaitingSummary
			}
		}
	}
	if apiAvailable {
		if oh, ok := statusResp["overlay_health"].(map[string]interface{}); ok {
			issues += doctorDeclaredReindexSuggestions(oh)
			count, _ := oh["index_completion_pending"].(float64)
			if pendingTotal = max(pendingTotal, count); pendingTotal > 0 {
				warn("%s (%.0f)", pendingSummary, pendingTotal)
			}
			recent, _ := oh["lookup_errors_recent_1h"].(float64)
			total, _ := oh["lookup_errors_total"].(float64)
			selfTestOK, selfTestObserved := oh["self_test_ok"].(bool)
			switch {
			case recent > 0:
				warn("%.0f lookup-notify error(s) in the last hour (%.0f since start) — a lookup can't index admitted outputs", recent, total)
				if byTopic, ok := oh["lookup_errors_by_topic"].(map[string]interface{}); ok {
					for topic, v := range byTopic {
						th, ok := v.(map[string]interface{})
						if !ok {
							continue
						}
						if r, _ := th["recent_1h"].(float64); r > 0 {
							le, _ := th["last_error"].(string)
							warn("  %s: %.0f recent — last: %s", topic, r, le)
						}
					}
				}
				if (selfTestObserved && !selfTestOK) || (!selfTestObserved && recent >= 10) {
					issues++ // sustained — a real problem, not just a heads-up
				}
			case total > 0:
				pass("no lookup-notify errors in the last hour (%.0f earlier, since start)", total)
			default:
				pass("no lookup-notify errors")
			}
		} else {
			pass("overlay health metrics not reported (older node)")
		}
	} else {
		skip("overlay health: API not answering")
	}

	// ── Good neighbour ──
	section("Good Neighbour")
	issues += doctorGoodNeighbourChecks(cfg, apiAvailable)

	// ── Federation adverts ──
	section("Federation Adverts")
	issues += doctorAdvertChecks(cfg, apiAvailable)

	// ── Storage ──
	section("Storage")
	issues += doctorStorageChecks(cfg, apiAvailable)

	// ── Payment channels ──
	section("Channels")
	issues += doctorChannelsChecks(cfg, apiAvailable)
	issues += doctorCertificatePaymentChecks(cfg, apiAvailable)

	// ── Gateway ──
	section("Gateway")
	issues += doctorGatewayChecksWithAPI(cfg, apiURL, liveTXTStatus, livePortBound, apiAvailable)

	// ── Content Serving ──
	section("Content Serving")
	issues += doctorContentChecks(statusResp, apiAvailable, cfg.Content.TxFolder != "")
	doctorContentIsolationChecks(cfg)

	// ── Outbound network ──
	section("Outbound Network")
	issues += doctorNetChecks(cfg) // doctor_net.go

	// ── 5. External connectivity ──
	section("External Connectivity")

	issues += printNetworkDoctor(cfg)
	issues += doctorBSVNodeChecks(cfg.BSV.Nodes).issues

	// ARC
	if cfg.ARC.Enabled {
		arcResp := httpGet(cfg.ARC.URL + "/v1/policy")
		if arcResp != nil {
			pass("ARC responding: %s", cfg.ARC.URL)
		} else {
			warn("ARC not responding: %s (tx broadcast may fail)", cfg.ARC.URL)
		}
	}

	// WoC (used by UTXO scanner)
	wocResp := httpGet(cfg.Chain().WhatsOnChainURL + "/chain/info")
	if wocResp != nil {
		pass("WhatsOnChain API reachable")
	} else {
		warn("WhatsOnChain unreachable (UTXO scanner will fail)")
	}

	// ── 6. Mesh peers ──
	section("Mesh Peers")
	if apiAvailable {
		// Try to get envelope count to verify store is working
		envResp := httpGet(apiURL + "/data?topic=*&limit=0")
		if envResp != nil {
			pass("envelope store responding")
		}
	} else {
		skip("envelope store: API not answering")
	}

	doctorLiveMeshPeers(cfg, apiURL, operatorResponse, apiAvailable)

	// Check if any mesh seeds are configured and try their API
	for _, seed := range cfg.Mesh.Seeds {
		peerAPIs := meshSeedAPIs(seed, cfg.Overlay.NamedPeers, cfg.BSV.HeaderFallbackPeers)
		for i, peerAPI := range peerAPIs {
			if httpGet(peerAPI+"/status") != nil {
				pass("mesh peer responding: %s", peerAPI)
				break
			}
			if i == len(peerAPIs)-1 {
				warn("mesh peer not responding: %s", peerAPIs[0])
			}
		}
	}

	// ── 7. Wallet ──
	section("Wallet")
	if !apiAvailable {
		skip("wallet: API not answering")
		skip("BRC-121: API not answering")
	} else if cfg.API.AuthToken != "" {
		issues += doctorWalletChecks(cfg, apiURL, cfg.API.AuthToken, doctorStorageHasFiles(operatorResponse))
		issues += doctorBRC121(apiURL, cfg.API.AuthToken)
	} else {
		issues += doctorBRC121(apiURL, cfg.API.AuthToken)
	}
	if apiAvailable || operatorResponse != nil {
		issues += doctorPaymentPathCheckWithReport(cfg, apiURL, operatorResponse)
	} else {
		skip("payment paths: API not answering")
	}
	issues += printSidecarDoctor(cfg)
	section("Data Directory Privacy")
	issues += doctorDataDirPrivacy(options.configPath, cfg.Node.DataDir, fix, options.yes)
	section("Config File Privacy")
	issues += doctorConfigFilePrivacy(options.configPath, fix, options.yes)
	// ── 8. Self-healing checks (orphans, crash loops, version skew) ──
	section("Self-Healing Checks")
	issues += runSelfHealingChecksWithAPI(cfg.Node.DataDir, apiURL, fix, options.yes, apiAvailable)
	// After self-healing, so root's unit record covers any drop-in it just wrote.
	section("Automatic Updates")
	issues += printDoctorAutomaticUpdateChecks(productionAutoUpdateDeps(), options.yes)

	finishDoctorCommandObservation(options)

	// ── Summary ──
	fmt.Println()
	if issues == 0 {
		fmt.Println("=== All checks passed ===")
		os.Exit(0)
	} else {
		fmt.Printf("=== %d issue(s) found ===\n", issues)
		os.Exit(1)
	}
}
