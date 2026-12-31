package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakResponseContract struct {
	status                             int
	headers                            http.Header
	dynamicHeaders                     []string
	contentType, body, allow, location string
}

func logLeakPublicError(status int, message string) logLeakResponseContract {
	return logLeakJSONContract(status, logLeakErrorJSON(message))
}

func logLeakCodedError(status int, code, message string) logLeakResponseContract {
	return logLeakJSONContract(status,
		fmt.Sprintf(`{"status":"error","code":%q,"description":%q,"error":%q}`, code, message, message))
}

func logLeakJSONContract(status int, body string) logLeakResponseContract {
	return logLeakResponseContract{status: status, contentType: "application/json", body: body}
}

func logLeakPlainError(status int, body string) logLeakResponseContract {
	return logLeakResponseContract{status: status, contentType: "text/plain; charset=utf-8", body: body}
}

func logLeakMethodNotAllowed(allow string) logLeakResponseContract {
	result := logLeakPlainError(http.StatusMethodNotAllowed, "Method Not Allowed\n")
	result.allow = allow
	return result
}

func (c logLeakResponseContract) check(t *testing.T, status int, header http.Header, body string, _ testlog.Sentinels) {
	t.Helper()
	require.Equal(t, c.status, status)
	testlog.RequireResponseJSON(t, status, header, []byte(body))
	if logLeakIs2xx(status) {
		return
	}
	c.checkHeaders(t, header, body)
	if c.contentType == "application/json" {
		requireLogLeakJSONEq(t, c.body, body)
	} else {
		require.Equal(t, c.body, body)
	}
}

func (c logLeakResponseContract) checkHeaders(t *testing.T, header http.Header, body string) {
	t.Helper()
	want := make(http.Header)
	for name, values := range c.headers {
		want[name] = values
	}
	for name, value := range map[string]string{"Content-Type": c.contentType, "Allow": c.allow, "Location": c.location} {
		if value != "" {
			want.Set(name, value)
		}
	}
	testlog.RequireRefusalHeaders(t, want, header, c.dynamicHeaders, body)
}

type logLeakAdmissionContract struct {
	get, post, declared, innerDeclared         logLeakResponseContract
	innerGet, innerPost, legacyGet, legacyPost logLeakResponseContract
}

func (c logLeakAdmissionContract) response(method string, legacy, inner bool) logLeakResponseContract {
	if method != http.MethodGet && method != http.MethodPost {
		if inner && c.innerDeclared.status != 0 {
			return c.innerDeclared
		}
		return c.declared
	}
	base, ohttp, old := c.get, c.innerGet, c.legacyGet
	if method == http.MethodPost {
		base, ohttp, old = c.post, c.innerPost, c.legacyPost
	}
	if inner && ohttp.status != 0 {
		return ohttp
	}
	if legacy && old.status != 0 {
		return old
	}
	return base
}

// These are the admission responses for the matrix's generic request. The
// counted route fixtures exercise additional handler outcomes after admission.
var (
	admitOk                    = logLeakResponseContract{status: 200}
	admitNoContent             = logLeakResponseContract{status: 204}
	admitExplorerRedirect      = logLeakResponseContract{status: 302, contentType: "text/html; charset=utf-8", body: "<a href=\"/explorer\">Found</a>.\n\n", location: "/explorer"}
	admitInvalidLegacyHash     = logLeakCodedError(400, "ERR_INVALID_PARAMS", "hash must be 64 hex characters")
	admitEmptySubmit           = logLeakPublicError(400, "empty transaction data")
	admitMissingRange          = logLeakPublicError(400, "from and count are required")
	admitLegacyMissingHeight   = logLeakJSONContract(400, `{"error":"height is required","status":"error"}`)
	admitLegacyInvalidHeight   = logLeakJSONContract(400, `{"error":"height must be a non-negative integer","status":"error"}`)
	admitInvalidLegacyJSON     = logLeakPublicError(400, "invalid JSON")
	admitInvalidLegacyQuery    = logLeakPublicError(400, "invalid query")
	admitFailedLookup          = logLeakPublicError(400, "lookup failed")
	admitMalformedChannel      = logLeakPublicError(400, "malformed")
	admitMissingHeightCount    = logLeakPublicError(400, "missing parameter: height or count")
	admitInvalidIdentity       = logLeakPublicError(400, "pubkey must be 66-char compressed hex")
	admitStreamRefused         = logLeakCodedError(400, "ERR_OHTTP_STREAM_REFUSED", "Streaming is not available through OHTTP.")
	admitInnerTargetRefused    = logLeakCodedError(400, "ERR_OHTTP_TARGET_REFUSED", "The inner target is not allowed.")
	admitMissingTopic          = logLeakJSONContract(400, `{"status":"error","message":"X-BSV-Topic header required"}`)
	admitInvalidSubmitType     = logLeakJSONContract(400, `{"status":"error","message":"invalid Content-Type header"}`)
	admitInvalidIngestBody     = logLeakJSONContract(400, `{"status":"error","message":"invalid arc-ingest body"}`)
	admitInvalidLookupQuestion = logLeakJSONContract(400, `{"status":"error","message":"invalid lookup question"}`)
	admitMissingMerklePath     = logLeakJSONContract(400, `{"status":"error","message":"merklePath required"}`)
	admitMissingQuery          = logLeakJSONContract(400, `{"status":"error","message":"query required"}`)
	admitMutualAuthSession     = logLeakPublicError(401, "BRC-31 mutual auth required to mint a session token")
	admitAuthRequired          = logLeakPublicError(401, "authentication required")
	admitWriteAuthRequired     = logLeakPublicError(401, "unauthorized — provide auth token, x402 payment, or signed envelope")
	admitBrc31Required         = logLeakCodedError(401, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required.")
	admitInvalidHandshake      = logLeakJSONContract(401, `{"status":"error","code":"UNAUTHORIZED","message":"bad request\ninvalid request body: invalid public key: pubkey string is empty"}`)
	admitWritesDisabled        = logLeakPublicError(403, "no auth token configured — write endpoints disabled")
	admitMissingAuthToken      = logLeakPublicError(403, "no auth token configured")
	admitHeaderMissing         = logLeakPublicError(404, "Header not found")
	admitAppMissing            = logLeakPublicError(404, "app not found in catalog or has no content_origin")
	admitExplorerDisabled      = logLeakPublicError(404, "explorer not configured")
	admitBeefMissing           = logLeakPublicError(404, "no BEEF envelope found for this txid")
	admitTopicMissing          = logLeakPublicError(404, "topic not found")
	admitFeedsDisabled         = logLeakCodedError(404, "ERR_FEEDS_DISABLED", "Feeds are not enabled on this node.")
	admitPushDisabled          = logLeakCodedError(404, "ERR_PUSH_DISABLED", "Web push is not enabled on this node.")
	admitQueuesDisabled        = logLeakCodedError(404, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
	admitRelayDisabled         = logLeakCodedError(404, "ERR_RELAY_DISABLED", "The owner relay is not enabled on this node.")
	admitStorageDisabled       = logLeakCodedError(404, "ERR_STORAGE_DISABLED", "Storage is not enabled on this node.")
	admitNotFound              = logLeakPlainError(404, "404 page not found\n")
	admitGetRequired           = logLeakJSONContract(405, `{"status":"error","message":"GET required"}`)
	admitPostRequired          = logLeakJSONContract(405, `{"status":"error","message":"POST required"}`)
	admitAllowDelete           = logLeakMethodNotAllowed("DELETE")
	admitAllowGetPutDelete     = logLeakMethodNotAllowed("DELETE, GET, HEAD, PUT")
	admitAllowPutDelete        = logLeakMethodNotAllowed("DELETE, PUT")
	admitAllowGet              = logLeakMethodNotAllowed("GET, HEAD")
	admitAllowGetOptions       = logLeakMethodNotAllowed("GET, HEAD, OPTIONS")
	admitAllowGetPatch         = logLeakMethodNotAllowed("GET, HEAD, PATCH")
	admitAllowGetPut           = logLeakMethodNotAllowed("GET, HEAD, PUT")
	admitAllowPostOptions      = logLeakMethodNotAllowed("OPTIONS, POST")
	admitAllowPutOptions       = logLeakMethodNotAllowed("OPTIONS, PUT")
	admitAllowPost             = logLeakMethodNotAllowed("POST")
	admitOhttpContentType      = logLeakCodedError(415, "ERR_OHTTP_CONTENT_TYPE", "The request Content-Type must be message/ohttp-req.")
	admitContentFetchFailed    = logLeakPlainError(502, "fetch failed\n")
	admitWatchDisabled         = logLeakPublicError(503, "mempool watcher not enabled")
	admitMessagingDisabled     = logLeakPublicError(503, "messaging not enabled")
	admitOverlayDisabled       = logLeakPublicError(503, "overlay not configured")
	admitStatusDisabled        = logLeakPublicError(503, "tx status unavailable: no proof fetcher configured")
	admitBrc31Unavailable      = logLeakCodedError(503, "ERR_BRC31_UNAVAILABLE", "Mutual authentication is not offered by this node.")
)

func logLeakIs2xx(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

func (row logLeakRoute) successful(status int) bool {
	if row.successStatus != 0 {
		return status == row.successStatus
	}
	return logLeakIs2xx(status)
}
