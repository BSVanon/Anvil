package api

import (
	"net/http"
)

// serveCORSPreflight exists because ServeMux answers 405 to OPTIONS on
// method-specific patterns before their CORS middleware can run.
func (s *Server) serveCORSPreflight(w http.ResponseWriter, r *http.Request) bool {
	requestedMethod := r.Header.Get("Access-Control-Request-Method")
	if r.Method != http.MethodOptions || requestedMethod == "" {
		return false
	}

	if _, pattern := s.mux.Handler(r); pattern != "" {
		return false
	}

	requested := *r
	requested.Method = requestedMethod
	if _, pattern := s.mux.Handler(&requested); pattern == "" {
		return false
	}

	cors(func(http.ResponseWriter, *http.Request) {})(w, r)
	return true
}
