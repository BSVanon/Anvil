package v3engine

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// publicGASPNodeReplyCopies is how many encoded-size copies of a node the
// unsigned reply holds at once: the node's own hex strings, then the encoder's
// buffer.
const publicGASPNodeReplyCopies int64 = 2

// reservePublicGASPNode reserves, before the node is built, the heap the
// unsigned reply to a public /requestForeignGASPNode will hold, from the size
// metadata stored with the transaction: the member route reserves its reply
// the same way. The route's flat GASPAllowance covers a small node, so nothing
// more is reserved for one. A node whose reply cannot fit the guard is refused
// as too large, and one the guard cannot hold now answers busy. When the node's
// size is not known the reply is served as before, under the flat allowance.
func (h *Handlers) reservePublicGASPNode(w http.ResponseWriter, r *http.Request, ticket *routeguard.Ticket, storage any, txid *chainhash.Hash) bool {
	sizer, ok := storage.(gaspNodeSizer)
	if !ok {
		return true
	}
	rawTxBytes, proofBytes, err := sizer.GASPNodeSize(r.Context(), txid)
	if err != nil {
		return true
	}
	bound, valid := memberGASPNodeEncodedBound(rawTxBytes, proofBytes)
	if !valid || bound > MaxMemberGASPNodeResponseBytes {
		writeError(w, MemberGASPNodeTooLargeStatus, "node response exceeds server capacity")
		return false
	}
	if extra := publicGASPNodeReplyCopies*bound - ticket.Reserved(); extra > 0 {
		if err := ticket.Reserve(r.Context(), extra); err != nil {
			writeGuardError(w, r, err, "encode node: ")
			return false
		}
	}
	return true
}
