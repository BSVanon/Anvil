package handles

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/netguard"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const maxManifestBytes = 64 << 10

var errManifestRedirect = errors.New("manifest redirect refused")

func anchorHTTPClient(timeout time.Duration, transport http.RoundTripper) *http.Client {
	client := &http.Client{Transport: transport, Timeout: timeout}
	if transport == nil {
		client = netguard.PublicClient(netguard.Options{Timeout: timeout})
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// D-3.1-k: redirects are UNCERTAIN in BRC-68 and BRC-169 §5.1.
		// WalletPermissionsManager.ts:1678-1698 permits cross-origin redirects.
		// Require the original HTTPS origin and allow at most three hops.
		target := req.URL
		port := 443
		if target.Port() != "" {
			port, _ = strconv.Atoi(target.Port())
		}
		if len(via) > 3 || target.Scheme != "https" || port != 443 ||
			!strings.EqualFold(target.Hostname(), via[0].URL.Hostname()) || netguard.CheckPublicURL(target) != nil {
			return errManifestRedirect
		}
		req.Header.Del("Referer")
		return nil
	}
	return client
}

func fetchAnchor(ctx context.Context, client *http.Client, d Domain) (Anchor, AnchorOutcome) {
	// BRC-68 Location & Protocol rules 1–3 and BRC-169 §§5.1, 5.7.
	u := &url.URL{Scheme: "https", Host: string(d), Path: "/manifest.json"}
	if netguard.CheckPublicURL(u) != nil {
		return Anchor{}, AnchorUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Anchor{}, AnchorUnavailable
	}
	req.Header.Set("User-Agent", "Anvil manifest")
	resp, err := netguard.PublicDo(client, req)
	if err != nil {
		return Anchor{}, AnchorUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return Anchor{}, AnchorAbsent
	case http.StatusOK:
	default:
		return Anchor{}, AnchorUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil || len(body) > maxManifestBytes {
		return Anchor{}, AnchorUnavailable
	}
	return parseAnchorManifest(d, body)
}

func parseAnchorManifest(d Domain, body []byte) (Anchor, AnchorOutcome) {
	var root, metanet, trust, handles map[string]json.RawMessage
	if !utf8.Valid(body) || json.Unmarshal(body, &root) != nil || root == nil {
		return Anchor{}, AnchorUnavailable
	}
	// BRC-169 §5.1: the trust key is the certifier, a missing handles
	// object means no handle service, and only the major version gates use.
	if json.Unmarshal(root["metanet"], &metanet) != nil || json.Unmarshal(metanet["trust"], &trust) != nil {
		return Anchor{}, AnchorNonConforming
	}
	var key string
	if json.Unmarshal(trust["publicKey"], &key) != nil {
		return Anchor{}, AnchorNonConforming
	}
	key = anchorKey(key)
	if key == "" {
		return Anchor{}, AnchorNonConforming
	}
	rawHandles, ok := metanet["handles"]
	if !ok {
		return Anchor{}, AnchorNoHandles
	}
	var version string
	if json.Unmarshal(rawHandles, &handles) != nil || json.Unmarshal(handles["version"], &version) != nil {
		return Anchor{}, AnchorNonConforming
	}
	major, _, _ := strings.Cut(version, ".")
	if major != "1" {
		return Anchor{}, AnchorNonConforming
	}
	resolve := "https://" + string(d) + "/.well-known/metanet-handles/resolve"
	// UNCERTAIN: BRC-169 §5.1 specifies an absolute HTTPS URL and a default
	// for an absent value. Treat an invalid published value as absent.
	var published string
	if json.Unmarshal(handles["resolve"], &published) == nil {
		if u, err := url.Parse(published); err == nil && u.Scheme == "https" && netguard.CheckPublicURL(u) == nil {
			resolve = published
		}
	}
	var messageBox string
	if json.Unmarshal(handles["messagebox"], &messageBox) != nil || !validAnchorMessageBox(messageBox) {
		messageBox = ""
	}
	return Anchor{Domain: d, CertifierKey: key, HandlesMajor: 1, ResolveURL: resolve, MessageBox: messageBox}, AnchorOK
}

func validAnchorMessageBox(raw string) bool {
	if raw == "" || len(raw) > 512 || strings.ContainsAny(raw, "?#") || !messaging.QualifyHost(raw) {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && netguard.CheckPublicURL(u) == nil
}

func anchorKey(key string) string {
	if len(key) != 66 || (key[:2] != "02" && key[:2] != "03") {
		return ""
	}
	encoded, err := hex.DecodeString(key)
	if err != nil {
		return ""
	}
	if _, err := ec.ParsePubKey(encoded); err != nil {
		return ""
	}
	return strings.ToLower(key)
}
