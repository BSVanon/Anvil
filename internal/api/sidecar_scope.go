package api

import (
	"context"
	"net/http"
	"reflect"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

type sidecarRoute struct {
	scope   string
	maxBody int64
}

var sidecarRoutes = map[string]sidecarRoute{
	"POST /data":                               {sidecar.ScopePublish, maxPostDataBody},
	"/submit":                                  {sidecar.ScopeOverlaySubmit, routeguard.MaxBEEFBody},
	"POST /overlay/submit":                     {sidecar.ScopeOverlaySubmit, routeguard.MaxBEEFBody},
	"POST /broadcast":                          {sidecar.ScopeBroadcast, maxBroadcastBody},
	"GET /data":                                {sidecar.ScopePrivateRead, 0},
	"GET /data/subscribe":                      {sidecar.ScopePrivateRead, 0},
	"GET /topics":                              {sidecar.ScopePrivateRead, 0},
	"GET /topics/{topic...}":                   {sidecar.ScopePrivateRead, 0},
	"GET /identity/{pubkey}":                   {sidecar.ScopePrivateRead, 0},
	"GET /stats":                               {sidecar.ScopePrivateRead, 0},
	"GET /admin/node":                          {sidecar.ScopeAdminRead, 0},
	"GET /admin/settings":                      {sidecar.ScopeAdminRead, 0},
	"GET /admin/sites":                         {sidecar.ScopeAdminRead, 0},
	"GET /admin/sites/{entry}/scope":           {sidecar.ScopeAdminRead, 0},
	"GET /admin/sites/{entry}/dns":             {sidecar.ScopeAdminRead, 0},
	"GET /admin/peers":                         {sidecar.ScopeAdminRead, 0},
	"GET /admin/upgrade":                       {sidecar.ScopeAdminRead, 0},
	"GET /admin/doctor":                        {sidecar.ScopeAdminRead, 0},
	"GET /admin/topics":                        {sidecar.ScopeAdminRead, 0},
	"GET /admin/topic-rules":                   {sidecar.ScopeAdminRead, 0},
	"GET /admin/tx/{txid}":                     {sidecar.ScopeAdminRead, 0},
	"GET /admin/tx":                            {sidecar.ScopeAdminRead, 0},
	"GET /admin/storage":                       {sidecar.ScopeAdminRead, 0},
	"GET /admin/storage/files":                 {sidecar.ScopeAdminRead, 0},
	"GET /admin/ohttp":                         {sidecar.ScopeAdminRead, 0},
	"GET /admin/storage/blocklist":             {sidecar.ScopeAdminRead, 0},
	"GET /admin/channels":                      {sidecar.ScopeAdminRead, 0},
	"GET /admin/channels/{id}":                 {sidecar.ScopeAdminRead, 0},
	"POST /admin/sites":                        {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"DELETE /admin/sites/{entry}":              {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"PUT /admin/sites/{entry}/pin":             {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"DELETE /admin/sites/{entry}/pin":          {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"PUT /admin/sites/{entry}/scope-limits":    {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"DELETE /admin/sites/{entry}/scope-limits": {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"POST /admin/peers":                        {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"DELETE /admin/peers":                      {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"DELETE /admin/peers/{identity}":           {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"PUT /admin/topics/{manager}":              {sidecar.ScopeAdminWrite, maxAdminTopicDeclarationBody},
	"DELETE /admin/topics/{manager}":           {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"PUT /admin/topic-rules":                   {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"DELETE /admin/topic-rules":                {sidecar.ScopeAdminWrite, maxAdminJSONBody},
	"PUT /admin/tx/{txid}":                     {sidecar.ScopeAdminWrite, 0}, // Configured per node.
	"POST /admin/tx":                           {sidecar.ScopeAdminWrite, maxAdminTxBatchBody},
	"POST /mempool/watch":                      {sidecar.ScopeWatch, maxSidecarWatchBody},
	"DELETE /mempool/watch":                    {sidecar.ScopeWatch, maxSidecarWatchBody},
}

type sidecarCallKey struct{}

type scopedCallMarker struct {
	grant                        sidecar.ScopedGrant
	scope, pattern, method, path string
}

func hasScopedCall(r *http.Request) bool {
	_, ok := r.Context().Value(sidecarCallKey{}).(scopedCallMarker)
	return ok
}

func scopedCallScope(r *http.Request) string {
	call, ok := r.Context().Value(sidecarCallKey{}).(scopedCallMarker)
	if !ok || call.pattern != r.Pattern || call.method != r.Method || call.path != r.URL.EscapedPath() {
		return ""
	}
	if _, sidecarBilled := sidecarEntryOf(r); sidecarBilled {
		return ""
	}
	if sidecarRoutes[r.Pattern].scope != call.scope || !call.grant.Valid(call.scope) {
		return ""
	}
	return call.scope
}

func scopedAdminCall(r *http.Request) bool {
	scope := scopedCallScope(r)
	return scope == sidecar.ScopeAdminRead || scope == sidecar.ScopeAdminWrite
}

// SetSidecarControl binds the scoped resolver before the registry starts its listener.
func (s *Server) SetSidecarControl(control *sidecar.Control, canonicalLimit, legacyLimit int64) {
	public := s.Handler()
	control.SetScopedRoutes(func(r *http.Request) sidecar.ScopedRoute {
		pattern, spec := s.scopedRoute(r)
		result := sidecar.ScopedRoute{
			Pattern: pattern, Scope: spec.scope,
			MaxBody: s.scopedRouteBodyLimit(pattern, spec.maxBody, canonicalLimit, legacyLimit),
			Stream:  pattern == "GET /data/subscribe",
		}
		if spec.scope != "" {
			result.Serve = func(w http.ResponseWriter, r *http.Request, grant sidecar.ScopedGrant) {
				call := scopedCallMarker{grant: grant, scope: spec.scope, pattern: pattern, method: r.Method, path: r.URL.EscapedPath()}
				public.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sidecarCallKey{}, call)))
			}
		}
		return result
	})
}

func (s *Server) scopedRouteBodyLimit(pattern string, limit, canonicalLimit, legacyLimit int64) int64 {
	switch pattern {
	case "/submit":
		limit = routeguard.BEEFRoute.WithMaxBody(canonicalLimit).MaxBody
	case "POST /overlay/submit":
		limit = routeguard.BEEFRoute.WithMaxBody(legacyLimit).MaxBody
	case "PUT /admin/tx/{txid}":
		limit = s.admin.cfg.TxFolderMaxBytes
	}
	// Apply the strictest public body ceiling, including when the scoped
	// admin dispatch goes directly to the mux inside the BRC-31 mount.
	if public, ok := brc31BodyRoutes[pattern]; ok {
		limit = min(limit, public.route.MaxBody)
	}
	return limit
}

// Handler returns the destination pattern for generated redirects as well as
// for real matches. Match the standard redirect handler type before using it.
var muxRedirectType = reflect.TypeOf(http.RedirectHandler("/", http.StatusTemporaryRedirect))

// Only the API mux and its admin sub-mux participate in scoped dispatch.
// The gateway host router, its site-host content and path handlers, TLS mesh,
// configured service forwarding, and certificate-gated dispatch grant no scope.
func (s *Server) scopedRoute(r *http.Request) (string, sidecarRoute) {
	handler, pattern := s.mux.Handler(r)
	if reflect.TypeOf(handler) == muxRedirectType {
		return "", sidecarRoute{}
	}
	if pattern == "/admin/" || pattern == "/admin" {
		handler, pattern = s.adminMux.Handler(r)
		if reflect.TypeOf(handler) == muxRedirectType {
			return "", sidecarRoute{}
		}
	}
	spec, ok := sidecarRoutes[pattern]
	if !ok {
		if _, known := sidecarNotGrantable[pattern]; known {
			return pattern, sidecarRoute{}
		}
		return "", sidecarRoute{}
	}
	method, _, _ := strings.Cut(pattern, " ")
	if pattern == "/submit" {
		method = http.MethodPost // The public wrapper owns its wrong-method response.
	}
	if r.Method != method {
		return pattern, sidecarRoute{} // In particular, GET patterns also match HEAD in ServeMux.
	}
	return pattern, spec
}
