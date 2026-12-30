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

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/beefscan"
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/storage"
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

var errBRC105RequiresWallet = errclass.Fixed("BRC-105 requires the node wallet")

// enableBRC105 uses the canonical payment middleware for nonce creation,
// wallet verification and internalization. The prefix store is Anvil's
// stricter, durable single-use extension described in payment_brc105_prefix.go.
func (pg *PaymentGate) enableBRC105(nodeWallet wallet.Interface, dataDir string) error {
	if nodeWallet == nil {
		return errBRC105RequiresWallet
	}
	recovery, err := openBRC105RecoveryStore(dataDir)
	if err != nil {
		return err
	}
	prefixes, err := openBRC105PrefixStoreWith(dataDir, syncBRC105Directory, recovery)
	if err != nil {
		recovery.close()
		return err
	}
	pg.brc105 = &brc105Gate{
		factory: middleware.NewPayment(nodeWallet,
			// The upstream middleware logs raw wallet errors. It is used only
			// for nonce issuance here, so keep those wallet details out of logs.
			middleware.WithPaymentLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
			middleware.WithRequestPriceCalculator(func(r *http.Request) (int, error) {
				return pg.requestPrice(r), nil
			}),
		),
		wallet:   nodeWallet,
		prefixes: prefixes,
		recovery: recovery,
	}
	prefixes.mu.Lock()
	prefixes.log = pg.logger
	prefixes.mu.Unlock()
	prefixes.startSweep(brc105PrefixSweepEvery)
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
	return decodeBRC105Payment(value)
}

func parseBRC105RequestPayment(r *http.Request) (*brc105PaymentEnvelope, error) {
	value := r.Header.Get(HeaderBSVPayment)
	if hasBRC105MultipartPayment(r) {
		// The signed storage envelope has already passed its own size cap.
		return decodeBRC105Payment(value)
	}
	return parseBRC105Payment(value)
}

func decodeBRC105Payment(value string) (*brc105PaymentEnvelope, error) {
	var payment brc105PaymentEnvelope
	if err := json.Unmarshal([]byte(value), &payment); err != nil {
		return nil, fmt.Errorf("invalid BRC-105 payment JSON: %w", err)
	}
	if payment.DerivationPrefix == "" || payment.DerivationSuffix == "" || len(payment.Transaction) == 0 {
		return nil, errors.New("BRC-105 payment is missing derivationPrefix, derivationSuffix or transaction")
	}
	return &payment, nil
}

func parseBRC105Transaction(raw []byte) *beefnorm.BEEF {
	parsed, err := parseBRC121BEEF(raw)
	if err != nil || parsed.Subject == nil || parsed.Tx == nil || parsed.Format != transaction.ATOMIC_BEEF ||
		beefscan.Consumed(raw) != len(raw) || parsed.Unbacked() != nil || len(parsed.Tx.Outputs) == 0 {
		return nil
	}
	return parsed
}

var (
	errBRC105StorageRecordingUnavailable = errors.New("BRC-105 storage recovery is unavailable")
	// errBRC105OfferAnswered: the route's own refusal is already written.
	errBRC105OfferAnswered = errors.New("BRC-105 offer refused by the route")
)

func (pg *PaymentGate) offersBRC105(r *http.Request, payees []Payee, tokenGated, disabledFallback bool) bool {
	if pg == nil || pg.brc105 == nil || tokenGated || disabledFallback || len(payees) != 1 {
		return false
	}
	node := pg.nodePayee(r)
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
	row, multipart := brc105MultipartRow(r)
	if multipart && pg.refuseBeforeBRC105Offer(w, r, row) {
		return false, errBRC105OfferAnswered
	}
	// An unavailable journal answers before the middleware mints a nonce or the
	// wallet binds the identity: nothing is created that could not be recorded.
	if err := pg.brc105.prefixes.ready(); err != nil {
		return false, err
	}
	storageRequest := isBRC105StorageRequest(r)
	if storageRequest {
		// Check the capacity for one full recovery record at offer time.
		// Settlement takes the slot when the client returns with a payment.
		store, _ := r.Context().Value(brc105StorageStoreKey{}).(*storage.Store)
		recovery := pg.brc105.recovery
		if store == nil || !recovery.ready() || store.CheckDiskSpace(recovery.dir, brc105StorageRecoveryMaxBytes) != nil {
			return false, errBRC105StorageRecordingUnavailable
		}
	}
	// No offer on a multipart row while the store can record no payment (full,
	// its directory read-only or not a directory), whatever the offer would
	// advertise. A multipart offer also needs room for one record of the
	// largest payment. Without it, a row that took header payments before it
	// took forms makes the header-only offer it made then (BRC-118 §4.1: a
	// client assumes header only; SDK 4.1.1 aborts a larger payment before
	// sending it). /broadcast and POST /data keep step 1's rule: no offer.
	advertise := multipart && !storageRequest && row.offerAdvertisesMultipart(r)
	if multipart && !storageRequest {
		recovery := pg.brc105.recovery
		free, ok := recovery.canRecord()
		if !ok {
			return false, errBRC105StorageRecordingUnavailable
		}
		if (advertise || row.offerNeedsLargeRecord) && !hasLargeRoom(free) {
			if row.offerNeedsLargeRecord {
				return false, errBRC105StorageRecordingUnavailable
			}
			advertise = false
		}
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
	if err := pg.brc105.prefixes.issueBound(prefix, identityTag, brc105BindingOf(r)); err != nil {
		if errors.Is(err, errBRC105PrefixUnavailable) {
			return false, err
		}
		return false, nil
	}
	for _, name := range []string{headerBRC105Version, headerBRC105Sats, headerBRC105Prefix} {
		w.Header().Set(name, capture.header.Get(name))
	}
	if advertise || (multipart && storageRequest && row.offerAdvertisesMultipart(r)) { // never on GET or HEAD (brc105MultipartRow)
		setBRC105Transports(w.Header(), "header, multipart")
	}
	return true, nil
}

func writeBRC105OfferRefusal(w http.ResponseWriter, err error) {
	if errors.Is(err, errBRC105OfferAnswered) {
		return
	}
	if errors.Is(err, errBRC105StorageRecordingUnavailable) {
		writeCodedUnavailable(w, directPaymentBusyRetry, "ERR_PAYMENT_RECORDING", "The payment could not be recorded.")
		return
	}
	writeCodedError(w, http.StatusServiceUnavailable, "ERR_BRC105_UNAVAILABLE", "BRC-105 durable payment state is unavailable.")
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
	if refuseOverBRC105Payload(w, r) {
		return
	}
	payment, err := parseBRC105RequestPayment(r)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errPaymentHeaderTooLarge) {
			status = http.StatusRequestHeaderFieldsTooLarge
		}
		writeCodedError(w, status, "ERR_MALFORMED_PAYMENT", "The BRC-105 payment header is invalid.")
		return
	}
	if !pg.brc105.prefixes.matchesBinding(payment.DerivationPrefix, brc105BindingOf(r)) {
		writeBRC105ClaimRefusal(w, errBRC105PrefixUnknown)
		return
	}
	parsed := parseBRC105Transaction(payment.Transaction)
	if parsed == nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The BRC-105 transaction is not a supported Atomic BEEF.")
		return
	}
	txid := *parsed.Subject
	paid := parsed.Tx.Outputs[0].Satoshis
	price := pg.requestPrice(r)
	name, record, retry := pg.brc105StoredAttempt(r, payment.DerivationPrefix, txid.String())
	if retry && record.Request == "" {
		retry = pg.brc105.prefixes.challengeLive(payment.DerivationPrefix)
	}
	if retry && record.Price > 0 {
		price = record.Price
	}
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
	retry = retry && pg.brc105.prefixes.claimedBy(payment.DerivationPrefix, identityTag, txid.String())
	if retry {
		r = pg.withNodePrice(withRoutePrice(r, price))
	} else if price != pg.requestPrice(r) {
		writeBRC105ClaimRefusal(w, errBRC105PrefixUnknown)
		return
	}
	if !retry {
		name = ""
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
	address, err := bsvscript.NewAddressFromPublicKey(derived.PublicKey, chainnet.Active().MainnetAddresses())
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
	pg.settleBRC105(w, r, next, payment, identityTag, identityHex, txid, parsed.Tx, atomicBEEF, name, retry)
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
