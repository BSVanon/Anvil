package channels

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// CH2-D: the payer's cooperative close (draft §7.2). The payer proves it holds
// P with a detached signature over a fixed JCS document; the node then runs
// its own close path (CH2-B) before it answers, so the payer's answer carries
// the txid that is already on the network.

// WireProtocol is the protocol identifier the draft's documents and routes
// carry (the BRC-42 protocol name, ProtocolName, is a different string).
const WireProtocol = "bsv-channel/v1"

// maxJCSInteger is the largest integer RFC 8785 serialises exactly (2^53 − 1).
const maxJCSInteger = 1<<53 - 1

// CloseRequest is the body of POST .../close.
type CloseRequest struct {
	ChannelID string
	Seq       uint64
	CloseSig  string // lowercase hex, strict DER, low S, no sighash byte
}

// CloseSigningBytes is the RFC 8785 (JCS) serialisation of
// {"channelId": id, "op": "close", "protocol": "bsv-channel/v1", "seq": seq}.
// The keys are already in sorted order, the strings need no escaping (the id
// is lowercase hex) and seq is an integer, so the canonical form is this
// fixed string. The payer signs its SHA-256.
func CloseSigningBytes(channelID string, seq uint64) []byte {
	return []byte(`{"channelId":"` + channelID + `","op":"close","protocol":"` + WireProtocol + `","seq":` + strconv.FormatUint(seq, 10) + `}`)
}

// CooperativeClose closes the channel at the payer's request. Any caller but
// the channel's payer is answered unknown-channel, like fund and reissue. The
// signature is checked against P before anything else is told; a seq other
// than lastSeq is stale (with lastSeq); a channel with no accepted update is
// nothing-to-close. A closing or closed channel answers its stored close
// again. A fresh close is broadcast through the scheduler before it returns.
func (s *Service) CooperativeClose(ctx context.Context, request CloseRequest, payerIdentity string) (*Record, error) {
	sig, err := validateCloseShape(request)
	if err != nil {
		return nil, coded(CodeMalformed, err)
	}
	if err := s.Authorize(request.ChannelID, payerIdentity); err != nil {
		return nil, err
	}
	lock := s.channelLock(request.ChannelID)
	lock.Lock()
	record, ok := s.store.Get(request.ChannelID)
	if !ok || record.PayerIdentityKey != payerIdentity {
		lock.Unlock()
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	payerKey, err := parsePublicKey(record.PayerKey)
	if err != nil {
		lock.Unlock()
		return nil, fmt.Errorf("stored payer key: %w", err)
	}
	digest := sha256.Sum256(CloseSigningBytes(request.ChannelID, request.Seq))
	if err := verifyDetachedSignature(sig, digest[:], payerKey); err != nil {
		lock.Unlock()
		return nil, coded(CodeBadSignature, err)
	}
	if request.Seq != record.LastSequence {
		lock.Unlock()
		return nil, stale(record)
	}
	wasActive := record.State == StateActive
	if record.State != StateClosing && record.State != StateClosed && record.LastSequence == 0 {
		lock.Unlock()
		return nil, coded(CodeNothingToClose, errors.New("no accepted update"))
	}
	record, err = s.prepareCloseLocked(ctx, request.ChannelID, nil)
	lock.Unlock()
	if err != nil {
		return nil, err
	}
	if wasActive {
		record = s.settleNow(ctx, record)
	}
	return record, nil
}

func validateCloseShape(request CloseRequest) ([]byte, error) {
	if len(request.ChannelID) != 64 || request.ChannelID != lowerHex(request.ChannelID) {
		return nil, errors.New("channelId must be 64 lowercase hex characters")
	}
	if _, err := hex.DecodeString(request.ChannelID); err != nil {
		return nil, errors.New("channelId must be hex")
	}
	if request.Seq > maxJCSInteger {
		return nil, errors.New("seq is above the JCS integer range")
	}
	if request.CloseSig == "" || request.CloseSig != lowerHex(request.CloseSig) {
		return nil, errors.New("closeSig must be lowercase hex")
	}
	sig, err := hex.DecodeString(request.CloseSig)
	if err != nil {
		return nil, errors.New("closeSig must be hex")
	}
	return sig, nil
}

// settleNow runs the scheduler's close path on a just-prepared close, so the
// broadcast precedes the payer's answer (§7.2 SHOULD). Without a scheduler
// the stored close waits for one.
func (s *Service) settleNow(ctx context.Context, record *Record) *Record {
	s.schedulerMu.Lock()
	scheduler := s.scheduler
	s.schedulerMu.Unlock()
	if scheduler == nil {
		return record
	}
	return scheduler.CloseNow(ctx, record)
}
