package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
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
	totals       map[string]uint64 // the sum paid to each script, for earnings only, never sent
	nodeCoverage uint64            // what a BRC-121 payment paid the node, never sent (brc121.go)
	journalTxID  string            // BRC-121 entry dropped only after the paid handler returns
}

// --- PaymentGate ---

// PaymentGate holds the state for 402 payment gating.
// It is topic-aware: when a request targets a topic with monetization
// metadata, the challenge and verification adapt to the declared model.
type PaymentGate struct {
	priceSats      int
	payeeScriptHex string
	arcClient      *txrelay.ARCClient // for mempool acceptance verification
	resolver       *TopicMonetizationResolver
	clientKey      func(*http.Request) string // the key a client's BRC-121 payments are throttled under (payment_bodyshare.go, brc121_share.go)
	brc121         *brc121Gate                // BRC-121 payments, nil when the gate takes none (brc121.go)
	brc121Off      string                     // why the gate takes no BRC-121 payments

	allowPassthrough bool
	allowSplit       bool
	maxAppPriceSats  int

	// Per-endpoint pricing overrides (path → satoshis). If a path is in
	// this map, its price overrides priceSats for that endpoint.
	endpointPrices map[string]int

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
	replayFileOps    *directPaymentReplayFileOps
	replayTicks      <-chan time.Time
}

// NewPaymentGate creates a spec-compliant x402 payment gate.
// Returns nil only when no payment enforcement is possible.
func NewPaymentGate(cfg PaymentGateConfig) *PaymentGate {
	appMonetizationEnabled := cfg.AllowPassthrough || cfg.AllowSplit
	nodeCharges := cfg.PriceSats > 0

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
		replayFileOps:    cfg.replayFileOps,
		replayTicks:      cfg.replayTicks,
	}
	pg.openPaymentReplayStore(cfg.DataDir)
	return pg
}

func (pg *PaymentGate) close() {
	pg.closePaymentReplayStore()
	pg.closeBRC121()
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
		r = pg.withNodePrice(r) // read per envelope (node_price_context.go)
		topic := r.URL.Query().Get("topic")
		payees, tokenGated, disabledFallback := pg.resolvePayees(r)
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

		if pg.takesBRC121(r) {
			pg.serveBRC121(w, r, next, payees, tokenGated, disabledFallback) // brc121.go
			return
		}
		proofHeader := r.Header.Get(HeaderX402Proof)
		bsvPayment := r.Header.Get(HeaderBSVPayment)
		if proofHeader == "" && bsvPayment == "" {
			offer := pg.brc121Offer(r, payees, tokenGated, disabledFallback)
			if offer > 0 {
				pg.issueBRC121Offer(w, offer)
				return
			}
			pg.issueDirectPaymentOffer(w, r, payees, codePaymentRequired, "")
			return
		}

		// X-Bsv-Payment: an Extended Format tx that pays the payees
		// directly, with no challenge (verifyDirectPayment).
		if bsvPayment != "" && proofHeader == "" {
			receipt, err := pg.verifyDirectPaymentBound(r.Context(), bsvPayment, payees, paymentRequestBinding(r))
			if err != nil {
				pg.writePaymentRejection(w, r, err)
				return
			}
			receiptJSON, _ := json.Marshal(receipt)
			w.Header().Set(HeaderX402Receipt, base64Url(receiptJSON))
			countPayment(r, receipt)
			// Paid, never authenticated (withPayment, paid_outputs_context.go).
			next(w, r.WithContext(pg.withPayment(r.Context(), receipt)))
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
