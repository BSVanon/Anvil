package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/beefscan"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	headerBRC105Version = "X-BSV-Payment-Version"
	headerBRC105Sats    = "X-BSV-Payment-Satoshis-Required"
	headerBRC105Prefix  = "X-BSV-Payment-Derivation-Prefix"
	headerBRC105Paid    = "X-BSV-Payment-Satoshis-Paid"
)

type brc105PaymentEnvelope struct {
	ModeID           string `json:"modeId"`
	DerivationPrefix string `json:"derivationPrefix"`
	DerivationSuffix string `json:"derivationSuffix"`
	Transaction      []byte `json:"transaction"`
}

type brc105Gate struct {
	factory  *middleware.PaymentMiddlewareFactory
	wallet   wallet.Interface
	prefixes *brc105PrefixStore
	recovery *brc105RecoveryStore
}

// enableBRC105 uses the canonical payment middleware for nonce creation,
// wallet verification and internalization. The prefix store is Anvil's
// stricter, durable single-use extension described in payment_brc105_prefix.go.
func (pg *PaymentGate) enableBRC105(nodeWallet wallet.Interface, dataDir string) error {
	if nodeWallet == nil {
		return errors.New("BRC-105 requires the node wallet")
	}
	prefixes, err := openBRC105PrefixStore(dataDir)
	if err != nil {
		return err
	}
	recovery, err := openBRC105RecoveryStore(dataDir)
	if err != nil {
		_ = prefixes.close()
		return err
	}
	pg.brc105 = &brc105Gate{
		factory: middleware.NewPayment(nodeWallet,
			// The upstream middleware logs raw wallet errors. It is used only
			// for nonce issuance here, so keep those wallet details out of logs.
			middleware.WithPaymentLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
			middleware.WithRequestPriceCalculator(func(r *http.Request) (int, error) {
				return pg.priceForPath(r.URL.Path), nil
			}),
		),
		wallet:   nodeWallet,
		prefixes: prefixes,
		recovery: recovery,
	}
	pg.resumeBRC105Payments()
	return nil
}

func (pg *PaymentGate) closeBRC105() {
	if pg.brc105 != nil && pg.brc105.recovery != nil {
		pg.brc105.recovery.close()
	}
	if pg.brc105 != nil && pg.brc105.prefixes != nil {
		_ = pg.brc105.prefixes.close()
	}
}

// isBRC105Payment classifies every syntactically valid JSON object as BRC-105.
// Size is enforced only after classification so an oversized object cannot
// fall through to raw EF or a free relay attempt.
func isBRC105Payment(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			// A possible object must be decoded even when oversized; its size
			// error belongs to BRC-105 and must never fall through to raw EF.
		default:
			return false
		}
		break
	}
	dec := json.NewDecoder(bytes.NewBufferString(value))
	var object map[string]json.RawMessage
	if err := dec.Decode(&object); err != nil || object == nil {
		return false
	}
	var extra json.RawMessage
	return errors.Is(dec.Decode(&extra), io.EOF)
}

func parseBRC105Payment(value string) (*brc105PaymentEnvelope, error) {
	if err := checkPaymentHeaderSize(HeaderBSVPayment, value); err != nil {
		return nil, err
	}
	var payment brc105PaymentEnvelope
	if err := json.Unmarshal([]byte(value), &payment); err != nil {
		return nil, fmt.Errorf("invalid BRC-105 payment JSON: %w", err)
	}
	if payment.DerivationPrefix == "" || payment.DerivationSuffix == "" || len(payment.Transaction) == 0 {
		return nil, errors.New("BRC-105 payment is missing derivationPrefix, derivationSuffix or transaction")
	}
	return &payment, nil
}

func (pg *PaymentGate) offersBRC105(r *http.Request, payees []Payee, tokenGated, disabledFallback bool) bool {
	if pg == nil || pg.brc105 == nil || tokenGated || disabledFallback || len(payees) != 1 {
		return false
	}
	node := pg.nodePayee(r.URL.Path)
	return node != nil && payees[0].Role == node.Role && payees[0].LockingScriptHex == node.LockingScriptHex && payees[0].AmountSats == node.AmountSats
}

// addBRC105Offer asks the canonical middleware to mint the challenge, then
// durably records its nonce before copying the three payment headers to w.
// The caller retains its existing x402/BRC-121 body and headers.
func (pg *PaymentGate) addBRC105Offer(w http.ResponseWriter, r *http.Request) (bool, error) {
	if pg == nil || pg.brc105 == nil {
		return false, nil
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		return false, nil
	}
	if pg.issueLimiter != nil && !hasRateAdmission(r, pg.issueLimiter) && !pg.issueLimiter.allowRequestN(r, 1) {
		return false, nil
	}
	capture := newBRC105ResponseCapture()
	pg.brc105.factory.HTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		capture.status = http.StatusInternalServerError
	})).ServeHTTP(capture, r)
	if capture.status != http.StatusPaymentRequired {
		return false, nil
	}
	prefix := capture.header.Get(headerBRC105Prefix)
	if prefix == "" {
		return false, nil
	}
	identityTag, err := pg.brc105IdentityTag(r.Context(), identity)
	if err != nil {
		return false, err
	}
	if err := pg.brc105.prefixes.issue(prefix, identityTag); err != nil {
		if errors.Is(err, errBRC105PrefixUnavailable) {
			return false, err
		}
		return false, nil
	}
	for _, name := range []string{headerBRC105Version, headerBRC105Sats, headerBRC105Prefix} {
		w.Header().Set(name, capture.header.Get(name))
	}
	return true, nil
}

// serveBRC105 settles output zero using the reference middleware's wallet
// arguments, with Anvil's amount, identity and durable single-use checks first.
func (pg *PaymentGate) serveBRC105(w http.ResponseWriter, r *http.Request, next http.HandlerFunc, payees []Payee) {
	if pg.brc105 == nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_BRC105_UNAVAILABLE", "BRC-105 payments are not available on this node.")
		return
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required for BRC-105 payment.")
		return
	}
	payment, err := parseBRC105Payment(r.Header.Get(HeaderBSVPayment))
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errPaymentHeaderTooLarge) {
			status = http.StatusRequestHeaderFieldsTooLarge
		}
		writeCodedError(w, status, "ERR_MALFORMED_PAYMENT", "The BRC-105 payment header is invalid.")
		return
	}
	parsed, err := parseBRC121BEEF(payment.Transaction)
	if err != nil || parsed.Subject == nil || parsed.Tx == nil || parsed.Format != transaction.ATOMIC_BEEF ||
		beefscan.Consumed(payment.Transaction) != len(payment.Transaction) || parsed.Unbacked() != nil || len(parsed.Tx.Outputs) == 0 {
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The BRC-105 transaction is not a supported Atomic BEEF.")
		return
	}
	txid := *parsed.Subject
	paid := parsed.Tx.Outputs[0].Satoshis
	price := pg.priceForPath(r.URL.Path)
	if paid < uint64(price) || paid > uint64(^uint(0)>>1) {
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The BRC-105 payment does not pay the required amount in output zero.")
		return
	}
	_, err = base64.StdEncoding.DecodeString(payment.DerivationPrefix)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_DERIVATION_PREFIX", "The BRC-105 derivation prefix is invalid.")
		return
	}
	_, err = base64.StdEncoding.DecodeString(payment.DerivationSuffix)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_MALFORMED_PAYMENT", "The BRC-105 derivation suffix is invalid.")
		return
	}
	identityHex := hex.EncodeToString(identity.Compressed())
	identityTag, err := pg.brc105IdentityTag(r.Context(), identity)
	if err != nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment identity binding could not be checked.")
		return
	}
	forSelf := true
	derived, err := pg.brc105.wallet.GetPublicKey(r.Context(), wallet.GetPublicKeyArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: brc121Protocol,
			KeyID:      payment.DerivationPrefix + " " + payment.DerivationSuffix,
			Counterparty: wallet.Counterparty{
				Type: wallet.CounterpartyTypeOther, Counterparty: identity,
			},
		},
		ForSelf: &forSelf,
	}, "paymentMiddleware")
	if err != nil || derived == nil || derived.PublicKey == nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The node wallet could not verify the BRC-105 payment key.")
		return
	}
	address, err := bsvscript.NewAddressFromPublicKey(derived.PublicKey, true)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The node wallet could not verify the BRC-105 payment key.")
		return
	}
	wantScript, err := p2pkh.Lock(address)
	if err != nil || parsed.Tx.Outputs[0].LockingScript == nil ||
		!bytes.Equal(*parsed.Tx.Outputs[0].LockingScript, *wantScript) {
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The BRC-105 payment does not pay the issued key.")
		return
	}
	atomicBEEF, err := parsed.Atomic()
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The BRC-105 transaction could not be normalized.")
		return
	}
	// Keep what insertion needs durably before the prefix is consumed; a stop
	// before insertion leaves the record for the next start
	// (payment_brc105_recovery.go). Every outcome seen here removes it.
	kept, sealed, ok := pg.keepBRC105Payment(w, r, payment.DerivationPrefix, identityTag,
		brc105RecoveryRecord{TxID: txid.String(), BEEF: atomicBEEF, OutputIndex: 0},
		anvilwallet.EarningsDerivation{Protocol: brc121Protocol, KeyID: payment.DerivationPrefix + " " + payment.DerivationSuffix, Counterparty: identityHex})
	if !ok {
		return
	}
	defer pg.brc105.recovery.remove(kept)
	if err := pg.brc105.prefixes.claim(payment.DerivationPrefix, identityTag, txid.String()); err != nil {
		writeBRC105ClaimRefusal(w, err)
		return
	}
	claimFinished := false
	releaseAttempted := false
	releaseClaim := func() bool {
		if claimFinished {
			return true
		}
		if releaseAttempted {
			return false
		}
		releaseAttempted = true
		if err := pg.brc105.prefixes.release(payment.DerivationPrefix, txid.String()); err != nil {
			pg.logger.Error("BRC-105 payment claim release failed")
			return false
		}
		claimFinished = true
		return true
	}
	defer func() { _ = releaseClaim() }()
	switch pg.claimDirectReplay(txid) {
	case replayAccepted:
		_ = releaseClaim()
		writeCodedError(w, http.StatusConflict, "ERR_PAYMENT_REPLAYED", "The payment transaction was already used.")
		return
	case replayInFlight:
		_ = releaseClaim()
		writeCodedError(w, http.StatusConflict, "ERR_PAYMENT_OUTCOME_UNCERTAIN", "The payment transaction is already being checked.")
		return
	case replayFull:
		_ = releaseClaim()
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_REPLAY_FULL", "The payment replay store is full.")
		return
	case replayUnavailable:
		_ = releaseClaim()
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_REPLAY_UNAVAILABLE", "The payment replay store is unavailable.")
		return
	}
	replayFinished := false
	defer func() {
		if !replayFinished {
			pg.finishDirectReplay(txid, false)
		}
	}()
	walletErr := anvilwallet.InternalizeSealedEarnings(r.Context(), pg.brc105.wallet, atomicBEEF, 0, sealed,
		"Payment for request", nil, "paymentMiddleware")
	if walletErr != nil {
		pg.finishDirectReplay(txid, false)
		replayFinished = true
		if !releaseClaim() {
			writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment claim could not be released.")
			return
		}
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The node wallet did not accept the BRC-105 payment.")
		return
	}
	claimFinished = true
	pg.brc105.recovery.remove(kept)
	pg.finishDirectReplay(txid, true)
	replayFinished = true
	paidInt := int(paid)
	w.Header().Set(headerBRC105Paid, strconv.Itoa(paidInt))
	receipt := brc105Receipt(txid.String(), paidInt, payees)
	countBRC105Payment(paidInt)
	next(w, r.WithContext(pg.withPayment(r.Context(), receipt)))
}

func (pg *PaymentGate) brc105IdentityTag(ctx context.Context, identity *ec.PublicKey) (string, error) {
	result, err := pg.brc105.wallet.CreateHMAC(ctx, wallet.CreateHMACArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "payment identity binding"},
			KeyID:      "1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf},
		},
		Data: wallet.BytesList(identity.Compressed()),
	}, "paymentMiddleware")
	if err != nil || result == nil {
		return "", errors.New("wallet could not bind the payment identity")
	}
	return hex.EncodeToString(result.HMAC[:]), nil
}

func brc105Receipt(txid string, paid int, payees []Payee) *X402Receipt {
	receipt := &X402Receipt{TxID: txid, Satoshis: paid, outputs: make(map[string]uint64), totals: make(map[string]uint64)}
	for _, payee := range payees {
		script, err := hex.DecodeString(payee.LockingScriptHex)
		if err != nil {
			continue
		}
		receipt.outputs[string(script)] = uint64(paid)
		receipt.totals[string(script)] = uint64(paid)
	}
	return receipt
}

type brc105ResponseCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBRC105ResponseCapture() *brc105ResponseCapture {
	return &brc105ResponseCapture{header: make(http.Header)}
}

func (w *brc105ResponseCapture) Header() http.Header { return w.header }

func (w *brc105ResponseCapture) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *brc105ResponseCapture) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}
