package api

import (
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/BSVanon/Anvil/internal/refusallog"
)

// Stable codes for the payment refusals a client can act on. Each one is
// answered 402, like every other refused payment, with the body shape of
// BRC-105 section 6.2 (status, code, description; writeCodedError,
// coded_error.go), except the ones for a node too busy to take the payment
// now, which are answered 503 with a Retry-After.
const (
	// codeDirectPaymentUnavailable: the node has no ARC client, so it takes
	// no X-Bsv-Payment (errDirectPaymentUnavailable).
	codeDirectPaymentUnavailable = "ERR_DIRECT_PAYMENT_UNAVAILABLE"
	// codePaymentMalformed: the X-Bsv-Payment header holds no transaction
	// the node parses (errPaymentMalformed).
	codePaymentMalformed = "ERR_PAYMENT_MALFORMED"
	// codeDirectPaymentUnverifiable: the direct payment's inputs cannot be
	// verified as sent: no inputs, more than maxDirectPaymentInputs, or an
	// input without the output it spends, its locking script or its
	// unlocking script (errDirectPaymentUnverifiable,
	// payment_direct_verify.go).
	codeDirectPaymentUnverifiable = "ERR_DIRECT_PAYMENT_UNVERIFIABLE"
	// codePaymentNotAccepted: ARC conclusively rejected the payment transaction
	// (checkARCAcceptance, payment_arc.go).
	codePaymentNotAccepted = "ERR_PAYMENT_NOT_ACCEPTED"
	// codePaymentReplayed: the payment's transaction already paid for a
	// request, on either payment path (paymentReplaySet, payment_replay.go).
	codePaymentReplayed = "ERR_PAYMENT_REPLAYED"
	// codePaymentReplayFull (503): durable replay protection is full,
	// unavailable, or closing, so accepting a new direct-payment transaction
	// could make an accepted one replayable after a restart. BRC-121 uses the
	// node wallet as its durable record and is not refused for store state.
	codePaymentReplayFull = "ERR_PAYMENT_REPLAY_FULL"
	// codePaymentTooOld: ARC reports the direct payment mined deeper than this
	// node accepts, or at a depth it cannot work out (checkPaymentDepth,
	// payment_arc.go).
	codePaymentTooOld = "ERR_PAYMENT_TOO_OLD"
	// codePaymentHeadersBehind: ARC reports the direct payment mined more
	// than maxPaymentHeightAboveTip blocks above this node's header tip, so
	// the node's headers are behind and it cannot confirm the payment's depth
	// (checkPaymentDepth, payment_arc.go). The same transaction can be
	// retried once they catch up.
	codePaymentHeadersBehind = "ERR_PAYMENT_HEADERS_BEHIND"
	// codeDirectPaymentBusy (503): every direct-payment ARC submit slot is
	// taken (errDirectPaymentSubmitsBusy, payment_submit.go).
	codeDirectPaymentBusy = "ERR_DIRECT_PAYMENT_BUSY"
	// codePaymentSubmitUncertain (503): ARC may have accepted the transaction,
	// but its answer was lost or could not be interpreted.
	codePaymentSubmitUncertain = "ERR_PAYMENT_SUBMIT_UNCERTAIN"
	// codePaymentRecording (503): the node cannot record another checked
	// fixed-address payment now (anvilwallet.ErrLegacyPaymentsFull), so the
	// transaction was not sent. The same code answers an offer the node
	// cannot record (payment_required.go).
	codePaymentRecording = "ERR_PAYMENT_RECORDING"
)

func paymentRefusalLogCode(code string) string {
	switch code {
	case codeDirectPaymentUnavailable:
		return codeDirectPaymentUnavailable
	case codePaymentMalformed:
		return codePaymentMalformed
	case codeDirectPaymentUnverifiable:
		return codeDirectPaymentUnverifiable
	case codePaymentNotAccepted:
		return codePaymentNotAccepted
	case codePaymentReplayed:
		return codePaymentReplayed
	case codePaymentReplayFull:
		return codePaymentReplayFull
	case codePaymentTooOld:
		return codePaymentTooOld
	case codePaymentHeadersBehind:
		return codePaymentHeadersBehind
	case codeDirectPaymentBusy:
		return codeDirectPaymentBusy
	case codePaymentSubmitUncertain:
		return codePaymentSubmitUncertain
	case codePaymentRecording:
		return codePaymentRecording
	default:
		return "payment_refused"
	}
}

// paymentRefusal is a payment refused with one of the codes above. One with a
// retryAfter is temporary or ambiguous, not proof that the payment is wrong:
// it is answered 503 with that Retry-After.
type paymentRefusal struct {
	code       string
	msg        string
	retryAfter time.Duration
	cause      error
	detail     string
}

func (e *paymentRefusal) Error() string         { return e.msg }
func (e *paymentRefusal) Unwrap() error         { return e.cause }
func (e *paymentRefusal) PublicMessage() string { return e.msg }

// errDirectPaymentUnavailable refuses every X-Bsv-Payment on a node with no
// ARC client. A direct payment carries its inputs' source outputs as the
// client wrote them (an Extended Format input, go-sdk v1.7.7
// transaction/input.go), and nothing else ties them to a transaction that
// exists. Only a node that broadcasts the payment and hears back that the
// network accepted it learns that the inputs exist and are unspent.
var errDirectPaymentUnavailable = &paymentRefusal{
	code: codeDirectPaymentUnavailable,
	msg:  "this node takes no X-Bsv-Payment because it has no ARC client to confirm that a payment's inputs exist and are unspent",
}

// errPaymentMalformed refuses a payment header that does not hold a
// transaction: not hex or base64, or bytes that do not parse as one, such as
// Atomic BEEF, which is not parsed.
func errPaymentMalformed(msg string, cause ...error) error {
	refusal := &paymentRefusal{code: codePaymentMalformed, msg: msg}
	if len(cause) > 0 {
		refusal.cause = cause[0]
	}
	return refusal
}

// writePaymentRejection answers a refused payment: 431 for a payment header
// refused by its size (paymentRejectionStatus, payment_bounds.go), a coded
// 503 for a busy paymentRefusal, a coded 402 for any other paymentRefusal,
// and a plain 402 for any other payment failure. The public description is
// fixed; diagnostics record the status, error class, and known code or reason.
func (pg *PaymentGate) writePaymentRejection(w http.ResponseWriter, r *http.Request, err error) {
	logger := pg.logger
	if logger == nil {
		logger = slog.Default()
	}
	status := paymentRejectionStatus(r, err)
	var refusal *paymentRefusal
	isRefusal := errors.As(err, &refusal)
	logStatus := status
	if status == http.StatusPaymentRequired && isRefusal && refusal.retryAfter > 0 {
		logStatus = http.StatusServiceUnavailable
	}
	if isRefusal {
		logger.Debug("direct payment rejected", "status", logStatus, "error_class", errclass.ErrorClass(err), "code", paymentRefusalLogCode(refusal.code))
	} else if reason := errclass.Reason(err); reason != "" {
		logger.Debug("direct payment rejected", "status", logStatus, "error_class", errclass.ErrorClass(err), "reason", reason)
	} else {
		logger.Debug("direct payment rejected", "status", logStatus, "error_class", errclass.ErrorClass(err))
	}
	if status == http.StatusPaymentRequired && isRefusal {
		message := "direct payment rejected: " + publicerr.Message(err, "payment refused")
		if refusal.retryAfter > 0 {
			refusallog.Log(r, http.StatusServiceUnavailable, refusallog.ReasonBusy)
			writeCodedUnavailable(w, refusal.retryAfter, refusal.code, message)
			return
		}
		writeCodedError(w, status, refusal.code, message)
		return
	}
	message := publicerr.Message(err, "")
	if message != "" {
		message = ": " + message
	}
	writeError(w, status, "direct payment rejected"+message)
}

// writeCodedUnavailable answers 503 with a stable code and a Retry-After of
// at least one second.
func writeCodedUnavailable(w http.ResponseWriter, retryAfter time.Duration, code, msg string) {
	setRetryAfter(w, retryAfter)
	writeCodedError(w, http.StatusServiceUnavailable, code, msg)
}

// setRetryAfter sets a Retry-After of retryAfter, rounded up to whole
// seconds and at least one.
func setRetryAfter(w http.ResponseWriter, retryAfter time.Duration) {
	secs := int64(math.Ceil(retryAfter.Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
}
