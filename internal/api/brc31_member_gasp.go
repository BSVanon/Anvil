package api

import (
	"encoding/hex"
	"io"
	"net/http"
	"strings"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

const (
	memberUnauthorizedBody = `{"error":"authentication required"}`
	memberForbiddenBody    = `{"error":"member access required"}`
)

// MemberGASPConfig supplies the two canonical GASP handlers and the identity
// allowlist for their authenticated /member counterparts. AllowedPeers contains
// compressed public keys from [mesh] allowed_peers; an empty list admits nobody.
type MemberGASPConfig struct {
	SyncResponse http.Handler
	ForeignNode  http.Handler
	AllowedPeers []string
}

func (c MemberGASPConfig) normalized() MemberGASPConfig {
	allowed := make([]string, 0, len(c.AllowedPeers))
	for _, raw := range c.AllowedPeers {
		key := normalizedMemberKey(raw)
		if key != "" {
			allowed = append(allowed, key)
		}
	}
	c.AllowedPeers = allowed
	return c
}

func normalizedMemberKey(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func isMemberGASPRoute(path string) bool {
	return path == "/member/requestSyncResponse" || path == "/member/requestForeignGASPNode"
}

func (s *Server) registerMemberGASPRoutes(sub *http.ServeMux) {
	syncHandler := s.memberGASP.SyncResponse
	if syncHandler == nil {
		syncHandler = http.NotFoundHandler()
	}
	nodeHandler := s.memberGASP.ForeignNode
	if nodeHandler == nil {
		nodeHandler = http.NotFoundHandler()
	}
	s.registerBRC31Route(sub, "POST /member/requestSyncResponse", s.requireMember(syncHandler))
	s.registerBRC31Route(sub, "POST /member/requestForeignGASPNode", s.requireMember(nodeHandler))
}

func (s *Server) mountMemberGASPRoutes(wrapped http.Handler) {
	s.mux.Handle("/member/requestSyncResponse", wrapped)
	s.mux.Handle("/member/requestForeignGASPNode", wrapped)
}

func (s *Server) requireMember(next http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(s.memberGASP.AllowedPeers))
	for _, key := range s.memberGASP.AllowedPeers {
		allowed[key] = struct{}{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
		if err != nil || identity == nil {
			writeFixedMemberError(w, http.StatusUnauthorized, memberUnauthorizedBody)
			return
		}
		key := strings.ToLower(hex.EncodeToString(identity.Compressed()))
		if _, ok := allowed[key]; !ok {
			writeFixedMemberError(w, http.StatusForbidden, memberForbiddenBody)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeFixedMemberError(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
