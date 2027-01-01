package doctor

import "context"

func skippedResult(id string, code Code) Result {
	return Result{ID: id, Status: StatusSkipped, Code: code}
}

func skipGateway(put func(Result)) {
	for _, id := range []string{
		"dns.resolution", "gateway.acme_dir_mode", "gateway.acme_dir_owner",
		"gateway.acme_replication", "gateway.acme_tos", "gateway.allowed_peers",
		"gateway.certificate", "gateway.content_scope", "gateway.default_header_fallback",
		"gateway.scope_truncated",
		"gateway.named_peers", "gateway.ordfs_txt", "gateway.port_443",
		"gateway.port_80", "gateway.public_url", "gateway.sites_file",
		"gateway.api_ips", "gateway.ip_cert",
	} {
		put(skippedResult(id, CodeNotApplicable))
	}
}

func gatewayAllowedPeers(inputs Inputs) Result {
	result := warnWhenZero("gateway.allowed_peers", inputs.AllowedPeerCount, "allowed mesh peers are configured", "no allowed mesh peers are configured")
	if inputs.MeshClosed && inputs.AllowedPeerCount == 0 {
		result.Status = StatusOK
	}
	return result
}

func collectApplicability(inputs Inputs, put func(Result)) {
	if inputs.IdentityEvidence != nil {
		put(identityEvidenceResult(inputs.IdentityEvidence()))
	}
	if inputs.IdentityIndex != nil {
		put(identityIndexResult(inputs.IdentityIndex()))
	}
	if !inputs.WalletConfigured {
		for _, id := range []string{"wallet.balance", "wallet.outputs", "wallet.responding"} {
			put(skippedResult(id, CodeNotApplicable))
		}
	}
	if !inputs.MempoolConfigured {
		put(skippedResult("mempool.monitor", CodeNotApplicable))
	}
	if inputs.NamedPeerCount == 0 {
		put(skippedResult("overlay.member_peer", CodeNotApplicable))
		put(skippedResult("overlay.member_sync", CodeNotApplicable))
	}
	if len(inputs.MeshSeeds) == 0 {
		put(skippedResult("mesh.seed", CodeNotConfigured))
	}
	if len(inputs.BSVNodes) == 0 {
		put(skippedResult("bsv.peer", CodeNotConfigured))
		put(skippedResult("bsv.any_peer", CodeNotConfigured))
	}
}

func collectContent(inputs Inputs, put func(Result)) {
	put(contentServingResult(inputs.ContentMode))
	if inputs.ContentMode != "scoped" {
		for _, id := range []string{"content.origin_cap", "content.scan_incomplete", "content.scoped_empty"} {
			put(skippedResult(id, CodeNotApplicable))
		}
		return
	}
	if !inputs.ContentObserved {
		for _, id := range []string{"content.origin_cap", "content.scan_incomplete", "content.scoped_empty"} {
			put(skippedResult(id, CodeUnavailable))
		}
		return
	}
	emptyStatus := StatusOK
	if inputs.ContentOrigins == 0 && inputs.TxFolder == "" {
		emptyStatus = StatusWarn
	}
	put(Result{ID: "content.scoped_empty", Status: emptyStatus})
	put(countWarning("content.scan_incomplete", inputs.ContentIncomplete))
	put(countWarning("content.origin_cap", inputs.ContentRefused))
}

func countWarning(id string, count int) Result {
	status := StatusOK
	if count > 0 {
		status = StatusWarn
	}
	return Result{ID: id, Status: status, Fields: map[string]any{"count": count}}
}

func collectPayments(ctx context.Context, inputs Inputs, put func(Result)) {
	// Configuration determines applicability. Live discovery can still fail
	// an applicable check when the configured routes cannot issue offers.
	if !inputs.PaymentsConfigured {
		if !inputs.BRC121Observed {
			put(Result{ID: "brc121.offered", Status: StatusSkipped, Code: CodeNotConfigured, Fields: map[string]any{"enabled": false}})
			put(skippedResult("brc121.journal", CodeNotApplicable))
		}
		put(Result{ID: "payment_paths.arc_enabled", Status: StatusSkipped, Code: CodeNotConfigured, Fields: map[string]any{"enabled": inputs.ARCEnabled}})
		put(skippedResult("payments.brc105_recovery", CodeNotApplicable))
	} else {
		if !inputs.BRC121Observed {
			put(Result{ID: "brc121.offered", Status: StatusSkipped, Code: CodeUnavailable})
			put(skippedResult("brc121.journal", CodeUnavailable))
		}
		arcStatus := StatusOK
		if !inputs.ARCEnabled {
			arcStatus = StatusWarn
		}
		put(Result{ID: "payment_paths.arc_enabled", Status: arcStatus, Fields: map[string]any{"enabled": inputs.ARCEnabled}})
	}
	configured, present := inputs.PaymentsConfigured, false
	if inputs.PaymentDiscovery != nil {
		configured, present = inputs.PaymentDiscovery(ctx)
	}
	if !configured {
		put(skippedResult("payment_paths.discovery", CodeNotConfigured))
		put(Result{ID: "x402.discovery", Status: StatusSkipped, Code: CodeNotConfigured, Fields: map[string]any{"enabled": false}})
		return
	}
	if inputs.PaymentDiscovery == nil {
		put(skippedResult("payment_paths.discovery", CodeUnavailable))
		put(Result{ID: "x402.discovery", Status: StatusSkipped, Code: CodeUnavailable, Fields: map[string]any{"enabled": true}})
		return
	}
	discoveryStatus := StatusOK
	x402Status := StatusOK
	if !present {
		discoveryStatus = StatusWarn
		x402Status = StatusFail
	}
	put(Result{ID: "payment_paths.discovery", Status: discoveryStatus, Fields: map[string]any{"present": present}})
	put(Result{ID: "x402.discovery", Status: x402Status, Fields: map[string]any{"enabled": true, "present": present}})
}
