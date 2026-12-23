package sidecar

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/overlay/limits"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"golang.org/x/sync/semaphore"
)

// The largest legal Atomic BEEF is 16 MiB. It can hold at most one output
// per nine bytes, so even with every index emitted, one reservation is under
// 84 MiB. 144 MiB also admits two near-limit BEEFs with ordinary index lists.
const AdmissionDecisionBytes int64 = 144 << 20

var ErrInvalidAdmissionBEEF = errors.New("invalid admission BEEF")

var admissionDecisions = semaphore.NewWeighted(AdmissionDecisionBytes)

type admissionBudgetObserverKey struct{}

// ObserveAdmissionBudget reports reservation deltas for this context.
// A release is reported before capacity is made available to another call.
func ObserveAdmissionBudget(ctx context.Context, observe func(int64)) context.Context {
	return context.WithValue(ctx, admissionBudgetObserverKey{}, observe)
}

type admissionSubjectKey struct{}

type admissionSubject struct {
	txid   chainhash.Hash
	atomic []byte
	beef   *transaction.Beef
}

// WithAdmissionSubject preserves the validated subject across optional merges.
// A raw submit can supply its unmerged parsed BEEF when it has no normalized
// Atomic bytes. Keep that source if it passes through the parsed boundary.
func WithAdmissionSubject(ctx context.Context, txid *chainhash.Hash, atomic []byte, beef *transaction.Beef) context.Context {
	if txid == nil {
		return ctx
	}
	if subject, ok := ctx.Value(admissionSubjectKey{}).(admissionSubject); ok && subject.txid == *txid {
		return ctx
	}
	return context.WithValue(ctx, admissionSubjectKey{}, admissionSubject{*txid, atomic, beef})
}

func admissionBEEF(ctx context.Context, txid *chainhash.Hash, beef *transaction.Beef) ([]byte, *transaction.Beef) {
	if subject, ok := ctx.Value(admissionSubjectKey{}).(admissionSubject); ok && subject.txid == *txid {
		return subject.atomic, subject.beef
	}
	return nil, beef
}

type admissionRequest struct {
	topic   string
	txid    string
	outputs []uint32
	beef    []byte
}

// Encode the same JSON directly into a bounded buffer. AppendEncode writes the
// base64 into the final body, avoiding an encoder pool holding large buffers.
func (r admissionRequest) bytes() []byte {
	topic, _ := json.Marshal(r.topic) // JSON strings always marshal.
	body := make([]byte, 0, admissionJSONSize(r.topic, len(r.outputs), len(r.beef)))
	body = append(body, `{"topic":`...)
	body = append(body, topic...)
	body = append(body, `,"txid":"`...)
	body = append(body, r.txid...)
	body = append(body, `","outputs":[`...)
	for i, index := range r.outputs {
		if i != 0 {
			body = append(body, ',')
		}
		body = strconv.AppendUint(body, uint64(index), 10)
	}
	body = append(body, `],"beef":"`...)
	body = base64.StdEncoding.AppendEncode(body, r.beef)
	return append(body, '"', '}')
}

func admissionJSONSize(topic string, outputs, atomicBytes int) int {
	const framing = len(`{"topic":"","txid":"","outputs":[],"beef":""}`)
	const txidHexBytes = 2 * chainhash.HashSize
	return framing + txidHexBytes + 6*len(topic) + 11*outputs +
		base64.StdEncoding.EncodedLen(atomicBytes)
}

func admissionDecisionWeight(topic string, outputs, atomicBytes int) int64 {
	// Charge the Atomic BEEF, base64 and framed JSON together, or the SDK
	// serialization buffers if larger. Include headroom for rounding and reply.
	jsonPeak := atomicBytes + base64.StdEncoding.EncodedLen(atomicBytes) +
		admissionJSONSize(topic, outputs, atomicBytes)
	return int64(max(4*atomicBytes, jsonPeak)) + 1<<20
}

func (r *Registry) decideAdmission(ctx context.Context, b *decisionBinding, topic string, beef *transaction.Beef, txid *chainhash.Hash, outputs []uint32, admit *[]*uint32) (err error, pressured bool) {
	if txid == nil {
		return invalidAdmissionBEEF(errors.New("missing subject")), false
	}
	atomic, beef := admissionBEEF(ctx, txid, beef)
	size := int64(len(atomic))
	if atomic == nil {
		size, err = beefnorm.AtomicBEEFSize(beef, *txid)
		if err != nil {
			return invalidAdmissionBEEF(err), false
		}
	}
	if size > limits.MaxSubmitBody {
		return ErrAdmissionRequestTooLarge, false
	}
	weight := admissionDecisionWeight(topic, len(outputs), int(size))
	if weight > AdmissionDecisionBytes {
		return invalidAdmissionBEEF(errors.New("invalid admission request shape")), false
	}
	waitCtx := ctx
	if !provenance.IsGASPSync(ctx) {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, b.entry().decisionDeadline())
		defer cancel()
	}
	if err := admissionDecisions.Acquire(waitCtx, weight); err != nil {
		return fmt.Errorf("waiting for sidecar admission memory: %w: %w", ErrFilterUnavailable, err), true
	}
	defer admissionDecisions.Release(weight)
	if observe, ok := ctx.Value(admissionBudgetObserverKey{}).(func(int64)); ok {
		observe(weight)
		defer observe(-weight)
	}

	if atomic == nil {
		atomic, err = beef.AtomicBytes(txid)
		if err != nil {
			return invalidAdmissionBEEF(err), false
		}
		if len(atomic) > int(limits.MaxSubmitBody) {
			return ErrAdmissionRequestTooLarge, false
		}
	}
	request := admissionRequest{topic, txid.String(), outputs, atomic}
	return r.decide(ctx, b, "/anvil/admit", request, admissionJSONSize(topic, len(outputs), int(limits.MaxSubmitBody)), filterResponseCap, "admit", admit), false
}

func invalidAdmissionBEEF(err error) error {
	return fmt.Errorf("%w: %w: %w", engine.ErrInvalidTransaction, ErrInvalidAdmissionBEEF, err)
}
