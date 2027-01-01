package api

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/BSVanon/Anvil/internal/testlog"
)

type logLeakBody uint8

const (
	noBody logLeakBody = iota + 1
	probeJSON
)

type logLeakRoute struct {
	body          logLeakBody
	successFields []string
	class         testlog.RouteClass
	admission     logLeakAdmissionContract
	successStatus int
	successMedia  string
	localStore    string
	fixture       logLeakPathFixture
	variants      []string
	probe         logLeakCountedProbe
	ohttp         bool
}

var logLeakWildcard = regexp.MustCompile(`\{[^}]+\}`)

func (row logLeakRoute) request(method, pattern string, s testlog.Sentinels) (string, string) {
	_, path, hasMethod := strings.Cut(pattern, " ")
	if !hasMethod {
		path = pattern
	}
	path = logLeakWildcard.ReplaceAllStringFunc(path, func(wildcard string) string {
		switch wildcard {
		case "{$}":
			return ""
		case "{txid}", "{hash}", "{blockHash}", "{sha256}":
			return s.TxID
		case "{origin}":
			return s.TxID + "_0"
		case "{height}":
			return fmt.Sprint(logLeakHeaderHeight)
		case "{vout}":
			return fmt.Sprint(logLeakSpentIndex)
		case "{domain}":
			return s.Path + ".example.org"
		default:
			return s.Path
		}
	})
	var body string
	if pattern == "POST /mempool/watch" && method == http.MethodPost {
		body = fmt.Sprintf(`{"addresses":[%q]}`, s.Address)
	} else if row.body == probeJSON && method != http.MethodGet && method != http.MethodOptions {
		body = fmt.Sprintf(`{"value":%q,"body":%q,"topic":%q,"service":%q,"txid":%q,"outpoint":%q,"address":%q}`,
			s.Body, s.Body, s.Query, s.Query, s.TxID, s.TxID+".0", s.Address)
	}
	return path + "?value=" + s.Query + "&topic=" + s.Query + "&address=" + s.Address, body
}

// Every mux pattern shares one row across configurations. These classes describe
// the handlers after admission, including downstream dispatch where applicable.
// The hosted identity manifest client belongs to 3.1. Add its row when
// that slice registers its route; this table includes current routes only.
var logLeakRoutes = map[string]logLeakRoute{
	"POST /data":                               {admission: logLeakAdmissionContract{get: admitOk, post: admitWriteAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakEnvelopePath("/data"), successFields: []string{"topic", "key"}},
	"/submit":                                  {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitInvalidSubmitType}, class: testlog.Upstream, body: probeJSON, probe: logLeakPinnedSubmitCoverage},
	"POST /overlay/submit":                     {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitEmptySubmit}, class: testlog.Upstream, body: probeJSON, probe: logLeakLegacySubmit},
	"POST /broadcast":                          {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMissingAuthToken}, class: testlog.Upstream, body: probeJSON, fixture: logLeakBroadcastPath, variants: []string{"success", "helper error"}, successFields: []string{"txid"}, ohttp: true},
	"GET /data":                                {admission: logLeakAdmissionContract{get: admitOk, post: admitWriteAuthRequired}, class: testlog.Local, localStore: "local envelope store and demand counters", body: noBody, successFields: []string{"topic"}},
	"GET /data/subscribe":                      {admission: logLeakAdmissionContract{get: admitOk, innerGet: admitStreamRefused, post: admitAllowGet}, class: testlog.Upstream, body: noBody, successMedia: "text/event-stream", probe: logLeakDataSubscribe, successFields: []string{"id", "data"}},
	"GET /topics":                              {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Local, localStore: "local envelope store", body: noBody},
	"GET /topics/{topic...}":                   {admission: logLeakAdmissionContract{get: admitTopicMissing, post: admitAllowGet}, class: testlog.Local, localStore: "local envelope store", body: noBody},
	"GET /identity/{pubkey}":                   {admission: logLeakAdmissionContract{get: admitInvalidIdentity, post: admitAllowGet}, class: testlog.Local, localStore: "local envelope store", body: noBody},
	"GET /stats":                               {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Local, localStore: "local node status and counters", body: noBody},
	"GET /admin/node":                          {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local node settings and diagnostics", body: noBody},
	"GET /admin/settings":                      {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPatch}, class: testlog.Local, localStore: "local node settings and diagnostics", body: noBody},
	"GET /admin/sites":                         {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local operator sites files", body: noBody},
	"GET /admin/sites/{entry}/scope":           {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Upstream, body: noBody, fixture: logLeakSiteScopePath, variants: []string{"success", "helper error"}, successFields: []string{"entry"}},
	"GET /admin/sites/{entry}/dns":             {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Upstream, body: noBody, fixture: logLeakSiteDNSPath, variants: []string{"success", "helper error"}, successFields: []string{"domain"}},
	"GET /admin/peers":                         {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local peer roster and allowlist", body: noBody},
	"GET /admin/upgrade":                       {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPatch}, class: testlog.Local, localStore: "local upgrade settings and status", body: noBody},
	"GET /admin/doctor":                        {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local node settings and diagnostics", body: noBody},
	"GET /admin/watch":                         {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local watched version state", body: noBody, probe: logLeakAdminWatchStatus},
	"GET /admin/doctor/overlay-completion":     {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local overlay completion records", body: noBody},
	"POST /admin/doctor/overlay-completion":    {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local overlay completion records", body: noBody},
	"GET /admin/topics":                        {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local topic and operator rules files", body: noBody},
	"GET /admin/topic-rules":                   {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPutDelete}, class: testlog.Local, localStore: "local topic and operator rules files", body: noBody},
	"GET /admin/tx/{txid}":                     {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPut}, class: testlog.Local, localStore: "local transaction folder index", body: noBody},
	"GET /admin/tx":                            {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local transaction folder index", body: noBody},
	"GET /admin/storage":                       {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local storage index and blocklist", body: noBody},
	"GET /admin/storage/files":                 {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local storage index and blocklist", body: noBody},
	"GET /admin/ohttp":                         {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local OHTTP key configuration", body: noBody},
	"GET /admin/storage/blocklist":             {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local storage index and blocklist", body: noBody},
	"GET /admin/channels":                      {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local channel state database", body: noBody},
	"GET /admin/channels/{id}":                 {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local channel state database", body: noBody},
	"POST /admin/sites":                        {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, fixture: logLeakAdminSiteReload, variants: []string{"success", "helper error"}},
	"DELETE /admin/sites/{entry}":              {admission: logLeakAdmissionContract{get: admitAllowDelete, post: admitAllowDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local operator sites files", body: noBody},
	"PUT /admin/sites/{entry}/pin":             {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, fixture: logLeakAdminSitePin, variants: []string{"success", "helper error"}, successFields: []string{"value"}},
	"DELETE /admin/sites/{entry}/pin":          {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local operator sites files", body: noBody},
	"PUT /admin/sites/{entry}/scope-limits":    {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local operator sites files", body: probeJSON},
	"DELETE /admin/sites/{entry}/scope-limits": {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local operator sites files", body: noBody},
	"POST /admin/peers":                        {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local peer roster and allowlist", body: probeJSON},
	"DELETE /admin/peers":                      {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired, declared: admitAuthRequired}, class: testlog.Local, localStore: "local peer roster and allowlist", body: noBody},
	"DELETE /admin/peers/{identity}":           {admission: logLeakAdmissionContract{get: admitAllowDelete, post: admitAllowDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local peer roster and allowlist", body: noBody},
	"PUT /admin/topics/{manager}":              {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local topic and operator rules files", body: probeJSON},
	"DELETE /admin/topics/{manager}":           {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local topic and operator rules files", body: noBody},
	"PUT /admin/topic-rules":                   {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local topic and operator rules files", body: probeJSON},
	"DELETE /admin/topic-rules":                {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local topic and operator rules files", body: noBody},
	"PUT /admin/tx/{txid}":                     {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPut, declared: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdminTxWrite(http.MethodPut), successFields: []string{"txid"}},
	"POST /admin/tx":                           {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdminTxWrite(http.MethodPost), successFields: []string{"*.txid"}},
	"POST /mempool/watch":                      {admission: logLeakAdmissionContract{get: admitWatchDisabled, post: admitWritesDisabled}, class: testlog.Local, localStore: "local watch registry and event history", body: probeJSON},
	"DELETE /mempool/watch":                    {admission: logLeakAdmissionContract{get: admitWatchDisabled, post: admitWritesDisabled, declared: admitWritesDisabled}, class: testlog.Local, localStore: "local watch registry and event history", body: noBody},
	"/.well-known/auth":                        {admission: logLeakAdmissionContract{get: admitAllowPost, legacyGet: admitBrc31Unavailable, post: admitInvalidHandshake, legacyPost: admitBrc31Unavailable}, class: testlog.Upstream, body: probeJSON, probe: logLeakHandshake()},
	"/.well-known/bsv-channel/v1/close":        {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("close")},
	"/.well-known/bsv-channel/v1/fund":         {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("fund")},
	"/.well-known/bsv-channel/v1/open":         {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("open")},
	"/.well-known/bsv-channel/v1/reissue":      {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("reissue")},
	"/.well-known/bsv-channel/v1/status/":      {admission: logLeakAdmissionContract{get: admitNotFound, post: admitNotFound}, class: testlog.Local, localStore: "local channel store", body: probeJSON},
	"/acknowledgeMessage":                      {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMessagingDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("/acknowledgeMessage", "POST", logLeakAcknowledgeMessage), successFields: []string{"status", "acknowledged"}},
	"/admin":                                   {admission: logLeakAdmissionContract{get: admitNotFound, legacyGet: admitAuthRequired, post: admitNotFound, legacyPost: admitAuthRequired}, class: testlog.Local, localStore: "local operator authorization and admin mux", body: probeJSON},
	"/admin/":                                  {admission: logLeakAdmissionContract{get: admitNotFound, legacyGet: admitAuthRequired, post: admitNotFound, legacyPost: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, successFields: []string{"entry", "origin", "latest", "versions.*", "scope.outpoints.*", "scope.next"}, probe: logLeakAdminSubtree},
	"/arc-ingest":                              {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitMissingMerklePath}, class: testlog.Upstream, body: probeJSON, fixture: logLeakOverlayChainPath("/arc-ingest"), variants: []string{"success", "helper error"}},
	"/devices":                                 {admission: logLeakAdmissionContract{get: admitPushDisabled, post: admitAllowGet}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("/devices", "GET", logLeakDeviceFixture("GET", "/devices")), successFields: []string{"status", "devices"}},
	"/feeds/create":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("create")},
	"/feeds/delete":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("delete")},
	"/feeds/issue":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("issue")},
	"/feeds/list":                              {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("list")},
	"/feeds/members":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("members")},
	"/feeds/post":                              {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("post")},
	"/feeds/posts":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("posts")},
	"/feeds/revoke":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("revoke")},
	"/feeds/rotate":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("rotate")},
	"/feeds/unpost":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("unpost")},
	"/find":                                    {admission: logLeakAdmissionContract{get: admitStorageDisabled, post: admitAllowGet, legacyPost: admitStorageDisabled}, class: testlog.Local, localStore: "local transaction-backed file index", body: probeJSON},
	"/gateway/sites":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitNotFound}, class: testlog.Upstream, body: probeJSON, probe: logLeakGatewayRegistration(http.MethodPost)},
	"/gateway/sites/":                          {admission: logLeakAdmissionContract{get: admitNotFound, post: admitNotFound}, class: testlog.Upstream, body: probeJSON, probe: logLeakGatewayRegistration(http.MethodDelete)},
	"/list":                                    {admission: logLeakAdmissionContract{get: admitStorageDisabled, post: admitAllowGet, legacyPost: admitStorageDisabled}, class: testlog.Local, localStore: "local transaction-backed file index", body: probeJSON},
	"/listLookupServiceProviders":              {admission: logLeakAdmissionContract{get: admitOk, post: admitGetRequired}, class: testlog.NoInput, body: probeJSON},
	"/listMessages":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMessagingDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("/listMessages", "POST", logLeakListMessages), successFields: []string{"status", "messages"}},
	"/listTopicManagers":                       {admission: logLeakAdmissionContract{get: admitOk, post: admitGetRequired}, class: testlog.NoInput, body: probeJSON},
	"/lookup":                                  {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitMissingQuery}, class: testlog.Upstream, body: probeJSON, fixture: logLeakOverlayLookupPath(false), ohttp: true, variants: []string{"success", "helper error"}},
	"/member/requestForeignGASPNode":           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMemberGASP("/member/requestForeignGASPNode", true), successFields: []string{"graphID", "rawTx", "outputIndex", "proof"}},
	"/member/requestSyncResponse":              {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMemberGASP("/member/requestSyncResponse", false), successFields: []string{"UTXOList.*.txid", "since", "after"}},
	"/messages/home":                           {admission: logLeakAdmissionContract{get: admitBrc31Required, post: admitBrc31Required}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageHome("/messages/home", "GET", "POST"), successFields: []string{"status", "claim", "homes", "expiresAt", "recordRoute"}},
	"/messages/session":                        {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMutualAuthSession}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("/messages/session", "POST", logLeakMessageSession), successFields: []string{"status", "token", "expiresInSecs"}},
	"/permissions/quote":                       {admission: logLeakAdmissionContract{get: admitMessagingDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local messagebox delivery pricing policy", body: probeJSON},
	"/pools/create":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("create")},
	"/pools/delete":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("delete")},
	"/pools/fallback":                          {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("fallback")},
	"/pools/list":                              {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("list")},
	"/pools/publish":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("publish")},
	"/pools/remove":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("remove")},
	"/queues/create":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("create")},
	"/queues/list":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("list")},
	"/queues/options":                          {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("options")},
	"/queues/revoke":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("revoke")},
	"/queues/rotate":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("rotate")},
	"/registerDevice":                          {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitPushDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("/registerDevice", "POST", logLeakDeviceFixture("POST", "/registerDevice")), successFields: []string{"status", "deviceId", "message"}},
	"/relay/q":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitRelayDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueRelay()},
	"/renew":                                   {admission: logLeakAdmissionContract{get: admitAllowPost, legacyGet: admitStorageDisabled, post: admitStorageDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakStorage("renew")},
	"/requestForeignGASPNode":                  {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitMissingTopic}, class: testlog.Upstream, body: probeJSON, fixture: logLeakOverlayChainPath("/requestForeignGASPNode"), successFields: []string{"graphID", "txid"}, variants: []string{"success", "helper error"}},
	"/requestSyncResponse":                     {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitMissingTopic}, class: testlog.Upstream, body: probeJSON, fixture: logLeakOverlayChainPath("/requestSyncResponse"), successFields: []string{"UTXOList.*.txid"}, variants: []string{"success", "helper error"}},
	"/sendMessage":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMessagingDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("/sendMessage", "POST", logLeakSendMessage), successFields: []string{"status", "messageId"}},
	"/unregisterDevice":                        {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitPushDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("/unregisterDevice", "POST", logLeakDeviceFixture("POST", "/unregisterDevice")), successFields: []string{"status", "deviceId", "message"}},
	"/upload":                                  {admission: logLeakAdmissionContract{get: admitAllowPost, legacyGet: admitStorageDisabled, post: admitStorageDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakStorage("upload")},
	"DELETE /admin/brc105/recovery/{id}":       {admission: logLeakAdmissionContract{get: admitAllowDelete, post: admitAllowDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local recovery journal", body: noBody},
	"DELETE /admin/sidecars/{name}":            {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local side-car registry", body: noBody},
	"DELETE /admin/storage/blocklist/{sha256}": {admission: logLeakAdmissionContract{get: admitAllowDelete, post: admitAllowDelete, declared: admitAuthRequired}, class: testlog.Local, localStore: "local storage index and blocklist", body: noBody},
	"DELETE /data":                             {admission: logLeakAdmissionContract{get: admitOk, post: admitWriteAuthRequired, declared: admitWritesDisabled}, class: testlog.Local, localStore: "local envelope store", body: noBody},
	"DELETE /gateway/sites/{domain}":           {admission: logLeakAdmissionContract{get: admitAllowDelete, post: admitAllowDelete, declared: admitNotFound}, class: testlog.Upstream, body: noBody, probe: logLeakGatewayRegistration(http.MethodDelete)},
	"DELETE /svc/":                             {admission: logLeakAdmissionContract{get: admitNotFound, post: admitNotFound, declared: admitNotFound}, class: testlog.Upstream, body: noBody, probe: logLeakSidecarPath(http.MethodDelete)},
	"GET /.well-known/anvil":                   {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /.well-known/bsv-channel/v1/status/{channelId}": {admission: logLeakAdmissionContract{get: admitBrc31Required, post: admitAllowGet}, class: testlog.Local, localStore: "local channel store", body: noBody},
	"GET /.well-known/bsv-channel/v1/terms":              {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /.well-known/identity":                          {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /.well-known/ohttp-gateway":                     {admission: logLeakAdmissionContract{get: admitOk, innerGet: admitInnerTargetRefused, post: admitOhttpContentType, innerPost: admitInnerTargetRefused}, class: testlog.NoInput, body: noBody},
	"GET /.well-known/x402":                              {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Local, localStore: "local payment configuration", body: noBody},
	"GET /.well-known/x402-info":                         {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Local, localStore: "local payment configuration", body: noBody},
	"GET /admin/adverts":                                 {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local advertisement index", body: noBody},
	"GET /admin/boxes":                                   {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local capability-box administration index", body: noBody},
	"GET /admin/brc105/recovery":                         {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local recovery journal", body: noBody},
	"GET /admin/push":                                    {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGet}, class: testlog.Local, localStore: "local push device administration index", body: noBody},
	"GET /admin/sidecars":                                {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local side-car registry", body: noBody},
	"GET /app/{name}":                                    {successMedia: "text/html; charset=utf-8", successStatus: http.StatusFound, admission: logLeakAdmissionContract{get: admitAppMissing, post: admitAllowGet}, class: testlog.Upstream, body: noBody, fixture: logLeakAppRedirect, variants: []string{"success", "helper error"}},
	"GET /cdn/{objectID}":                                {admission: logLeakAdmissionContract{get: admitStorageDisabled, post: admitAllowGetOptions}, class: testlog.Local, localStore: "local transaction-backed file index", body: noBody},
	"GET /chaintracks/v2/header/hash/{hash}":             {admission: logLeakAdmissionContract{get: admitHeaderMissing, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody, fixture: logLeakHeaderByHashPath("/chaintracks/v2/header/hash"), variants: []string{"success", "helper error", "bad hash", "missing", "decode"}, successFields: []string{"hash"}, ohttp: true},
	"GET /chaintracks/v2/header/height/{height}":         {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody, successFields: []string{"height"}, fixture: logLeakHeaderByHeightPath("/chaintracks/v2/header/height"), variants: []string{"success", "helper error", "bad height", "missing", "decode"}},
	"GET /chaintracks/v2/headers":                        {successMedia: "application/octet-stream", admission: logLeakAdmissionContract{get: admitMissingHeightCount, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody, fixture: logLeakHeaderRangePath("/chaintracks/v2/headers"), variants: []string{"success", "helper error", "missing params", "bad height", "bad count", "zero count"}},
	"GET /chaintracks/v2/headers.bin":                    {successMedia: "application/octet-stream", admission: logLeakAdmissionContract{get: admitMissingHeightCount, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody, fixture: logLeakHeaderRangePath("/chaintracks/v2/headers.bin"), variants: []string{"success", "helper error", "missing params", "bad height", "bad count", "zero count"}},
	"GET /chaintracks/v2/height":                         {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /chaintracks/v2/network":                        {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /chaintracks/v2/reorg/stream":                   {admission: logLeakAdmissionContract{get: admitOk, innerGet: admitStreamRefused, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /chaintracks/v2/tip":                            {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /chaintracks/v2/tip.bin":                        {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /chaintracks/v2/tip/stream":                     {admission: logLeakAdmissionContract{get: admitOk, innerGet: admitStreamRefused, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /content/{origin}":                              {successMedia: "text/plain", admission: logLeakAdmissionContract{get: admitContentFetchFailed, post: admitAllowGet}, class: testlog.Upstream, body: noBody, fixture: logLeakContentPath(false), variants: []string{"success", "helper error"}},
	"GET /content/{origin}/{path...}":                    {successMedia: "text/plain", admission: logLeakAdmissionContract{get: admitContentFetchFailed, post: admitAllowGet}, class: testlog.Upstream, body: noBody, fixture: logLeakContentPath(true), variants: []string{"success", "helper error"}},
	"GET /devices":                                       {admission: logLeakAdmissionContract{get: admitPushDisabled, post: admitAllowGet}, class: testlog.Upstream, body: noBody, probe: logLeakMessageProbe("GET /devices", "GET", logLeakDeviceFixture("GET", "/devices")), successFields: []string{"status", "devices"}},
	"GET /explorer":                                      {admission: logLeakAdmissionContract{get: admitExplorerDisabled, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /f/{id}":                                        {admission: logLeakAdmissionContract{get: admitFeedsDisabled, post: admitAllowGetOptions}, class: testlog.Upstream, body: noBody, probe: logLeakFeedRead()},
	"GET /find":                                          {admission: logLeakAdmissionContract{get: admitStorageDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local transaction-backed file index", body: noBody},
	"GET /findChainTipHashHex":                           {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /findChainTipHeaderHex":                         {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /findHeaderHexForBlockHash":                     {admission: logLeakAdmissionContract{get: admitInvalidLegacyHash, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody, fixture: logLeakHeaderByHashPath("/findHeaderHexForBlockHash"), variants: []string{"success", "helper error", "bad hash", "missing", "decode"}, successFields: []string{"value.hash"}},
	"GET /findHeaderHexForHeight":                        {admission: logLeakAdmissionContract{get: admitLegacyMissingHeight, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody, successFields: []string{"value.height"}, fixture: logLeakHeaderByHeightPath("/findHeaderHexForHeight"), variants: []string{"success", "helper error", "bad height", "missing", "decode"}},
	"GET /getChain":                                      {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /getHeaders":                                    {admission: logLeakAdmissionContract{get: admitLegacyInvalidHeight, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody, fixture: logLeakHeaderRangePath("/getHeaders"), variants: []string{"success", "helper error", "missing params", "bad height", "bad count", "zero count"}},
	"GET /getInfo":                                       {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /getPresentHeight":                              {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /headers/range":                                 {admission: logLeakAdmissionContract{get: admitMissingRange, post: admitAllowGet}, class: testlog.Local, localStore: "local header database", body: noBody},
	"GET /headers/tip":                                   {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /list":                                          {admission: logLeakAdmissionContract{get: admitStorageDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local transaction-backed file index", body: noBody},
	"GET /mempool/watch":                                 {admission: logLeakAdmissionContract{get: admitWatchDisabled, post: admitWritesDisabled}, class: testlog.Local, localStore: "local watch registry and event history", body: noBody},
	"GET /mempool/watch/history":                         {admission: logLeakAdmissionContract{get: admitWatchDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local watch registry and event history", body: noBody},
	"GET /mempool/watch/subscribe":                       {admission: logLeakAdmissionContract{get: admitWatchDisabled, innerGet: admitStreamRefused, post: admitAllowGet}, class: testlog.Local, localStore: "local watch registry and event history", body: noBody},
	"GET /mesh/nodes":                                    {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Local, localStore: "local node status and counters", body: noBody},
	"GET /mesh/status":                                   {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /messages/home":                                 {admission: logLeakAdmissionContract{get: admitBrc31Required, post: admitBrc31Required}, class: testlog.Upstream, body: noBody, probe: logLeakMessageHome("GET /messages/home", "GET"), successFields: []string{"status", "claim"}},
	"GET /messages/subscribe":                            {successMedia: "text/event-stream", admission: logLeakAdmissionContract{get: admitMessagingDisabled, innerGet: admitStreamRefused, legacyGet: admitMissingAuthToken, post: admitAllowGet}, class: testlog.Upstream, body: noBody, probe: logLeakMessageSubscribe, successFields: []string{"id", "data"}},
	"GET /overlay/lookup":                                {admission: logLeakAdmissionContract{get: admitOverlayDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local overlay directory", body: noBody},
	"GET /overlay/services":                              {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /overlay/topics":                                {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"GET /permissions/quote":                             {admission: logLeakAdmissionContract{get: admitMessagingDisabled, legacyGet: admitWritesDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local messagebox delivery pricing policy", body: noBody},
	"GET /status":                                        {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Local, localStore: "local node status and counters", body: noBody},
	"GET /svc/":                                          {admission: logLeakAdmissionContract{get: admitNotFound, post: admitNotFound}, class: testlog.Upstream, body: noBody, probe: logLeakSidecarPath(http.MethodGet)},
	"GET /tx/{txid}/beef":                                {admission: logLeakAdmissionContract{get: admitBeefMissing, post: admitAllowGet}, class: testlog.Upstream, body: noBody, successFields: []string{"txid"}, fixture: logLeakTxBEEFPath, variants: []string{"success", "helper error", "bad txid", "subject mismatch", "validation", "unconfigured"}},
	"GET /tx/{txid}/status":                              {admission: logLeakAdmissionContract{get: admitStatusDisabled, post: admitAllowGet}, class: testlog.Upstream, body: noBody, successFields: []string{"txid"}, fixture: logLeakTxStatusPath, variants: []string{"success", "helper error", "bad txid", "not found", "unconfigured"}},
	"GET /tx/{txid}/{vout}/spent":                        {admission: logLeakAdmissionContract{get: admitOk, post: admitAllowGet}, class: testlog.Upstream, body: noBody, successFields: []string{"txid", "vout"}, fixture: logLeakTxSpentPath, variants: []string{"success", "helper error", "bad txid", "bad vout", "missing", "rate"}},
	"GET /wallet/invoice/{id}":                           {admission: logLeakAdmissionContract{get: admitWritesDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local wallet invoice and output stores", body: noBody},
	"GET /wallet/outputs":                                {admission: logLeakAdmissionContract{get: admitWritesDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local wallet invoice and output stores", body: noBody},
	"GET /wallet/summary":                                {admission: logLeakAdmissionContract{get: admitWritesDisabled, post: admitAllowGet}, class: testlog.Local, localStore: "local wallet invoice and output stores", body: noBody},
	"GET /{$}":                                           {admission: logLeakAdmissionContract{get: admitExplorerRedirect, post: admitAllowGet}, class: testlog.NoInput, body: noBody},
	"OPTIONS /.well-known/ohttp-gateway":                 {admission: logLeakAdmissionContract{get: admitOk, innerGet: admitInnerTargetRefused, post: admitOhttpContentType, innerPost: admitInnerTargetRefused, declared: admitNoContent, innerDeclared: admitInnerTargetRefused}, class: testlog.NoInput, body: noBody},
	"OPTIONS /arc-ingest":                                {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitInvalidIngestBody, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /cdn/{objectID}":                            {admission: logLeakAdmissionContract{get: admitStorageDisabled, post: admitAllowGetOptions, declared: admitNoContent}, class: testlog.Local, localStore: "local admission counters and CORS policy", body: noBody},
	"OPTIONS /data":                                      {admission: logLeakAdmissionContract{get: admitOk, post: admitWriteAuthRequired, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /f/{id}":                                    {admission: logLeakAdmissionContract{get: admitFeedsDisabled, post: admitAllowGetOptions, declared: admitNoContent}, class: testlog.Local, localStore: "local admission counters and CORS policy", body: noBody},
	"OPTIONS /lookup":                                    {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitInvalidLookupQuestion, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /overlay/query":                             {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitInvalidLegacyQuery, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /overlay/submit":                            {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitInvalidLegacyJSON, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /pool/{id}/claim":                           {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitQueuesDisabled, declared: admitNoContent}, class: testlog.Local, localStore: "local admission counters and CORS policy", body: noBody},
	"OPTIONS /put":                                       {admission: logLeakAdmissionContract{get: admitAllowPutOptions, post: admitAllowPutOptions, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /q/{id}":                                    {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitQueuesDisabled, declared: admitNoContent}, class: testlog.Local, localStore: "local admission counters and CORS policy", body: noBody},
	"OPTIONS /q/{id}/quote":                              {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitQueuesDisabled, declared: admitNoContent}, class: testlog.Local, localStore: "local admission counters and CORS policy", body: noBody},
	"OPTIONS /quote":                                     {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitOk, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /requestForeignGASPNode":                    {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitMissingTopic, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /requestSyncResponse":                       {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitMissingTopic, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"OPTIONS /submit":                                    {admission: logLeakAdmissionContract{get: admitPostRequired, post: admitInvalidSubmitType, declared: admitNoContent}, class: testlog.NoInput, body: noBody},
	"PATCH /admin/settings":                              {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPatch, declared: admitAuthRequired}, class: testlog.Local, localStore: "local node settings and diagnostics", body: probeJSON},
	"PATCH /admin/upgrade":                               {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAllowGetPatch, declared: admitAuthRequired}, class: testlog.Local, localStore: "local upgrade settings and status", body: probeJSON},
	"PATCH /svc/":                                        {admission: logLeakAdmissionContract{get: admitNotFound, post: admitNotFound, declared: admitNotFound}, class: testlog.Upstream, body: probeJSON, probe: logLeakSidecarPath(http.MethodPatch)},
	"POST /.well-known/auth":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitInvalidHandshake}, class: testlog.Upstream, body: probeJSON, probe: logLeakHandshake()},
	"POST /.well-known/bsv-channel/v1/close":             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("close")},
	"POST /.well-known/bsv-channel/v1/fund":              {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("fund")},
	"POST /.well-known/bsv-channel/v1/open":              {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("open")},
	"POST /.well-known/bsv-channel/v1/reissue":           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMalformedChannel}, class: testlog.Upstream, body: probeJSON, probe: logLeakChannel("reissue")},
	"POST /.well-known/ohttp-gateway":                    {admission: logLeakAdmissionContract{get: admitOk, innerGet: admitInnerTargetRefused, post: admitOhttpContentType, innerPost: admitInnerTargetRefused}, class: testlog.Upstream, body: probeJSON, probe: logLeakOHTTPGatewayRoute, successFields: []string{"txid"}},
	"POST /acknowledgeMessage":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMessagingDisabled, legacyPost: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("POST /acknowledgeMessage", "POST", logLeakAcknowledgeMessage), successFields: []string{"status", "acknowledged"}},
	"POST /admin/adverts/revoke":                         {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdvertRevoke(), successFields: []string{"selection.*.topic_or_service", "selection.*.domain", "selection.*.outpoint"}},
	"POST /admin/alerts/test":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdminAlerts},
	"POST /admin/watch/ack":                              {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Local, localStore: "local watched version state", body: probeJSON, probe: logLeakAdminWatchAck},
	"POST /admin/boxes/resume":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Local, localStore: "local capability-box administration records", body: probeJSON},
	"POST /admin/boxes/suspend":                          {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Local, localStore: "local capability-box administration records", body: probeJSON},
	"POST /admin/channels/{id}/close":                    {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdminChannel("close")},
	"POST /admin/channels/{id}/return":                   {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdminChannel("return")},
	"POST /admin/ohttp/rotate":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Local, localStore: "local OHTTP key configuration", body: probeJSON},
	"POST /admin/push/remove":                            {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Local, localStore: "local push device administration records", body: probeJSON},
	"POST /admin/restart":                                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Local, localStore: "local node settings and diagnostics", body: probeJSON},
	"POST /admin/sidecars":                               {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdminSidecarHealth(http.MethodPost), successFields: logLeakSidecarWriteFields},
	"POST /admin/storage/blocklist":                      {admission: logLeakAdmissionContract{get: admitAuthRequired, post: admitAuthRequired}, class: testlog.Local, localStore: "local storage index and blocklist", body: probeJSON},
	"POST /admin/storage/delete":                         {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/admin/storage/delete", logLeakAdminStorageDelete), successFields: []string{"objectID"}},
	"POST /admin/storage/pull":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/admin/storage/pull", logLeakAdminStoragePull), successFields: []string{"objectID", "uhrpUrl", "size"}},
	"POST /admin/storage/upload":                         {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/admin/storage/upload", logLeakAdminStorageUpload), successFields: []string{"uploadURL"}},
	"POST /admin/wallet/withdraw":                        {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/admin/wallet/withdraw", logLeakAdminWalletWithdraw), successFields: []string{"txid", "destination", "source"}},
	"POST /bootstrap/block/{blockHash}":                  {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, fixture: logLeakBootstrapPath, variants: []string{"success", "helper error"}, successFields: []string{"block"}},
	"POST /feeds/create":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("create")},
	"POST /feeds/delete":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("delete")},
	"POST /feeds/issue":                                  {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("issue")},
	"POST /feeds/list":                                   {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("list")},
	"POST /feeds/members":                                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("members")},
	"POST /feeds/post":                                   {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("post")},
	"POST /feeds/posts":                                  {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("posts")},
	"POST /feeds/revoke":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("revoke")},
	"POST /feeds/rotate":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("rotate")},
	"POST /feeds/unpost":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitFeedsDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakFeedOwner("unpost")},
	"POST /gateway/sites":                                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitNotFound}, class: testlog.Upstream, body: probeJSON, probe: logLeakGatewayRegistration(http.MethodPost)},
	"POST /listMessages":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMessagingDisabled, legacyPost: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("POST /listMessages", "POST", logLeakListMessages), successFields: []string{"status", "messages"}},
	"POST /member/requestForeignGASPNode":                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMemberGASP("POST /member/requestForeignGASPNode", true), successFields: []string{"graphID", "rawTx", "outputIndex", "proof"}},
	"POST /member/requestSyncResponse":                   {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMemberGASP("POST /member/requestSyncResponse", false), successFields: []string{"UTXOList.*.txid", "since", "after"}},
	"POST /messages/home":                                {admission: logLeakAdmissionContract{get: admitBrc31Required, post: admitBrc31Required}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageHome("POST /messages/home", "POST"), successFields: []string{"status", "homes", "expiresAt", "recordRoute"}},
	"POST /messages/session":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMutualAuthSession}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("POST /messages/session", "POST", logLeakMessageSession), successFields: []string{"status", "token", "expiresInSecs"}},
	"POST /node/publish":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakEnvelopePath("/node/publish"), successFields: []string{"topic", "key"}},
	"POST /overlay/deregister":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakOverlayWrite(false), successFields: []string{"topic"}},
	"POST /overlay/query":                                {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitFailedLookup}, class: testlog.Upstream, body: probeJSON, fixture: logLeakOverlayLookupPath(true), variants: []string{"success", "helper error"}},
	"POST /overlay/register":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakOverlayWrite(true), successFields: []string{"txid"}},
	"POST /pool/{id}/claim":                              {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolClaim()},
	"POST /pools/create":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("create")},
	"POST /pools/delete":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("delete")},
	"POST /pools/fallback":                               {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("fallback")},
	"POST /pools/list":                                   {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("list")},
	"POST /pools/publish":                                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("publish")},
	"POST /pools/remove":                                 {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakPoolOwner("remove")},
	"POST /q/{id}":                                       {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueSend()},
	"POST /q/{id}/quote":                                 {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueQuote()},
	"POST /queues/create":                                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("create")},
	"POST /queues/list":                                  {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("list")},
	"POST /queues/options":                               {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("options")},
	"POST /queues/revoke":                                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("revoke")},
	"POST /queues/rotate":                                {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitQueuesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueOwner("rotate")},
	"POST /quote":                                        {admission: logLeakAdmissionContract{get: admitAllowPostOptions, post: admitOk}, class: testlog.Local, localStore: "local transaction-backed file index", body: probeJSON},
	"POST /registerDevice":                               {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitPushDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("POST /registerDevice", "POST", logLeakDeviceFixture("POST", "/registerDevice")), successFields: []string{"status", "deviceId", "message"}},
	"POST /relay/q":                                      {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitRelayDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakQueueRelay()},
	"POST /renew":                                        {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitStorageDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakStorage("renew")},
	"POST /sendMessage":                                  {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitMessagingDisabled, legacyPost: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("POST /sendMessage", "POST", logLeakSendMessage), successFields: []string{"status", "messageId"}},
	"POST /svc/":                                         {admission: logLeakAdmissionContract{get: admitNotFound, post: admitNotFound}, class: testlog.Upstream, body: probeJSON, probe: logLeakSidecarPath(http.MethodPost)},
	"POST /unregisterDevice":                             {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitPushDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMessageProbe("POST /unregisterDevice", "POST", logLeakDeviceFixture("POST", "/unregisterDevice")), successFields: []string{"status", "deviceId", "message"}},
	"POST /upload":                                       {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitStorageDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakStorage("upload")},
	"POST /wallet/create-action":                         {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/wallet/create-action", logLeakWalletSpend("/wallet/create-action")), successFields: []string{"txid", "tx", "sendWithResults.*.txid"}},
	"POST /wallet/internalize":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/wallet/internalize", logLeakWalletInternalize)},
	"POST /wallet/invoice":                               {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/wallet/invoice", logLeakWalletInvoice), successFields: []string{"id", "address", "public_key", "description"}},
	"POST /wallet/scan":                                  {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakWalletScanProbe(), successFields: []string{"address"}},
	"POST /wallet/send":                                  {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/wallet/send", logLeakWalletSpend("/wallet/send")), successFields: []string{"txid", "satoshis", "to", "beef"}},
	"POST /wallet/sign-action":                           {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitWritesDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/wallet/sign-action", logLeakWalletSpend("/wallet/sign-action")), successFields: []string{"txid", "tx", "sendWithResults.*.txid"}},
	"PUT /admin/sidecars/{name}":                         {admission: logLeakAdmissionContract{get: admitAllowPutDelete, post: admitAllowPutDelete, declared: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakAdminSidecarHealth(http.MethodPut), successFields: logLeakSidecarWriteFields},
	"PUT /put":                                           {admission: logLeakAdmissionContract{get: admitAllowPutOptions, post: admitAllowPutOptions, declared: admitStorageDisabled}, class: testlog.Upstream, body: probeJSON, probe: logLeakStorage("put")},
	"PUT /svc/":                                          {admission: logLeakAdmissionContract{get: admitNotFound, post: admitNotFound, declared: admitNotFound}, class: testlog.Upstream, body: probeJSON, probe: logLeakSidecarPath(http.MethodPut)},
	"POST " + adminWalletDepositPath:                     {admission: logLeakAdmissionContract{get: admitAllowPost, post: admitAuthRequired}, class: testlog.Upstream, body: probeJSON, probe: logLeakMoneyProbe("/admin/wallet/deposit", logLeakAdminWalletDeposit), successFields: []string{"txid", "satoshis", "default_balance"}},
}
