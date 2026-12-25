package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type adminDoctorCheck struct {
	Name    string `json:"name"`
	Healthy bool   `json:"healthy"`
	Message string `json:"message,omitempty"`
}

// SetAdminDoctorSources injects the live gateway allowlist and the cache
// instance already used by autocert. Providers are read under a short lock and
// invoked outside it by the authenticated report handler.
func (s *Server) SetAdminDoctorSources(hosts func() []string, cert doctor.CertificateStateFunc, txt func(context.Context, string) bool) {
	s.admin.doctorMu.Lock()
	s.admin.doctorHosts = hosts
	s.admin.doctorCertState = cert
	s.admin.doctorTXTLookup = txt
	s.admin.doctorMu.Unlock()
}

func (s *Server) adminDoctorInputs() doctor.Inputs {
	inputs := s.admin.cfg.Doctor
	// Collections run concurrently (the operator route, and the [ops] timers
	// that read the same collection), so the slices appended to below are
	// copied first: appending to the shared configured ones would race.
	inputs.KnownSecrets = slices.Clone(inputs.KnownSecrets)
	inputs.LocalResults = slices.Clone(inputs.LocalResults)
	inputs.ConfigWarnings = len(s.admin.recordedConfigWarnings())
	if inputs.DataDir == "" {
		inputs.DataDir = s.admin.cfg.DataDir
	}
	if inputs.TxFolder == "" {
		inputs.TxFolder = s.admin.cfg.TxFolder
	}
	inputs.KnownSecrets = append(inputs.KnownSecrets, s.authToken)
	inputs.WalletConfigured = inputs.WalletConfigured || s.nodeWallet != nil
	if gate := s.paymentGate; gate != nil {
		inputs.BRC121Observed = true
		inputs.ARCEnabled = inputs.ARCEnabled || gate.arcClient != nil
		inputs.PaymentsConfigured = inputs.PaymentsConfigured || s.hasDoctorPayment(gate.priceSats, gate.endpointPrices)
		// Advertised payment capabilities stay configured when a journal is full.
		inputs.PaymentsConfigured = inputs.PaymentsConfigured || len(s.advertisedSidecarPayments()) > 0
	}
	if s.paymentGate == nil {
		inputs.PaymentsConfigured = inputs.PaymentsConfigured || s.hasDoctorPayment(s.admin.cfg.DoctorDefaultPrice, s.admin.cfg.DoctorEndpointPrices)
	}
	if s.admin.cfg.DoctorRefresh != nil {
		inputs.LocalResults = append(inputs.LocalResults, s.admin.cfg.DoctorRefresh()...)
	}
	inputs.PaymentDiscovery = s.adminPaymentDiscovery
	if s.contentServer != nil {
		if status := s.contentServer.ServeStatus(); status != nil {
			inputs.ContentObserved = true
			if mode, ok := status["serve"].(string); ok {
				inputs.ContentMode = mode
			}
			inputs.ContentOrigins = doctorCount(status["origins"])
			inputs.ContentIncomplete = doctorCount(status["origins_incomplete"])
			inputs.ContentRefused = doctorCount(status["origins_refused"])
		}
	}
	s.admin.doctorMu.RLock()
	hosts, cert, txt := s.admin.doctorHosts, s.admin.doctorCertState, s.admin.doctorTXTLookup
	s.admin.doctorMu.RUnlock()
	if hosts != nil {
		inputs.SiteHosts = hosts()
		inputs.SiteHostsKnown = true
	}
	if cert != nil {
		inputs.CertificateState = cert
	}
	if txt != nil {
		inputs.TXTLookup = txt
	}
	return inputs
}

// collectAdminDoctor builds the report GET /admin/doctor answers with. A scoped
// call omits the side-car, advert-retention and [ops] rows. The self-restart
// check and the ops alert webhook run the same collection, so they see exactly
// what the operator sees.
func (s *Server) collectAdminDoctor(ctx context.Context, scoped bool) (doctor.Report, []adminDoctorCheck) {
	checks := make([]adminDoctorCheck, 0, len(s.healthChecks))
	inputs := s.adminDoctorInputs()
	inputs.Sidecars = nil
	inputs.SidecarStateCode = ""
	if !scoped {
		inputs.Sidecars = sidecarDiagnostics(s.sidecars)
		inputs.SidecarStateCode = s.sidecars.StateCode()
		inputs.SidecarHeld = s.sidecars.HeldEnvelopeTopics()
	}
	localResults := s.adminDoctorLocalResults
	if s.admin.cfg.DoctorLocalResults != nil {
		localResults = s.admin.cfg.DoctorLocalResults
	}
	inputs.LocalResults = append(inputs.LocalResults, localResults(ctx)...)
	if !scoped {
		inputs.LocalResults = append(inputs.LocalResults, s.adminDoctorAdvertRetentionResults()...)
		// The [ops] rows are for the operator, not for a scoped caller.
		if inspect := s.admin.cfg.OpsDoctor; inspect != nil {
			inputs.LocalResults = append(inputs.LocalResults, inspect()...)
		}
		inputs.LocalResults = append(inputs.LocalResults, s.adminDoctorPeerSilenceResults()...)
		// The legacy-submit count is the operator's, not a scoped caller's.
		inputs.LocalResults = append(inputs.LocalResults, s.adminDoctorUHRPLegacyResults()...)
	}
	inputs.LocalResults = append(inputs.LocalResults, s.adminDoctorSelfRestartResults()...)
	s.addRootObservation(&inputs, scoped)
	warningCount := 0
	for _, probe := range s.healthChecks {
		message := probe.Check()
		ok := message == ""
		checks = append(checks, adminDoctorCheck{Name: probe.Name, Healthy: ok, Message: message})
		if result, known := doctor.RegisteredHealthResult(probe.Name, ok); known {
			inputs.LocalResults = append(inputs.LocalResults, result)
		}
		if !ok {
			warningCount++
		}
	}
	for range s.admin.recordedRuntimeWarnings() {
		warningCount++
	}
	if warningCount == 0 {
		inputs.LocalResults = append(inputs.LocalResults, doctor.Result{ID: "status.warning", Status: doctor.StatusOK})
	}
	for index := 0; index < warningCount; index++ {
		inputs.LocalResults = append(inputs.LocalResults, doctor.Result{
			ID: "status.warning", Status: doctor.StatusWarn,
			Fields: map[string]any{"item": "warning_" + strconv.Itoa(index+1)},
		})
	}
	return doctor.Collect(ctx, inputs), checks
}

func (s *Server) adminDoctorLocalResults(ctx context.Context) []doctor.Result {
	results := []doctor.Result{
		{ID: "api.reachable", Status: doctor.StatusOK, Summary: "local API is responding"},
		s.adminDoctorCORSResult(ctx),
	}
	if s.headerStore != nil {
		results = append(results,
			doctor.Result{ID: "headers.height", Status: doctor.StatusOK, Summary: "header height is available", Fields: map[string]any{"height": int(s.headerStore.Tip())}},
			doctor.Result{ID: "headers.sync_lag", Status: syncStatus(s.headersInSync()), Summary: "header synchronization lag is available", Fields: map[string]any{"seconds": s.headersSyncLagSecs()}},
		)
	}
	if s.proofStore != nil {
		results = append(results, doctor.Result{ID: "spv.proofs_stored", Status: doctor.StatusOK, Summary: "stored proof count is available", Fields: map[string]any{"count": s.proofStore.Count()}})
	}
	if s.validator != nil {
		invalid := s.validator.Stats().Invalid
		status := doctor.StatusOK
		if invalid > 0 {
			status = doctor.StatusWarn
		}
		results = append(results, doctor.Result{ID: "spv.invalid", Status: status, Summary: "SPV validation count is available", Fields: map[string]any{"count": int(invalid)}})
	}
	if s.envelopeStore != nil {
		results = append(results, doctor.Result{ID: "envelope.store", Status: doctor.StatusOK, Summary: "envelope store is available"})
	}
	if s.gossipMgr != nil {
		count := s.gossipMgr.PeerCount()
		status := doctor.StatusOK
		if count == 0 && len(s.admin.cfg.Doctor.MeshSeeds) > 0 {
			status = doctor.StatusWarn
		}
		results = append(results, doctor.Result{ID: "mesh.live_peers", Status: status, Summary: "live mesh peer count is available", Fields: map[string]any{"count": count}})
	}
	results = append(results, s.adminDoctorHeaderResults()...)
	results = append(results, s.adminDoctorGoodNeighbourResults()...)
	results = append(results, s.adminDoctorAdvertResults()...)
	if inspect := s.admin.cfg.NodePostDoctor; inspect != nil {
		results = append(results, inspect()...)
	}
	results = append(results, s.adminDoctorScopeResults()...)
	results = append(results, s.adminDoctorStorageResults()...)
	results = append(results, s.adminDoctorChannelResults(ctx)...)
	results = append(results, s.adminDoctorWalletResults(ctx)...)
	results = append(results, s.adminDoctorPaymentResults()...)
	results = append(results, s.adminDoctorCertificatePaymentResults()...)
	results = append(results, s.adminDoctorDeclaredReindexResults()...)
	results = append(results, s.adminDoctorDeclaredQuotaResults()...)
	results = append(results, s.adminDoctorStoredBEEFResults()...)
	overlayHealth := health.Default.Snapshot()
	lookupStatus := doctor.StatusOK
	if overlayHealth.RecentTotal > 0 {
		lookupStatus = doctor.StatusWarn
	}
	if !overlayHealth.SelfTestOK {
		lookupStatus = doctor.StatusFail
	}
	results = append(results, doctor.Result{ID: "overlay.lookup_notify", Status: lookupStatus, Summary: "lookup notification health is available", Fields: map[string]any{"count": int(overlayHealth.RecentTotal)}})
	return results
}

func (s *Server) adminDoctorDeclaredReindexResults() []doctor.Result {
	if len(s.admin.cfg.TopicBoot.Loaded) == 0 {
		return []doctor.Result{{
			ID: "overlay.declared_reindex", Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured,
			Summary: "no declared topic is loaded",
		}}
	}
	if s.admin.cfg.TopicHealth == nil {
		return []doctor.Result{{
			ID: "overlay.declared_reindex", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable,
			Summary: "declared topic health is unavailable",
		}}
	}
	topics := s.admin.cfg.TopicHealth.Snapshot().DeclaredReindexSuggested
	if len(topics) == 0 {
		return []doctor.Result{{ID: "overlay.declared_reindex", Status: doctor.StatusOK, Summary: "declared indexes are current"}}
	}
	results := make([]doctor.Result, 0, len(topics))
	for _, topic := range topics {
		results = append(results, doctor.Result{
			ID: "overlay.declared_reindex", Status: doctor.StatusWarn, Summary: "a declared topic needs reindexing",
			Fields: map[string]any{"topic": topic},
		})
	}
	return results
}

func (s *Server) adminDoctorCORSResult(ctx context.Context) doctor.Result {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodHead, "/status", nil).WithContext(ctx)
	failed := false
	func() {
		defer func() {
			if recover() != nil {
				failed = true
			}
		}()
		s.mux.ServeHTTP(recorder, request)
	}()
	status := doctor.StatusOK
	if failed || recorder.Header().Get("Access-Control-Allow-Origin") == "" {
		status = doctor.StatusWarn
	}
	return doctor.Result{ID: "api.cors", Status: status}
}

func (s *Server) adminDoctorHeaderResults() []doctor.Result {
	results := make([]doctor.Result, 0, 3)
	if source, ok := s.headerStore.(interface {
		CheckpointStatus() headers.CheckpointStatus
	}); ok {
		state := source.CheckpointStatus()
		status, summary := doctor.StatusOK, "header checkpoint is consistent"
		switch state.State {
		case headers.CheckpointNotReached:
			status, summary = doctor.StatusSkipped, "header checkpoint has not been reached"
		case headers.CheckpointMismatch, headers.CheckpointUnreadable:
			status, summary = doctor.StatusFail, "header checkpoint integrity failed"
		}
		results = append(results, doctor.Result{ID: "headers.checkpoint", Status: status, Summary: summary})
	}
	if source, ok := s.headerStore.(interface{ RulesStatus() headers.RulesStatus }); ok {
		state := source.RulesStatus()
		rulesStatus, rulesSummary := doctor.StatusOK, "stored headers have no rule damage"
		prevStatus, prevSummary := doctor.StatusOK, "stored header links are consistent"
		if state.Damage != nil {
			rulesStatus, rulesSummary = doctor.StatusFail, "stored header rule damage was detected"
			if state.Damage.Kind == "unlinked" {
				prevStatus, prevSummary = doctor.StatusFail, "a stored previous-hash link is inconsistent"
			}
		}
		results = append(results,
			doctor.Result{ID: "headers.rules_damage", Status: rulesStatus, Summary: rulesSummary},
			doctor.Result{ID: "headers.prev_hash_mismatch", Status: prevStatus, Summary: prevSummary},
		)
	}
	return results
}

func (s *Server) adminDoctorWalletResults(ctx context.Context) []doctor.Result {
	if s.nodeWallet == nil {
		if s.admin.cfg.Doctor.WalletConfigured {
			return []doctor.Result{
				{ID: "wallet.outputs", Status: doctor.StatusWarn, Code: doctor.CodeUnavailable},
				{ID: "wallet.balance", Status: doctor.StatusWarn, Code: doctor.CodeUnavailable},
			}
		}
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	count, balance := 0, uint64(0)
	credited := make(map[string]uint64)
	err := anvilwallet.EachOutput(callCtx, s.nodeWallet, sdk.ListOutputsArgs{Basket: "default"}, "anvil", func(output sdk.Output) bool {
		count++
		if output.Spendable {
			balance += output.Satoshis
			if s.admin.cfg.WalletUnconfirmed != nil {
				credited[output.Outpoint.Txid.String()] += output.Satoshis
			}
		}
		return true
	})
	if err != nil {
		return []doctor.Result{
			{ID: "wallet.outputs", Status: doctor.StatusWarn, Summary: "wallet output state is unavailable"},
			{ID: "wallet.balance", Status: doctor.StatusWarn, Summary: "wallet balance is unavailable"},
		}
	}
	balanceStatus, balanceSummary := doctor.StatusOK, "wallet has spendable value"
	if balance == 0 {
		balanceStatus, balanceSummary = doctor.StatusWarn, "wallet has no spendable value"
		if s.admin.cfg.WalletSpenders != nil && len(s.admin.cfg.WalletSpenders()) == 0 {
			balanceStatus, balanceSummary = doctor.StatusOK, "wallet is empty — nothing on this node spends from it"
		}
	}
	fields := map[string]any{"satoshis": balance}
	if s.admin.cfg.WalletUnconfirmed != nil {
		if unconfirmed, err := s.admin.cfg.WalletUnconfirmed(callCtx, credited); err == nil {
			fields["unconfirmed_satoshis"] = unconfirmed
		}
	}
	return []doctor.Result{
		{ID: "wallet.outputs", Status: doctor.StatusOK, Summary: "wallet output count is available", Fields: map[string]any{"count": count}},
		{ID: "wallet.balance", Status: balanceStatus, Summary: balanceSummary, Fields: fields},
	}
}

func (s *Server) adminDoctorPaymentResults() []doctor.Result {
	if s.paymentOff != "" {
		return s.paymentOffDoctorResults()
	}
	if s.paymentGate == nil {
		return nil
	}
	brcState := s.paymentGate.brc121Status()
	offered, _ := brcState["offered"].(bool)
	paymentsConfigured := s.paymentGate.priceSats > 0
	for _, price := range s.paymentGate.endpointPrices {
		paymentsConfigured = paymentsConfigured || price > 0
	}
	offerStatus, offerSummary := doctor.StatusSkipped, "BRC-121 payment is not configured"
	journalStatus, journalSummary := doctor.StatusSkipped, "BRC-121 journal is not applicable"
	offerCode, journalCode := doctor.CodeNotConfigured, doctor.CodeNotApplicable
	if paymentsConfigured {
		offerStatus, offerSummary = doctor.StatusOK, "BRC-121 payment offer state is observed"
		offerCode = ""
	}
	if offered {
		offerStatus, offerSummary = doctor.StatusOK, "BRC-121 payment is offered"
		journalStatus, journalSummary = doctor.StatusOK, "BRC-121 journal is readable"
		offerCode, journalCode = "", ""
		if journal, ok := brcState["journal"].(map[string]interface{}); ok {
			entries, entriesOK := journal["entries"].(int)
			capacity, capacityOK := journal["cap"].(int)
			if !entriesOK || !capacityOK || capacity <= 0 {
				journalStatus, journalSummary = doctor.StatusFail, "BRC-121 journal state is invalid"
			} else if entries >= capacity {
				journalStatus, journalSummary = doctor.StatusFail, "BRC-121 journal is full"
			}
		} else {
			journalStatus, journalSummary = doctor.StatusFail, "BRC-121 journal state is unavailable"
		}
	}
	return []doctor.Result{
		{ID: "brc121.offered", Status: offerStatus, Code: offerCode, Summary: offerSummary, Fields: map[string]any{"enabled": offered}},
		{ID: "brc121.journal", Status: journalStatus, Code: journalCode, Summary: journalSummary},
	}
}

func doctorCount(value any) int {
	switch count := value.(type) {
	case int:
		return count
	case int64:
		return int(count)
	case float64:
		return int(count)
	default:
		return 0
	}
}

func syncStatus(healthy bool) doctor.Status {
	if !healthy {
		return doctor.StatusWarn
	}
	return doctor.StatusOK
}
