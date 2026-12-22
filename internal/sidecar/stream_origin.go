package sidecar

import (
	"net/http"
	"net/url"
	"strings"
)

const (
	maxWebSocketOrigins = 16
	maxOriginBytes      = 512
)

func parseWebSocketOrigin(value string) *url.URL {
	if len(value) > maxOriginBytes || strings.ContainsAny(value, "?#%,\\ \t\r\n") {
		return nil
	}
	origin, err := url.Parse(value)
	if err != nil || origin.User != nil || origin.Path != "" ||
		(origin.Scheme != "http" && origin.Scheme != "https") ||
		strings.HasSuffix(origin.Host, ":") || !sameOriginAuthority(origin, origin) {
		return nil
	}
	return origin
}

func (e Entry) validWebSocketOrigins() bool {
	if len(e.WebSocketOrigins) > maxWebSocketOrigins {
		return false
	}
	for _, value := range e.WebSocketOrigins {
		if parseWebSocketOrigin(value) == nil {
			return false
		}
	}
	return true
}

// RFC 6455 §10.2 permits Origin checks before accepting a browser handshake.
func (e Entry) webSocketOrigin(req *http.Request) (string, bool) {
	values := req.Header.Values("Origin")
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 || connectionOptions(req.Header)["origin"] {
		return "", false
	}
	origin := parseWebSocketOrigin(values[0])
	if origin == nil {
		return "", false
	}
	publicURL, _ := req.Context().Value(publicURLKey{}).(string)
	public, err := url.Parse(publicURL)
	if err == nil && public.User == nil && origin.Scheme == public.Scheme && sameOriginAuthority(origin, public) {
		return values[0], true
	}
	for _, value := range e.WebSocketOrigins {
		allowed := parseWebSocketOrigin(value)
		if allowed != nil && origin.Scheme == allowed.Scheme && sameOriginAuthority(origin, allowed) {
			return values[0], true
		}
	}
	return "", false
}
