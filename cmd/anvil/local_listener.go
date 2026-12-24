package main

import (
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// trustedListenerUIDsEnv lists extra user ids (comma separated) whose
// listener on the node's API port the operator CLIs accept, for a node
// whose socket owner is not visible as its data directory's owner (a user
// namespace remap, for example). Unset, only root, the CLI's own user and
// the data directory's owner are accepted.
const trustedListenerUIDsEnv = "ANVIL_CLI_TRUSTED_LISTENER_UIDS"

// peerStatus is what the socket tables say about the far end of a connection.
type peerStatus int

const (
	peerUnreadable peerStatus = iota // the tables cannot be read here
	peerNoRow                        // the tables were read and hold no accepting row
	peerOwned                        // the accepting row was found, with an owning socket
	peerNotOwned                     // a row matches but no socket owns it yet (not accepted)
	peerUnaccepted                   // the row stayed unowned for the whole wait
)

// errForeignListener is the one error a refused listener produces. It names
// no uid, path or token.
var errForeignListener = errors.New("the listener on the node's API port is not run by the node's user, so nothing was sent and the operator token was not given to it")

// operatorNodeDataDir is the data directory of the node the CLI last loaded
// the configuration of. Its owner is the user the node runs as.
var operatorNodeDataDir atomic.Pointer[string]

// rememberOperatorNode records cfg's data directory for the listener check.
func rememberOperatorNode(cfg *config.Config) {
	rememberOperatorDataDir(cfg.Node.DataDir)
}

// rememberOperatorDataDir records dir as the data directory whose owner the
// listener check trusts as the node's own user. A caller that asks another
// node than the one loaded (root's observation) uses withOperatorDataDir, so
// one node's user is never trusted for another and the loaded node's directory
// stays.
func rememberOperatorDataDir(dir string) {
	operatorNodeDataDir.Store(&dir)
}

// withOperatorDataDir runs f with dir as the remembered data directory, then
// puts back what was remembered before. A caller that asks a node other than
// the one the CLI loaded (root's observation reads each unit's own daemon)
// trusts that node's user for the one probe only: the directory the CLI stored
// for its own node is not overwritten for a later read.
func withOperatorDataDir(dir string, f func()) {
	previous := operatorNodeDataDir.Load()
	rememberOperatorDataDir(dir)
	defer operatorNodeDataDir.Store(previous)
	f()
}

// operatorTrustedUIDs is the set of users whose process may answer a
// request that carries the operator token: root (it could read the token
// anyway), the CLI's own user, the owner of the node's data directory (the
// user the node runs as), and any listed in trustedListenerUIDsEnv.
func operatorTrustedUIDs() map[uint32]bool {
	trusted := map[uint32]bool{0: true}
	if uid := effectiveUID(); uid >= 0 {
		trusted[uint32(uid)] = true
	}
	if dir := operatorNodeDataDir.Load(); dir != nil && *dir != "" {
		if uid, ok := pathOwnerUID(*dir); ok {
			trusted[uid] = true
		}
	}
	for _, field := range strings.Split(os.Getenv(trustedListenerUIDsEnv), ",") {
		if uid, err := strconv.ParseUint(strings.TrimSpace(field), 10, 32); err == nil {
			trusted[uint32(uid)] = true
		}
	}
	return trusted
}

// errNotLocalListener is the error for a configured non-loopback address that
// no socket on this host answers: the address belongs to another machine.
var errNotLocalListener = errors.New("the node's configured address is not served from this host, so nothing was sent and the operator token was not given to it")

// listenerRefusal returns the sentinel err carries when the listener check
// refused the connection, and nil for any other failure.
func listenerRefusal(err error) error {
	switch {
	case errors.Is(err, errForeignListener):
		return errForeignListener
	case errors.Is(err, errNotLocalListener):
		return errNotLocalListener
	}
	return nil
}

// verifyNodeListener is the verifier of every client that sends the operator
// token to the node's own port. It looks up the user that owns the accepting
// end of the connection and refuses one the node's own user did not run, so a
// local user who bound the port while the node is down never sees the token.
//
// A peer at a non-loopback address must be a socket of this host: when the
// socket tables were read and hold no accepting row, the address belongs to
// another machine, and the token stays here. Where the tables cannot be read
// (no Linux proc tables), or a loopback peer has no row, the connection is
// let through: an attacker cannot switch the tables off, and the check does
// not break a host it cannot read. A connection the listener has not accepted
// has no owner in the tables (its row shows uid 0, which would read as root):
// the check waits a bounded time for the accept and refuses a listener that
// does not accept in that time, on loopback and elsewhere.
func verifyNodeListener(conn net.Conn) error {
	uid, status := peerSocketOwner(conn)
	switch status {
	case peerOwned:
		if !operatorTrustedUIDs()[uid] {
			return errForeignListener
		}
	case peerUnaccepted:
		return errForeignListener
	case peerNoRow:
		if remote, ok := conn.RemoteAddr().(*net.TCPAddr); ok && !remote.IP.IsLoopback() {
			return errNotLocalListener
		}
	}
	return nil
}

// operatorLoopbackHTTP is loopbackHTTP for a request that carries the
// operator token: the peer is checked before the first byte.
func operatorLoopbackHTTP(timeout time.Duration) *http.Client {
	return netguard.LoopbackClientVerified(netguard.TimeoutOptions(timeout), verifyNodeListener)
}
