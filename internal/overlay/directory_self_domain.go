package overlay

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/syndtr/goleveldb/leveldb/util"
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

// normalizeSHIPOrigin lower-cases the scheme and host, drops a default port
// (https 443, http 80) and trailing slashes, so spellings of one origin compare
// equal. A value that does not parse is compared lower-cased and trimmed.
func normalizeSHIPOrigin(domain string) string {
	domain = strings.TrimSpace(domain)
	u, err := url.Parse(domain)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(strings.ToLower(domain), "/")
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/")
}
