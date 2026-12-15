package api

import (
	"net"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/content"
)

const invalidIsolatedHostBody = "isolated content host not found\n"

func (s *Server) contentIsolationHandler(next http.Handler) http.Handler {
	if s.isolatedHost == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if label, matched := isolatedLabelFromHost(r.Host, s.isolatedHost); matched {
			w.Header().Set(originAgentClusterHeader, "?1")
			origin, err := content.DecodeLabel(label)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(invalidIsolatedHostBody))
				return
			}
			if s.scopeIsolatedLabelHost(w, r, origin) {
				return
			}
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/" {
				http.Redirect(w, r, "/content/"+origin+":-1/", http.StatusFound)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if s.shouldRedirectContentNavigation(r) {
			origin, ok := s.navigationOrigin(r.URL.Path)
			if ok {
				label, err := content.EncodeLabel(origin)
				if err == nil {
					target := "https://" + label + "." + s.isolatedHost + r.URL.RequestURI()
					http.Redirect(w, r, target, http.StatusFound)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isolatedLabelFromHost(rawHost, parent string) (string, bool) {
	host := normalizeRequestHost(rawHost)
	suffix := "." + parent
	if !strings.HasSuffix(host, suffix) {
		return "", false
	}
	return strings.TrimSuffix(host, suffix), true
}

func normalizeRequestHost(host string) string {
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func (s *Server) shouldRedirectContentNavigation(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/content/") &&
		!r.URL.Query().Has("raw") && r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
		r.Header.Get("Sec-Fetch-Dest") == "document"
}

func (s *Server) navigationOrigin(path string) (string, bool) {
	pointer := strings.TrimPrefix(path, "/content/")
	if i := strings.IndexByte(pointer, '/'); i >= 0 {
		pointer = pointer[:i]
	}
	locator, _, _, err := content.SplitVersionLocator(pointer)
	if err != nil {
		return "", false
	}
	if s.contentServer == nil {
		return locator, true
	}
	return s.contentServer.ResolveOrigin(locator)
}
