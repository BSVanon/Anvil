package api

import (
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/content"
)

const originAgentClusterHeader = "Origin-Agent-Cluster"

func (s *Server) scopeIsolatedLabelHost(w http.ResponseWriter, r *http.Request, hostOrigin string) bool {
	foreign, locator, result := s.isolatedContentOrigin(r.URL.Path)
	if result == content.RecordedOriginUnknown {
		s.logger.Warn("isolated content origin is unknown", "locator", locator)
		w.Header().Set("Content-Security-Policy", "sandbox")
		return false
	}
	if result != content.RecordedOriginKnown || foreign == hostOrigin {
		return false
	}
	if isolatedDocumentRequest(r) {
		label, err := content.EncodeLabel(foreign)
		if err == nil {
			http.Redirect(w, r, "https://"+label+"."+s.isolatedHost+r.URL.RequestURI(), http.StatusFound)
			return true
		}
	}
	w.Header().Set("Content-Security-Policy", "sandbox")
	return false
}

func (s *Server) isolatedContentOrigin(path string) (string, string, content.RecordedOriginResult) {
	if !strings.HasPrefix(path, "/content/") || s.contentServer == nil {
		return "", "", content.RecordedOriginInvalid
	}
	pointer := strings.TrimPrefix(path, "/content/")
	if i := strings.IndexByte(pointer, '/'); i >= 0 {
		pointer = pointer[:i]
	}
	locator, _, _, err := content.SplitVersionLocator(pointer)
	if err != nil {
		return "", "", content.RecordedOriginInvalid
	}
	origin, result := s.contentServer.ResolveRecordedOrigin(locator)
	return origin, locator, result
}

func isolatedDocumentRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	mode := strings.ToLower(r.Header.Get("Sec-Fetch-Mode"))
	if mode == "navigate" || mode == "nested-navigate" {
		return true
	}
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Dest")) {
	case "document", "iframe", "frame", "embed", "object", "fencedframe":
		return true
	default:
		return false
	}
}
