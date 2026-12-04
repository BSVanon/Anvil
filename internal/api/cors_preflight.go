package api

import (
	"net/http"
	"path"
	"strings"
)

// serveCORSPreflight exists because ServeMux answers 405 to OPTIONS on
// method-specific patterns before their CORS middleware can run.
func (s *Server) serveCORSPreflight(w http.ResponseWriter, r *http.Request) bool {
	requestedMethod := r.Header.Get("Access-Control-Request-Method")
	if r.Method != http.MethodOptions || requestedMethod == "" {
		return false
	}
	if requestedMethod == http.MethodConnect {
		return false
	}

	escapedPath := r.URL.EscapedPath()
	if escapedPath != serveMuxCleanPath(escapedPath) {
		return false
	}

	if _, pattern := s.mux.Handler(r); pattern != "" {
		return false
	}

	requested := *r
	requested.Method = requestedMethod
	_, pattern := s.mux.Handler(&requested)
	if pattern == "" || serveMuxTrailingSlashRedirect(&requested, pattern) {
		return false
	}

	if isPaidBRC31Pattern(pattern) {
		s.writePaidPreflight(w, r)
		return true
	}
	cors(func(http.ResponseWriter, *http.Request) {})(w, r)
	return true
}

// serveMuxCleanPath matches net/http.cleanPath. ServeMux uses the escaped path
// and preserves a trailing slash while removing dot segments and duplicate slashes.
func serveMuxCleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		if len(p) == len(np)+1 && strings.HasPrefix(p, np) {
			np = p
		} else {
			np += "/"
		}
	}
	return np
}

type serveMuxMatchMarker struct{}

func (*serveMuxMatchMarker) ServeHTTP(http.ResponseWriter, *http.Request) {}

// serveMuxTrailingSlashRedirect distinguishes a registered match from
// ServeMux's generated slash redirect without invoking either handler. An
// unclean path is a different redirect class handled by the caller.
func serveMuxTrailingSlashRedirect(r *http.Request, pattern string) bool {
	escapedPath := r.URL.EscapedPath()
	if escapedPath != serveMuxCleanPath(escapedPath) {
		return false
	}
	probe := http.NewServeMux()
	marker := &serveMuxMatchMarker{}
	probe.Handle(pattern, marker)
	h, _ := probe.Handler(r)
	return h != marker
}
