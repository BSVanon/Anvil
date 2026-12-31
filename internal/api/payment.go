package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// x402 HTTP headers per merkleworks-x402-spec v1.0.
const (
	// HeaderX402Proof named the deprecated X402-Proof scheme's payment
	// header. The scheme was removed: the header buys nothing and is never
	// a credential. That is an approximation, not quite true everywhere —
	// see the three exceptions noted on Middleware's final branch below.
	HeaderX402Proof   = "X402-Proof"
	HeaderX402Receipt = "X402-Receipt"
	// Direct payment: an Extended Format (BRC-30) tx; raw and Atomic BEEF are refused.
	HeaderBSVPayment = "X-Bsv-Payment"
)

// --- Challenge (server → client) ---

// Payee identifies a payment recipient in a multi-payee challenge.
// Per NON_CUSTODIAL_PAYMENT_POLICY.md, each party receives directly
// from the consumer — the node never intermediates.
type Payee struct {
	Role             string `json:"role"`               // "infrastructure" (node) or "content" (app)
	LockingScriptHex string `json:"locking_script_hex"` // P2PKH (or other) locking script
	AmountSats       int    `json:"amount_sats"`        // minimum satoshis for this payee
}

// --- Receipt (server → client) ---

type X402Receipt struct {
	TxID         string            `json:"txid"`
	Satoshis     int               `json:"satoshis"`
	Timestamp    int64             `json:"timestamp"`
	outputs      map[string]uint64 // what the payment paid, never sent (paid_outputs_context.go)
	indexed      []verifiedOutput  // the same outputs with transaction indexes, never sent
	totals       map[string]uint64 // the sum paid to each script, for earnings only, never sent
	nodeCoverage uint64            // what a BRC-121 payment paid the node, never sent (brc121.go)
	nodeOutput   *int              // BRC-121's verified x-bsv-vout, never sent
}

// --- PaymentGate ---

// PaymentGate holds the state for 402 payment gating.
// It is topic-aware: when a request targets a topic with monetization
// metadata, the challenge and verification adapt to the declared model.
type PaymentGate struct {
	sidecarEvents atomic.Pointer[sidecar.Journal]

	priceSats        int
	payeeScriptHex   string
	certificates     *paymentCertificatePolicy
	arcClient        *txrelay.ARCClient // for mempool acceptance verification
	resolver         *TopicMonetizationResolver
	clientKey        func(*http.Request) string // the key a client's BRC-121 payments are throttled under (payment_bodyshare.go, brc121_share.go)
	issueLimiter     *RateLimiter               // existing per-address admission for BRC-105 prefix issuance
	brc121           *brc121Gate                // BRC-121 payments, nil when the gate takes none (brc121.go)
	brc121Off        string                     // why the gate takes no BRC-121 payments
	brc105           *brc105Gate                // authenticated BRC-105 payments, nil when durable acceptance is unavailable
	channels         channelPayments            // payment-channel updates, nil when the node runs no channels (payment_channel.go)
	channelTerms     func(*http.Request) string // the terms URL a channel 402 names
	wallet           wallet.Interface
	paymentScripts   *anvilwallet.PaymentScriptStore
	legacyFixedPayee bool

	allowPassthrough bool
	allowSplit       bool
	maxAppPriceSats  int

	// Per-endpoint pricing overrides (path → satoshis). If a path is in
	// this map, its price overrides priceSats for that endpoint.
	endpointPrices map[string]int

	// offerChecks is the server's routes, for the binding table's checks
	// before a multipart-capable offer (payment_offer_checks.go).
	offerChecks *Server

	headerTip         func() uint32 // the node's header tip (checkPaymentDepth, payment_arc.go)
	headerAtHeight    func(uint32) ([]byte, error)
	headersFresh      func(time.Time) bool
	replays           *paymentReplaySet // accepted payments, on either path (payment_replay.go)
	recoveries        *directPaymentRecoverySet
	logger            *slog.Logger
	replayStore       *directPaymentReplayStore
	replayFileOps     *directPaymentReplayFileOps
	replayTicks       <-chan time.Time
	replayDataDir     string
	replayMemoryOnly  bool
	replayCounts      paymentReplayCounts
	replayStateMu     sync.Mutex
	replayState       paymentReplayState
	directClaims      int
	directClaimsDone  chan struct{}
	replayLastCleanup time.Time
	replayStop        chan struct{}
	replayDone        chan struct{}
	replayStopOnce    sync.Once
	replayNewerWarned bool
}

type paymentReplayCounts struct {
	mu                 sync.Mutex
	writeFailures      uint64
	writeFailureLogged time.Time
	malformedRecords   uint64
	damagedHeaders     uint64
	cleanupFailures    uint64
	cleanupLogged      time.Time
}

// PaymentGateConfig configures the 402 payment gate.
type PaymentGateConfig struct {
	PriceSats        int
	PayeeScriptHex   string
	ARCClient        *txrelay.ARCClient
	Resolver         *TopicMonetizationResolver
	AllowPassthrough bool
	AllowSplit       bool
	MaxAppPriceSats  int
	EndpointPrices   map[string]int // path → satoshis override
	HeaderTip        func() uint32  // the node's header tip, nil if it has none
	HeaderAtHeight   func(uint32) ([]byte, error)
	HeadersFresh     func(time.Time) bool
	Logger           *slog.Logger
	DataDir          string
	Wallet           wallet.Interface
	PaymentScripts   *anvilwallet.PaymentScriptStore
	LegacyFixedPayee bool
	replayFileOps    *directPaymentReplayFileOps
	replayTicks      <-chan time.Time
	issueLimiter     *RateLimiter
}

// NewPaymentGate creates a spec-compliant x402 payment gate.
// Returns nil only when no payment enforcement is possible.
func NewPaymentGate(cfg PaymentGateConfig) *PaymentGate {
	appMonetizationEnabled := cfg.AllowPassthrough || cfg.AllowSplit
	nodeCharges := cfg.PriceSats > 0
	for _, price := range cfg.EndpointPrices {
		nodeCharges = nodeCharges || price > 0
	}

	if !nodeCharges && !appMonetizationEnabled {
		return nil
	}
	if nodeCharges && cfg.PayeeScriptHex == "" {
		return nil
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	pg := &PaymentGate{
		priceSats:        cfg.PriceSats,
		payeeScriptHex:   cfg.PayeeScriptHex,
		arcClient:        cfg.ARCClient,
		resolver:         cfg.Resolver,
		allowPassthrough: cfg.AllowPassthrough,
		allowSplit:       cfg.AllowSplit,
		maxAppPriceSats:  cfg.MaxAppPriceSats,
		endpointPrices:   cfg.EndpointPrices,
		headerTip:        cfg.HeaderTip,
		headerAtHeight:   cfg.HeaderAtHeight,
		headersFresh:     cfg.HeadersFresh,
		replays:          newPaymentReplaySet(directPaymentReplayWindow, directPaymentReplayCapacity, time.Now, cfg.HeaderTip),
		recoveries:       newDirectPaymentRecoverySet(directPaymentReplayWindow, time.Now),
		logger:           logger,
		issueLimiter:     cfg.issueLimiter,
		wallet:           cfg.Wallet,
		paymentScripts:   cfg.PaymentScripts,
		legacyFixedPayee: cfg.LegacyFixedPayee,
		replayFileOps:    cfg.replayFileOps,
		replayTicks:      cfg.replayTicks,
	}
	pg.openPaymentReplayStore(cfg.DataDir)
	if cfg.Wallet != nil {
		if err := pg.enableBRC105(cfg.Wallet, cfg.DataDir); err != nil {
			if reason := errclass.Reason(err); reason != "" {
				pg.logger.Warn("BRC-105 payments are off", "error_class", errclass.ErrorClass(err), "reason", reason)
			} else {
				pg.logger.Warn("BRC-105 payments are off", "error_class", errclass.ErrorClass(err))
			}
		}
	}
	return pg
}

func (pg *PaymentGate) close() {
	pg.closePaymentReplayStore()
	pg.closeBRC121()
	pg.closeBRC105()
}

// priceForPath returns the per-endpoint price if configured, else the default.
// Infrastructure paths (/content/, /.well-known/) are always free.
func (pg *PaymentGate) priceForPath(path string) int {
	// Infrastructure paths are always free — CDN content and discovery endpoints
	if strings.HasPrefix(path, "/content/") || strings.HasPrefix(path, "/.well-known/") {
		return 0
	}
	if pg.endpointPrices != nil {
		if price, ok := pg.endpointPrices[path]; ok {
			return price
		}
	}
	return pg.priceSats
}

// Middleware returns the HTTP middleware that enforces 402 payment.
func (pg *PaymentGate) Middleware(next http.HandlerFunc) http.HandlerFunc {
	if pg == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		// [certgate.payments]: admission comes before any challenge or
		// settlement on a gated path (certgate_payments.go).
		if pg.certificates.refuse(w, r) {
			return
		}
		r = pg.withNodePrice(r) // read per envelope (node_price_context.go)
		topic := r.URL.Query().Get("topic")
		payees, tokenGated, disabledFallback, ruleErr := pg.resolvePayees(r)
		if ruleErr != nil {
			writeRuleUnavailable(w)
			return
		}
		// Skip the toll only when THIS request's token gate already
		// validated a token for this exact topic; payment.go sets no auth signal.
		if tokenGated && appTokenTopicMatches(r, topic) {
			next(w, r)
			return
		}
		// A disabled content-payment model cannot be unlocked by the node's
		// own fallback payee. Serve the ordinary redacted response without
		// offering a payment that cannot reveal it.
		if disabledFallback {
			next(w, r)
			return
		}
		if len(payees) == 0 {
			next(w, r)
			return
		}

		// A channel update (payment_channel.go) is checked before any other
		// method: with another method's headers it is double-payment (§6.4
		// rule 2), whichever method would otherwise have been served.
		if pg.hasChannelPayment(r) {
			if carriesOtherPayment(r) {
				writeChannelRefusal(w, errChannelDoublePayment)
				return
			}
			if pg.offersChannel(r, payees, tokenGated, disabledFallback) {
				pg.serveChannel(w, r, next, payees)
				return
			}
		}
		method := selectPaymentMethod(r, pg.takesBRC121(r))
		if method == paymentMethodBRC121 {
			pg.serveBRC121(w, r, next, payees, tokenGated, disabledFallback) // brc121.go
			return
		}
		proofHeader := r.Header.Get(HeaderX402Proof)
		bsvPayment := r.Header.Get(HeaderBSVPayment)
		if sidecarRequestOf(r).binding != "" && (proofHeader != "" || bsvPayment == "") {
			pg.issueSidecarPaymentOffer(w, r, payees)
			return
		}
		if proofHeader == "" && bsvPayment == "" {
			offer := pg.brc121Offer(r, payees, tokenGated, disabledFallback)
			if offer > 0 {
				if pg.offersBRC105(r, payees, tokenGated, disabledFallback) {
					if _, err := pg.addBRC105Offer(w, r); err != nil {
						writeBRC105OfferRefusal(w, err)
						return
					}
				}
				pg.addChannelOffer(w, r, payees, tokenGated, disabledFallback)
				pg.issueBRC121Offer(w, offer)
				return
			}
			if pg.offersBRC105(r, payees, tokenGated, disabledFallback) {
				if _, err := pg.addBRC105Offer(w, r); err != nil {
					writeBRC105OfferRefusal(w, err)
					return
				}
			}
			pg.addChannelOffer(w, r, payees, tokenGated, disabledFallback)
			pg.issueDirectPaymentOffer(w, r, payees, codePaymentRequired, "")
			return
		}

		// A syntactically valid JSON object selects BRC-105. It is never
		// retried as raw EF when its fields or payment fail validation.
		if method == paymentMethodBRC105 {
			if !pg.offersBRC105(r, payees, tokenGated, disabledFallback) {
				writeCodedError(w, http.StatusBadRequest, "ERR_BRC105_UNAVAILABLE", "BRC-105 is available only for a single node payee.")
				return
			}
			pg.serveBRC105(w, r, next, payees)
			return
		}

		// X-Bsv-Payment: an Extended Format tx that pays the payees
		// directly. The node's own output must match one live issued script,
		// or the fixed compatibility payee while that setting remains on.
		if method == paymentMethodDirect {
			binding := paymentRequestBinding(r)
			resolvedPayees, earning, err := pg.directPaymentPayees(bsvPayment, payees, binding)
			if err != nil {
				pg.writePaymentRejection(w, r, err)
				return
			}
			receipt, err := pg.verifyDirectPaymentEarningBound(r.Context(), bsvPayment, resolvedPayees, binding, earning)
			if err != nil {
				pg.writePaymentRejection(w, r, err)
				return
			}
			receiptJSON, _ := json.Marshal(receipt)
			w.Header().Set(HeaderX402Receipt, base64Url(receiptJSON))
			countPayment(r, receipt)
			pg.sidecarEvents.Load().RecordPayment(r, receipt.Satoshis, receipt.TxID)
			// Paid, never authenticated (withPayment, paid_outputs_context.go).
			pg.servePaidResult(w, r, next, receipt, method)
			return
		}

		// X402-Proof named the removed scheme's payment header. A request
		// that still sends it never reaches a verifier and buys nothing —
		// but "treated as no payment" is an approximation, not quite true
		// in three places:
		//  (a) mixed with a BRC-121 x-bsv-* header, it trips the mixed-
		//      methods refusal (400 ERR_BRC121_MIXED_METHODS, brc121.go)
		//      before reaching here, instead of the 402 below;
		//  (b) on a node that would otherwise send the BRC-121 offer
		//      above, its presence still produces THIS direct offer
		//      instead of that one, naming the removed scheme and with no
		//      x-bsv-* fields;
		//  (c) carriesCredential (tip_credential.go) counts it as a
		//      credential, so a verified tip update that also carries it
		//      loses the free tip path and is routed into this gate.
		pg.issueDirectPaymentOffer(w, r, payees, codeProofPaymentUnavailable, "proof payments aren't offered by this node")
	}
}

func (s *PaymentGate) SetSidecarEvents(events *sidecar.Journal) {
	s.sidecarEvents.Store(events)
}
