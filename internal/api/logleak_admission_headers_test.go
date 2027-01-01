package api

import "net/http"

// Admission contracts declare the middleware headers for the direct, inner
// and legacy registrations. The names below correspond to the route table.
type logLeakMethodHeaders struct {
	get, post, put, patch, delete, options logLeakHeaderProfile
}

func (h logLeakMethodHeaders) forMethod(method string) logLeakHeaderProfile {
	switch method {
	case http.MethodGet:
		return h.get
	case http.MethodPost:
		return h.post
	case http.MethodPut:
		return h.put
	case http.MethodPatch:
		return h.patch
	case http.MethodDelete:
		return h.delete
	case http.MethodOptions:
		return h.options
	}
	return noRefusalHeaders
}

func logLeakAdmissionHeaders(path, method string, legacy, inner bool) logLeakHeaderProfile {
	if inner {
		switch {
		case method == http.MethodGet && (path == "/mempool/watch/subscribe" || path == "/messages/subscribe"):
			return noRefusalHeaders
		case method == http.MethodPost && path == "/.well-known/ohttp-gateway":
			return noRefusalHeaders
		}
	}
	if legacy {
		switch path {
		case "/.well-known/auth", "/admin", "/admin/", "/renew", "/upload", "/find", "/list":
			return brc31Headers
		case "/acknowledgeMessage", "/listMessages", "/sendMessage":
			if method == http.MethodGet {
				return nosniffHeaders
			}
			return noRefusalHeaders
		case "/messages/subscribe":
			if method == http.MethodGet {
				return noRefusalHeaders
			}
		case "/permissions/quote":
			if method == http.MethodGet {
				return noRefusalHeaders
			}
			return nosniffHeaders
		}
	}
	switch path {
	case "/.well-known/auth", "/.well-known/bsv-channel/v1/status/", "/admin", "/admin/", "/gateway/sites",
		"/gateway/sites/", "/gateway/sites/{domain}":
		return brc31NosniffHeaders
	case "/.well-known/bsv-channel/v1/close", "/.well-known/bsv-channel/v1/fund",
		"/.well-known/bsv-channel/v1/open", "/.well-known/bsv-channel/v1/reissue", "/acknowledgeMessage",
		"/admin/adverts/revoke", "/admin/alerts/test", "/admin/boxes/resume", "/admin/boxes/suspend",
		"/admin/channels/{id}/close", "/admin/channels/{id}/return", "/admin/ohttp/rotate", "/admin/push/remove",
		"/admin/restart", "/admin/storage/delete", "/admin/storage/pull", "/admin/storage/upload",
		"/admin/wallet/deposit", "/admin/wallet/withdraw", "/admin/watch/ack", "/feeds/create", "/feeds/delete", "/feeds/issue",
		"/feeds/list", "/feeds/members", "/feeds/post", "/feeds/posts", "/feeds/revoke", "/feeds/rotate",
		"/feeds/unpost", "/listMessages", "/member/requestForeignGASPNode", "/member/requestSyncResponse",
		"/messages/session", "/pools/create", "/pools/delete", "/pools/fallback", "/pools/list", "/pools/publish",
		"/pools/remove", "/queues/create", "/queues/list", "/queues/options", "/queues/revoke", "/queues/rotate",
		"/registerDevice", "/relay/q", "/renew", "/sendMessage", "/unregisterDevice", "/upload":
		return (logLeakMethodHeaders{get: brc31NosniffHeaders, post: brc31Headers}).forMethod(method)
	case "/.well-known/ohttp-gateway":
		return (logLeakMethodHeaders{post: corsHeaders}).forMethod(method)
	case "/admin/brc105/recovery/{id}", "/admin/peers/{identity}", "/admin/sites/{entry}",
		"/admin/storage/blocklist/{sha256}":
		return (logLeakMethodHeaders{delete: brc31Headers, get: brc31NosniffHeaders, post: brc31NosniffHeaders}).forMethod(method)
	case "/admin/settings", "/admin/upgrade":
		return (logLeakMethodHeaders{get: brc31Headers, patch: brc31Headers, post: brc31NosniffHeaders}).forMethod(method)
	case "/admin/sidecars/{name}", "/admin/sites/{entry}/pin", "/admin/sites/{entry}/scope-limits",
		"/admin/topics/{manager}":
		return (logLeakMethodHeaders{delete: brc31Headers, get: brc31NosniffHeaders, post: brc31NosniffHeaders, put: brc31Headers}).forMethod(method)
	case "/admin/topic-rules":
		return (logLeakMethodHeaders{delete: brc31Headers, get: brc31Headers, post: brc31NosniffHeaders, put: brc31Headers}).forMethod(method)
	case "/admin/tx/{txid}":
		return (logLeakMethodHeaders{get: brc31Headers, post: brc31NosniffHeaders, put: brc31Headers}).forMethod(method)
	case "/app/{name}", "/chaintracks/v2/header/hash/{hash}", "/chaintracks/v2/headers",
		"/chaintracks/v2/headers.bin", "/explorer", "/findHeaderHexForBlockHash", "/findHeaderHexForHeight",
		"/getHeaders", "/tx/{txid}/status", "/{$}":
		return (logLeakMethodHeaders{get: corsHeaders, post: nosniffHeaders}).forMethod(method)
	case "/arc-ingest", "/listLookupServiceProviders", "/listTopicManagers", "/lookup", "/requestForeignGASPNode",
		"/requestSyncResponse", "/submit":
		return corsHeaders
	case "/bootstrap/block/{blockHash}", "/node/publish", "/overlay/deregister", "/overlay/register",
		"/wallet/create-action", "/wallet/internalize", "/wallet/invoice", "/wallet/scan", "/wallet/send",
		"/wallet/sign-action":
		return (logLeakMethodHeaders{get: nosniffHeaders}).forMethod(method)
	case "/broadcast":
		return (logLeakMethodHeaders{get: nosniffHeaders, post: originExposeHeaders}).forMethod(method)
	case "/cdn/{objectID}":
		return (logLeakMethodHeaders{get: cdnHeaders, post: nosniffHeaders}).forMethod(method)
	case "/chaintracks/v2/reorg/stream", "/chaintracks/v2/tip/stream", "/data/subscribe", "/wallet/invoice/{id}",
		"/wallet/outputs", "/wallet/summary":
		return (logLeakMethodHeaders{post: nosniffHeaders}).forMethod(method)
	case "/content/{origin}":
		return (logLeakMethodHeaders{get: corsNosniffHeaders, post: nosniffHeaders}).forMethod(method)
	case "/content/{origin}/{path...}":
		return (logLeakMethodHeaders{get: contentDirectoryHeaders, post: nosniffHeaders}).forMethod(method)
	case "/data":
		return (logLeakMethodHeaders{post: originExposeHeaders}).forMethod(method)
	case "/.well-known/bsv-channel/v1/status/{channelId}", "/admin/adverts", "/admin/boxes",
		"/admin/brc105/recovery", "/admin/channels", "/admin/channels/{id}", "/admin/doctor", "/admin/node",
		"/admin/ohttp", "/admin/push", "/admin/sites/{entry}/dns", "/admin/sites/{entry}/scope", "/admin/storage",
		"/admin/storage/files", "/admin/topics", "/admin/watch", "/devices", "/find", "/list", "/permissions/quote":
		return (logLeakMethodHeaders{get: brc31Headers, post: brc31NosniffHeaders}).forMethod(method)
	case "/f/{id}":
		return (logLeakMethodHeaders{get: feedHeaders, post: nosniffHeaders}).forMethod(method)
	case "/headers/range", "/identity/{pubkey}", "/mempool/watch/history", "/mempool/watch/subscribe",
		"/overlay/lookup", "/topics/{topic...}", "/tx/{txid}/beef":
		return (logLeakMethodHeaders{get: privateCORSHeaders, post: nosniffHeaders}).forMethod(method)
	case "/mempool/watch":
		return (logLeakMethodHeaders{get: privateCORSHeaders}).forMethod(method)
	case "/admin/doctor/overlay-completion", "/admin/peers", "/admin/sidecars", "/admin/sites",
		"/admin/storage/blocklist", "/admin/tx", "/messages/home":
		return brc31Headers
	case "/messages/subscribe":
		return (logLeakMethodHeaders{get: brc31Headers, post: nosniffHeaders}).forMethod(method)
	case "/overlay/query", "/overlay/submit":
		return (logLeakMethodHeaders{get: nosniffHeaders, post: corsHeaders}).forMethod(method)
	case "/pool/{id}/claim", "/q/{id}", "/q/{id}/quote":
		return (logLeakMethodHeaders{get: nosniffHeaders, post: queueHeaders}).forMethod(method)
	case "/put":
		return (logLeakMethodHeaders{get: nosniffHeaders, post: nosniffHeaders, put: uploadHeaders}).forMethod(method)
	case "/.well-known/anvil", "/.well-known/bsv-channel/v1/terms", "/.well-known/identity", "/.well-known/x402",
		"/.well-known/x402-info", "/chaintracks/v2/header/height/{height}", "/chaintracks/v2/height",
		"/chaintracks/v2/network", "/chaintracks/v2/tip", "/chaintracks/v2/tip.bin", "/findChainTipHashHex",
		"/findChainTipHeaderHex", "/getChain", "/getInfo", "/getPresentHeight", "/headers/tip", "/mesh/nodes",
		"/mesh/status", "/overlay/services", "/overlay/topics", "/quote", "/stats", "/status", "/svc/", "/topics",
		"/tx/{txid}/{vout}/spent":
		return nosniffHeaders
	}
	return noRefusalHeaders
}
