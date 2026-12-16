package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const defaultSiteMapIndexTimeout = 5 * time.Second
const maxCatalogPublishers = 16

type siteMapIndexResolver interface {
	IndexEntry(context.Context, string) (string, bool)
}

type catalogPublisher struct {
	Publisher     string `json:"publisher"`
	ContentOrigin string `json:"content_origin"`
}

func findCatalogRedirect(envs []*envelope.Envelope, appName, publisher string) string {
	if matches := catalogPublishers(envs, appName, publisher, 1); len(matches) > 0 {
		return matches[0].ContentOrigin
	}
	return ""
}

// catalogPublishers keeps each signer's newest matching listing in the store's
// newest-first order. The redirect routes only expose public listings.
func catalogPublishers(envs []*envelope.Envelope, appName, publisher string, limit int) []catalogPublisher {
	var matches []catalogPublisher
	seen := make(map[string]bool)
	for _, env := range envs {
		if env.Private {
			continue
		}
		var listing struct {
			Name          string `json:"name"`
			ContentOrigin string `json:"content_origin"`
		}
		if err := json.Unmarshal([]byte(env.Payload), &listing); err != nil {
			continue
		}
		if !strings.EqualFold(listing.Name, appName) || listing.ContentOrigin == "" {
			continue
		}
		pubBytes, err := hex.DecodeString(env.Pubkey)
		if err != nil {
			continue
		}
		pub, err := ec.PublicKeyFromBytes(pubBytes)
		if err != nil {
			continue
		}
		signer := hex.EncodeToString(pub.Compressed())
		if publisher != "" && !strings.EqualFold(signer, publisher) {
			continue
		}
		if seen[signer] {
			continue
		}
		seen[signer] = true
		matches = append(matches, catalogPublisher{Publisher: signer, ContentOrigin: listing.ContentOrigin})
		if len(matches) == limit {
			break
		}
	}
	return matches
}

func (s *Server) catalogEnvelopes() ([]*envelope.Envelope, error) {
	return s.queryPublicEnvelopes("anvil:catalog", 100, 0)
}

func (s *Server) catalogPin(appName string) (string, bool) {
	if strings.EqualFold(appName, config.ExplorerCatalogName) {
		return s.explorerPublisher, true
	}
	for name, publisher := range s.appPublishers {
		if strings.EqualFold(name, appName) {
			return publisher, true
		}
	}
	return "", false
}

// handleAppRedirect serves /app/{name} — redirects to the latest inscription
// for a named app from the anvil:catalog topic. Every node in the mesh can
// serve this because the catalog gossips across all peers.
func (s *Server) handleAppRedirect(w http.ResponseWriter, r *http.Request) {
	appName := r.PathValue("name")
	if appName == "" {
		writeError(w, http.StatusBadRequest, "app name required")
		return
	}

	publisher, pinned := s.catalogPin(appName)
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed query")
		return
	}
	if query.Has("publisher") {
		requested := query.Get("publisher")
		if len(query["publisher"]) != 1 || !config.IsCatalogPublisherKey(requested) {
			writeError(w, http.StatusBadRequest, "publisher must be a single valid compressed public key in hex")
			return
		}
		if pinned && !strings.EqualFold(requested, publisher) {
			writeError(w, http.StatusNotFound, "publisher not found for app")
			return
		}
		publisher = requested
	}
	if pinned && publisher == "" {
		writeError(w, http.StatusNotFound, "catalog lookup disabled for app")
		return
	}

	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "no envelope store")
		return
	}

	envs, err := s.catalogEnvelopes()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "catalog query failed")
		return
	}

	matches := catalogPublishers(envs, appName, publisher, maxCatalogPublishers)
	switch len(matches) {
	case 0:
		writeError(w, http.StatusNotFound, fmt.Sprintf("app %q not found in catalog or has no content_origin", appName))
	case 1:
		http.Redirect(w, r, s.appRedirectTarget(r.Context(), matches[0].ContentOrigin), http.StatusFound)
	default:
		const description = "Multiple publishers list this app name"
		writeJSON(w, http.StatusConflict, struct {
			codedError
			Publishers []catalogPublisher `json:"publishers"`
		}{
			codedError: codedError{Status: "error", Code: "ERR_APP_NAME_AMBIGUOUS", Description: description, Error: description},
			Publishers: matches,
		})
	}
}

// handleAppRedirectWithFallback is like handleAppRedirect but falls back
// to a configured content origin when the catalog has no matching entry.
// Used by /explorer to survive catalog expiry.
func (s *Server) handleAppRedirectWithFallback(w http.ResponseWriter, r *http.Request, fallbackOrigin string) {
	if s.envelopeStore != nil && s.explorerPublisher != "" {
		envs, err := s.catalogEnvelopes()
		if err == nil {
			if origin := findCatalogRedirect(envs, config.ExplorerCatalogName, s.explorerPublisher); origin != "" {
				target := s.appRedirectTarget(r.Context(), origin)
				http.Redirect(w, r, target, http.StatusFound)
				return
			}
		}
	}

	// Fall back to configured origin
	if fallbackOrigin != "" {
		target := s.appRedirectTarget(r.Context(), fallbackOrigin)
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	writeError(w, http.StatusNotFound, "explorer not configured")
}

func (s *Server) appRedirectTarget(ctx context.Context, outpoint string) string {
	resolved := s.resolveSiteMapTarget(ctx, outpoint)
	if s.isolatedHost != "" {
		labelOutpoint := outpoint
		if s.contentServer != nil {
			if origin, ok := s.contentServer.ResolveOrigin(outpoint); ok {
				labelOutpoint = origin
			}
		}
		if label, err := content.EncodeLabel(labelOutpoint); err == nil {
			base := "https://" + label + "." + s.isolatedHost
			if strings.HasSuffix(resolved, ":-1/") {
				return base + "/"
			}
			return base + "/content/" + resolved
		}
	}
	target := "/content/" + resolved
	if s.publicURL != "" {
		target = s.publicURL + target
	}
	return target
}

// resolveSiteMapTarget preserves the existing origin unless the shared map
// resolver quickly finds a valid index.html entry. A map stays addressed by
// its locator so relative links resolve through the directory route. Content
// serving off leaves the resolver nil, so redirects do no content fetches.
func (s *Server) resolveSiteMapTarget(ctx context.Context, origin string) string {
	if s.siteMapIndexResolver == nil || s.contentServer == nil {
		return origin
	}
	timeout := s.siteMapIndexTimeout
	if timeout <= 0 {
		timeout = defaultSiteMapIndexTimeout
	}
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, ok := s.siteMapIndexResolver.IndexEntry(lookupCtx, origin); ok {
		return origin + ":-1/"
	}
	return origin
}
