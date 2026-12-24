package overlay

import (
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb/util"
	"golang.org/x/net/idna"
)

// ErrSelfDomainClaim reports a gossip claim naming this node's own origin, on
// any topic. The claim is dropped: a peer's unsigned word never replaces or
// shadows the node's own address.
var ErrSelfDomainClaim = errors.New("overlay: gossip claim names this node's own domain")

const (
	selfRegisteredTxID = "self-registered"
	gossipTxID         = "gossip"
)

// refusesSelfDomainLocked reports whether entry is a gossip claim for the
// origin of any self-registered entry, on any topic (a claim from the operator
// or the chain is not a peer claim).
func (d *Directory) refusesSelfDomainLocked(entry *PeerEntry) bool {
	if entry.TxID != gossipTxID {
		return false
	}
	claimed := normalizeSHIPOrigin(entry.Domain)
	iter := d.db.NewIterator(util.BytesPrefix(prefixSHIP), nil)
	defer iter.Release()
	for iter.Next() {
		var existing PeerEntry
		if json.Unmarshal(iter.Value(), &existing) == nil &&
			existing.TxID == selfRegisteredTxID && normalizeSHIPOrigin(existing.Domain) == claimed {
			return true
		}
	}
	return false
}

// NormalizeSHIPOrigin is normalizeSHIPOrigin for callers outside this package
// that match one origin against another, so there is one comparison form.
func NormalizeSHIPOrigin(domain string) string { return normalizeSHIPOrigin(domain) }

// normalizeSHIPOrigin lower-cases the scheme and host, drops one trailing dot
// of the host (the same host to a resolver), converts an international host to
// its ASCII (punycode) form, reads the port as a number (so ":0443" is 443),
// drops a default port (https 443, http 80) and trailing slashes, so spellings
// of one origin compare equal (a host the strict IDNA profile refuses, such as
// one with an underscore, still gets the plain punycode form). A value that
// does not parse is compared lower-cased and trimmed.
func normalizeSHIPOrigin(domain string) string {
	domain = strings.TrimSpace(domain)
	u, err := url.Parse(domain)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(strings.ToLower(domain), "/")
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname())
	host = strings.TrimSuffix(host, ".")
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	} else if ascii, err := idna.Punycode.ToASCII(host); err == nil {
		// The strict profile refuses a host such as one with an underscore; the
		// plain punycode conversion still gives its Unicode and punycode
		// spellings one form.
		host = ascii
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if number, err := strconv.ParseUint(port, 10, 16); err == nil {
		port = strconv.FormatUint(number, 10)
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/")
}
