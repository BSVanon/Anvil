package api

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/counters"
)

// Payment channels as a paid-route method (CH2-A, draft bsv-channel/v1 §6).
// The payer sends a signed split update in four headers; the node records it
// through the channel service as one compare-and-swap, then serves the route.

const (
	headerChannelID      = "x-bsv-channel"
	headerChannelSeq     = "x-bsv-channel-seq"
	headerChannelAmount  = "x-bsv-channel-amount"
	headerChannelSig     = "x-bsv-channel-sig"
	headerChannelAccept  = "x-bsv-channel-accept"
	headerChannelTerms   = "x-bsv-channel-terms"
	headerChannelBalance = "x-bsv-channel-balance"
	headerChannelError   = "x-bsv-channel-error"

	channelTermsPath   = "/.well-known/bsv-channel/v1/terms"
	maxChannelHeaderNo = uint64(1)<<53 - 1
)

var errChannelDoublePayment error = &channels.Error{Code: channels.CodeDoublePayment}

// channelPayments is what the gate needs of the channel service.
type channelPayments interface {
	AcceptPaidUpdate(ctx context.Context, update channels.Update) (record *channels.Record, debit uint64, err error)
}

// SetChannelPayments makes the gate take channel updates on routes it prices
// for the node alone. terms gives the terms URL for a request's 402. It is
// called once, before the gate serves.
func (pg *PaymentGate) SetChannelPayments(service channelPayments, terms func(*http.Request) string) {
	if pg == nil || service == nil {
		return
	}
	pg.channels, pg.channelTerms = service, terms
}

// carriesChannelHeaders reports whether r names the channel method at all.
func carriesChannelHeaders(r *http.Request) bool {
	for _, name := range []string{headerChannelID, headerChannelSeq, headerChannelAmount, headerChannelSig} {
		if r.Header.Get(name) != "" {
			return true
		}
	}
	return false
}

// carriesOtherPayment reports whether r also names another payment method
// (§6.4 rule 2): BRC-105 or direct X-Bsv-Payment, BRC-121, or the removed
// X402-Proof scheme.
func carriesOtherPayment(r *http.Request) bool {
	return r.Header.Get(HeaderBSVPayment) != "" || r.Header.Get(headerBRC121Beef) != "" || r.Header.Get(HeaderX402Proof) != ""
}

// offersChannel mirrors offersBRC105: the method is offered where the node is
// the only payee at its own price, never on a token-gated or split route.
func (pg *PaymentGate) offersChannel(r *http.Request, payees []Payee, tokenGated, disabledFallback bool) bool {
	if pg.channels == nil || tokenGated || disabledFallback || len(payees) != 1 {
		return false
	}
	node := pg.nodePayee(r.URL.Path)
	return node != nil && payees[0].Role == node.Role && payees[0].LockingScriptHex == node.LockingScriptHex && payees[0].AmountSats == node.AmountSats
}

// addChannelOffer adds the §6.2 headers to a 402 the gate is about to write.
func (pg *PaymentGate) addChannelOffer(w http.ResponseWriter, r *http.Request, payees []Payee, tokenGated, disabledFallback bool) {
	if !pg.offersChannel(r, payees, tokenGated, disabledFallback) {
		return
	}
	h := w.Header()
	if h.Get(headerBRC121Sats) == "" {
		h.Set(headerBRC121Sats, strconv.Itoa(payees[0].AmountSats))
	}
	h.Set(headerChannelAccept, "1")
	if pg.channelTerms != nil {
		h.Set(headerChannelTerms, pg.channelTerms(r))
	}
}

// channelHeaderNumber parses a §6.1 header number: decimal digits, no sign,
// no leading zero, at most 2^53 − 1.
func channelHeaderNumber(value string) (uint64, bool) {
	if value == "" || len(value) > 16 || (len(value) > 1 && value[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(value, 10, 64)
	return n, err == nil && n <= maxChannelHeaderNo
}

// parseChannelUpdate reads the four payer headers (§6.3, rule 1).
func parseChannelUpdate(r *http.Request) (channels.Update, bool) {
	update := channels.Update{ChannelID: r.Header.Get(headerChannelID), Signature: r.Header.Get(headerChannelSig)}
	if len(update.ChannelID) != 64 || !isLowerHex(update.ChannelID) || update.Signature == "" || !isLowerHex(update.Signature) {
		return channels.Update{}, false
	}
	var ok bool
	if update.Sequence, ok = channelHeaderNumber(r.Header.Get(headerChannelSeq)); !ok {
		return channels.Update{}, false
	}
	if update.Amount, ok = channelHeaderNumber(r.Header.Get(headerChannelAmount)); !ok {
		return channels.Update{}, false
	}
	return update, true
}

func isLowerHex(s string) bool {
	if len(s)%2 != 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// writeChannelRefusal answers a refused paid request with the §8 code in the
// header and a `{"error": code}` body; the body is free because the route is
// not served. A stale refusal also carries the node's seq and amount.
func writeChannelRefusal(w http.ResponseWriter, err error) {
	code := channels.ErrorCode(err)
	status := channelRefusalStatus(code)
	if code == "" {
		code = channels.CodeUnavailable
	}
	var stale *channels.StaleError
	if code == channels.CodeStale && errors.As(err, &stale) {
		w.Header().Set(headerChannelSeq, strconv.FormatUint(stale.Seq, 10))
		w.Header().Set(headerChannelAmount, strconv.FormatUint(stale.Amount, 10))
	}
	w.Header().Set(headerChannelError, code)
	writeChannelCode(w, status, code)
}

func channelRefusalStatus(code string) int {
	switch code {
	case channels.CodeMalformed, channels.CodeDoublePayment, channels.CodeTermsViolation:
		return http.StatusBadRequest
	case channels.CodeStale:
		return http.StatusConflict
	case channels.CodeUnknownChannel, channels.CodeNotCredited, channels.CodeClosed,
		channels.CodeExceedsDeposit, channels.CodeInsufficientPayment, channels.CodeBadSignature:
		return http.StatusPaymentRequired
	default:
		return http.StatusServiceUnavailable
	}
}

// serveChannel runs §6.4 for a request that names the channel method on a
// route that offers it: the update is recorded before the handler runs, and a
// refused update serves nothing. The route's real price is the debit floor.
func (pg *PaymentGate) serveChannel(w http.ResponseWriter, r *http.Request, next http.HandlerFunc, payees []Payee) {
	update, ok := parseChannelUpdate(r)
	if !ok {
		writeChannelRefusal(w, &channels.Error{Code: channels.CodeMalformed})
		return
	}
	update.Price = uint64(payees[0].AmountSats)
	record, debit, err := pg.channels.AcceptPaidUpdate(r.Context(), update)
	if err != nil {
		writeChannelRefusal(w, err)
		return
	}
	w.Header().Set(headerChannelSeq, strconv.FormatUint(record.LastSequence, 10))
	w.Header().Set(headerChannelBalance, strconv.FormatUint(record.DepositValue-record.Fee-record.LastAmount, 10))
	counters.Paid.Inc()
	counters.Earn("channel", debit)
	receipt := &X402Receipt{Satoshis: int(debit), Timestamp: time.Now().Unix(), nodeCoverage: debit}
	if script, err := hex.DecodeString(payees[0].LockingScriptHex); err == nil {
		receipt.outputs = map[string]uint64{string(script): debit}
		receipt.totals = map[string]uint64{string(script): debit}
	}
	next(w, r.WithContext(pg.withPayment(r.Context(), receipt)))
}
