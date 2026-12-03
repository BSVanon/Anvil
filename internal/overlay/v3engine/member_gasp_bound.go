package v3engine

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

const (
	// MaxMemberGASPNodeResponseBytes admits the JSON hex expansion of every
	// transaction/proof pair accepted by the overlay's 16 MiB BEEF body limit,
	// plus ample fixed JSON/outpoint framing. The matching named-peer client
	// applies this cap to the decoded response consumed by OverlayGASPRemote.
	MaxMemberGASPNodeResponseBytes int64 = 2*routeguard.MaxBEEFBody + (64 << 10)

	// MaxSignedMemberGASPNodeResponseBytes bounds the outer BRC-31 envelope.
	// The decoded node payload is separately capped at the tighter limit above.
	MaxSignedMemberGASPNodeResponseBytes int64 = 4*MaxMemberGASPNodeResponseBytes + (64 << 10)

	// Four bytes reserved per encoded byte covers the measured retained
	// buffers: handler JSON, middleware signing buffer and auth-payload
	// serialization, including Go slice-capacity rounding. The fixed allowance
	// covers headers, request ID and signatures.
	memberGASPNodeSignedExpansion int64 = 4
	memberGASPNodeSignedFixed     int64 = 64 << 10
	memberGASPNodeJSONFixed       int64 = 256
	memberGASPRefusalReservation  int64 = 64 << 10

	// MemberGASPNodeTooLargeStatus is distinct from missing nodes and temporary
	// capacity, so the owned named-peer client can skip this output.
	MemberGASPNodeTooLargeStatus = http.StatusUnprocessableEntity

	// MemberGASPNodeSizeUnavailableStatus asks the owned member client to retry
	// without classifying or skipping the output.
	MemberGASPNodeSizeUnavailableStatus = http.StatusServiceUnavailable

	// GASPNodePermanentlyUnavailableStatus tells a sync client that the node
	// cannot be served and must be skipped rather than retried.
	GASPNodePermanentlyUnavailableStatus = http.StatusGone
)

type gaspNodeSizer interface {
	GASPNodeSize(context.Context, *chainhash.Hash) (rawTxBytes, proofBytes int64, err error)
}

func memberGASPNodeSignedReservation(encodedBytes int64) int64 {
	return memberGASPNodeSignedExpansion*encodedBytes + memberGASPNodeSignedFixed
}

func memberGASPNodeEncodedBound(rawTxBytes, proofBytes int64) (int64, bool) {
	if rawTxBytes < 0 || proofBytes < 0 || rawTxBytes > math.MaxInt64-proofBytes {
		return 0, false
	}
	pair := rawTxBytes + proofBytes
	if pair > (math.MaxInt64-memberGASPNodeJSONFixed)/2 {
		return 0, false
	}
	return 2*pair + memberGASPNodeJSONFixed, true
}

func (h *Handlers) reserveSignedMemberGASPNode(w http.ResponseWriter, r *http.Request, storage any, txid *chainhash.Hash) (int64, bool) {
	ticket, signed := routeguard.ResponseTicket(r.Context())
	if !signed {
		return 0, true
	}
	sizer, ok := storage.(gaspNodeSizer)
	if !ok {
		h.writeMemberGASPNodeSizeUnavailable(w, r, ticket)
		return 0, false
	}
	rawTxBytes, proofBytes, err := sizer.GASPNodeSize(r.Context(), txid)
	if err != nil {
		if errors.Is(err, anvilstorage.ErrGASPNodePermanentlyUnavailable) {
			writeMemberGASPNodePermanentlyUnavailable(w, r, ticket)
			return 0, false
		}
		h.writeMemberGASPNodeSizeUnavailable(w, r, ticket)
		return 0, false
	}
	bound, valid := memberGASPNodeEncodedBound(rawTxBytes, proofBytes)
	if !valid || bound > MaxMemberGASPNodeResponseBytes {
		writeMemberGASPNodeOversize(w, r, ticket, "node response exceeds server capacity")
		return 0, false
	}
	reservation := memberGASPNodeSignedReservation(bound)
	if err := ticket.Reserve(r.Context(), reservation); err != nil {
		reserveMemberGASPRefusal(r, ticket)
		writeGuardError(w, r, err, "encode member node: ")
		return 0, false
	}
	return reservation, true
}

func gaspNodePermanentlyUnavailable(ctx context.Context, storage any, txid *chainhash.Hash) bool {
	sizer, ok := storage.(gaspNodeSizer)
	if !ok {
		return false
	}
	_, _, err := sizer.GASPNodeSize(ctx, txid)
	return errors.Is(err, anvilstorage.ErrGASPNodePermanentlyUnavailable)
}

func (h *Handlers) writeMemberGASPNodeSizeUnavailable(w http.ResponseWriter, r *http.Request, ticket *routeguard.Ticket) {
	reserveMemberGASPRefusal(r, ticket)
	h.missingNodeSizeWarning.Do(func() {
		if h.Logger != nil {
			h.Logger.Warn("member GASP node size metadata unavailable; output will be retried")
		}
	})
	writeError(w, MemberGASPNodeSizeUnavailableStatus, "node response size temporarily unavailable")
}

func reserveMemberGASPRefusal(r *http.Request, ticket *routeguard.Ticket) {
	_ = ticket.Reserve(r.Context(), memberGASPRefusalReservation)
}

func writeMemberGASPNodeOversize(w http.ResponseWriter, r *http.Request, ticket *routeguard.Ticket, message string) {
	reserveMemberGASPRefusal(r, ticket)
	writeError(w, MemberGASPNodeTooLargeStatus, message)
}

func writeMemberGASPNodePermanentlyUnavailable(w http.ResponseWriter, r *http.Request, ticket *routeguard.Ticket) {
	reserveMemberGASPRefusal(r, ticket)
	writeError(w, GASPNodePermanentlyUnavailableStatus, "node permanently unavailable")
}

func writeSignedMemberGASPNode(w http.ResponseWriter, r *http.Request, node *gasp.Node, reservation int64) bool {
	ticket, signed := routeguard.ResponseTicket(r.Context())
	if !signed {
		return false
	}
	encoded, err := json.Marshal(node)
	if err != nil {
		writePublicError(w, http.StatusInternalServerError, "encode node failed", err)
		return true
	}
	encoded = append(encoded, '\n')
	if int64(len(encoded)) > MaxMemberGASPNodeResponseBytes {
		writeError(w, MemberGASPNodeTooLargeStatus, "node response exceeds server capacity")
		return true
	}
	actual := memberGASPNodeSignedReservation(int64(len(encoded)))
	if reservation > actual {
		ticket.Unreserve(reservation - actual)
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err = w.Write(encoded); err != nil && !errors.Is(err, http.ErrHandlerTimeout) {
		return true
	}
	return true
}
