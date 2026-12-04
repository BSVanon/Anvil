package api

import "net/http"

func (s *Server) Mux() *http.ServeMux { return s.mux }

func (s *Server) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(next)
}

// CorsWrap adds CORS headers to a handler. Exported for use by overlay engine.
func (s *Server) CorsWrap(next http.HandlerFunc) http.HandlerFunc {
	return cors(next)
}
