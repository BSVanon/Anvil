package api

import "net/http"

type routeRegistrar func(string, http.Handler)

func (s *Server) registerAdminRoutes(register routeRegistrar) {
	register("GET /admin/adverts", http.HandlerFunc(s.handleAdminAdverts))
	register("POST /admin/adverts/revoke", http.HandlerFunc(s.handleAdminAdvertRevoke))
	register("GET /admin/node", http.HandlerFunc(s.handleAdminNode))
	register("GET /admin/settings", http.HandlerFunc(s.handleAdminSettings))
	register("PATCH /admin/settings", http.HandlerFunc(s.handleAdminSettingsPatch))
	register("POST /admin/restart", http.HandlerFunc(s.handleAdminRestart))
	register("POST /admin/wallet/withdraw", http.HandlerFunc(s.handleAdminWalletWithdraw))
	register("POST "+adminWalletDepositPath, http.HandlerFunc(s.handleAdminWalletDeposit))
	register("GET /admin/sites", http.HandlerFunc(s.handleAdminSites))
	register("POST /admin/sites", http.HandlerFunc(s.handleAdminSitesAdd))
	register("DELETE /admin/sites/{entry}", http.HandlerFunc(s.handleAdminSitesRemove))
	register("PUT /admin/sites/{entry}/pin", http.HandlerFunc(s.handleAdminSitesPin))
	register("DELETE /admin/sites/{entry}/pin", http.HandlerFunc(s.handleAdminSitesUnpin))
	register("GET /admin/sites/{entry}/scope", http.HandlerFunc(s.handleAdminSiteScope))
	register("GET /admin/sites/{entry}/dns", http.HandlerFunc(s.handleAdminSiteDNS))
	register("PUT /admin/sites/{entry}/scope-limits", http.HandlerFunc(s.handleAdminSiteLimitsPut))
	register("DELETE /admin/sites/{entry}/scope-limits", http.HandlerFunc(s.handleAdminSiteLimitsDelete))
	register("GET /admin/sidecars", http.HandlerFunc(s.handleAdminSidecars))
	register("POST /admin/sidecars", http.HandlerFunc(s.handleAdminSidecarWrite))
	register("PUT /admin/sidecars/{name}", http.HandlerFunc(s.handleAdminSidecarWrite))
	register("DELETE /admin/sidecars/{name}", http.HandlerFunc(s.handleAdminSidecarWrite))
	register("GET /admin/peers", http.HandlerFunc(s.handleAdminPeers))
	register("POST /admin/peers", http.HandlerFunc(s.handleAdminPeersAdd))
	register("DELETE /admin/peers", http.HandlerFunc(s.handleAdminPeersRemove))
	register("DELETE /admin/peers/{identity}", http.HandlerFunc(s.handleAdminPeersRemove))
	register("GET /admin/upgrade", http.HandlerFunc(s.handleAdminUpgrade))
	register("PATCH /admin/upgrade", http.HandlerFunc(s.handleAdminUpgradePatch))
	register("GET /admin/doctor", http.HandlerFunc(s.handleAdminDoctor))
	register("GET /admin/doctor/overlay-completion", http.HandlerFunc(s.handleAdminOverlayCompletion))
	register("POST /admin/doctor/overlay-completion", http.HandlerFunc(s.handleAdminOverlayCompletion))
	register("POST /admin/alerts/test", http.HandlerFunc(s.handleAdminAlertTest))
	register("GET /admin/watch", http.HandlerFunc(s.handleAdminWatch))
	register("POST /admin/watch/ack", http.HandlerFunc(s.handleAdminWatchAck))
	register("GET /admin/topics", http.HandlerFunc(s.handleAdminTopics))
	register("PUT /admin/topics/{manager}", http.HandlerFunc(s.handleAdminTopicsPut))
	register("DELETE /admin/topics/{manager}", http.HandlerFunc(s.handleAdminTopicsDelete))
	register("GET /admin/topic-rules", http.HandlerFunc(s.handleAdminTopicRules))
	register("PUT /admin/topic-rules", http.HandlerFunc(s.handleAdminTopicRulesSet))
	register("DELETE /admin/topic-rules", http.HandlerFunc(s.handleAdminTopicRulesClear))
	register("PUT /admin/tx/{txid}", http.HandlerFunc(s.handleAdminTxPut))
	register("POST /admin/tx", http.HandlerFunc(s.handleAdminTxPost))
	register("GET /admin/tx/{txid}", http.HandlerFunc(s.handleAdminTxCheck))
	register("GET /admin/tx", http.HandlerFunc(s.handleAdminTxList))
	register("GET /admin/boxes", http.HandlerFunc(s.handleAdminBoxes))
	register("POST /admin/boxes/suspend", http.HandlerFunc(s.handleAdminBoxesSuspend))
	register("POST /admin/boxes/resume", http.HandlerFunc(s.handleAdminBoxesResume))
	register("GET /admin/push", http.HandlerFunc(s.handleAdminPush))
	register("POST /admin/push/remove", http.HandlerFunc(s.handleAdminPushRemove))
	register("GET /admin/storage", http.HandlerFunc(s.handleAdminStorage))
	register("GET /admin/storage/files", http.HandlerFunc(s.handleAdminStorageFiles))
	register("GET /admin/ohttp", http.HandlerFunc(s.handleAdminOHTTP))
	register("POST /admin/ohttp/rotate", http.HandlerFunc(s.handleAdminOHTTPRotate))
	register("POST /admin/storage/upload", http.HandlerFunc(s.handleAdminStorageUpload))
	register("POST /admin/storage/delete", http.HandlerFunc(s.handleAdminStorageDelete))
	register("GET /admin/storage/blocklist", http.HandlerFunc(s.handleAdminStorageBlocklist))
	register("POST /admin/storage/blocklist", http.HandlerFunc(s.handleAdminStorageBlock))
	register("DELETE /admin/storage/blocklist/{sha256}", http.HandlerFunc(s.handleAdminStorageUnblock))
	register("POST /admin/storage/pull", http.HandlerFunc(s.handleAdminStoragePull))
	register("GET /admin/channels", http.HandlerFunc(s.handleAdminChannels))
	register("GET /admin/channels/{id}", http.HandlerFunc(s.handleAdminChannel))
	register("POST /admin/channels/{id}/close", http.HandlerFunc(s.handleAdminChannelClose))
	register("POST /admin/channels/{id}/return", http.HandlerFunc(s.handleAdminChannelReturn))
	register("GET /admin/brc105/recovery", http.HandlerFunc(s.handleAdminBRC105Recovery))
	register("DELETE /admin/brc105/recovery/{id}", http.HandlerFunc(s.handleAdminBRC105RecoveryDelete))
}

func (s *Server) buildAdminMux() *http.ServeMux {
	mux := http.NewServeMux()
	s.registerAdminRoutes(func(pattern string, next http.Handler) {
		scoped := s.requireOperator(next)
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			// The outer mount only hands off. The inner mux has now set
			// r.Pattern, so the scoped operator decision can use the match.
			if hasScopedCall(r) {
				scoped.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	return mux
}
