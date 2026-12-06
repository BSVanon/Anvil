package channels

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// defaultLookupDeadline bounds one status call or proof fetch made by the
// scheduler (CH2-R2-3, K2).
const defaultLookupDeadline = 10 * time.Second

type ProofSource interface {
	FetchBEEF(string) ([]byte, string, error)
	TxStatus(string) (*spv.TxStatusResult, error)
}

type ContextualProofSource interface {
	TxStatusContext(context.Context, string) (*spv.TxStatusResult, error)
}

type Service struct {
	config       Config
	store        *Store
	wallet       KeyWallet
	chain        chaintracker.ChainTracker
	proofs       ProofSource
	identityKey  string
	admissionMu  sync.Mutex
	channelLocks [64]sync.Mutex
	now          func() time.Time
	// lookupDeadline bounds each status call and each proof fetch the
	// scheduler makes (CH2-R2-3).
	lookupDeadline time.Duration
	fetchSlots     chan struct{}

	beforeCreditCommit  func()
	beforeUpdateCommit  func()
	beforeReissueCommit func()
	beforePruneLock     func(*Record)
	beforeStatusLock    func()

	schedulerMu sync.Mutex
	scheduler   *Scheduler // the close scheduler, once one is built (scheduler.go)
}

func (s *Service) setScheduler(sch *Scheduler) {
	s.schedulerMu.Lock()
	defer s.schedulerMu.Unlock()
	s.scheduler = sch
}

func NewService(ctx context.Context, cfg Config, store *Store, keyWallet KeyWallet, chain chaintracker.ChainTracker, proofs ProofSource) (*Service, error) {
	if !cfg.Enabled {
		return nil, fmt.Errorf("channels are disabled")
	}
	if store == nil || keyWallet == nil || chain == nil || proofs == nil {
		return nil, fmt.Errorf("channel service dependencies are unavailable")
	}
	cfg = cfg.withAdmissionDefaults()
	if cfg.CloseMarginBlocks == 0 || cfg.CloseMarginBlocks > (^(uint32(0))-6)/2 || cfg.DefaultLockBlocks < cfg.MinLockBlocks() || cfg.DefaultLockBlocks > cfg.MaxLockBlocks || cfg.MaxLockBlocks == 0 || cfg.MinFeeSatoshis >= MaxSatoshis || cfg.MinOutputSatoshis < 1 || cfg.MinOutputSatoshis >= MaxSatoshis || cfg.MinFeeSatoshis > MaxSatoshis-cfg.MinOutputSatoshis ||
		cfg.MaxPendingPerPayer < 1 || cfg.MaxPendingPerPayer > cfg.MaxPending || cfg.MaxPending < 1 || cfg.MaxPending > cfg.MaxChannels || cfg.OpenExpirySeconds < 1 || cfg.MaxBEEFBytes < 1 || cfg.StaleTipMinutes < 1 || cfg.TerminalKeepBlocks < 1 {
		return nil, fmt.Errorf("invalid channel settings")
	}
	identity, err := keyWallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, Originator)
	if err != nil || identity == nil || identity.PublicKey == nil {
		return nil, fmt.Errorf("read node identity key: %w", err)
	}
	if err := validateRestartWallet(ctx, store, keyWallet); err != nil {
		return nil, err
	}
	if _, err := markRestartProofs(ctx, store, chain); err != nil {
		return nil, err
	}
	return &Service{
		config: cfg, store: store, wallet: keyWallet, chain: chain, proofs: proofs,
		identityKey: identity.PublicKey.ToDERHex(), now: time.Now, lookupDeadline: defaultLookupDeadline, fetchSlots: make(chan struct{}, maxFetchesInFlight),
	}, nil
}

func (s *Service) Terms() Terms {
	return Terms{
		NodeIdentityKey: s.identityKey, MinDeposit: s.config.MinFeeSatoshis + s.config.MinOutputSatoshis,
		MinFee: s.config.MinFeeSatoshis, MinLock: s.config.MinLockBlocks(), MaxLock: s.config.MaxLockBlocks,
		CloseMarginBlocks: s.config.CloseMarginBlocks, MinConfirmations: 1,
	}
}

func (s *Service) Open(ctx context.Context, request OpenRequest) (*OpenResponse, error) {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	if err := validateOpenShape(request); err != nil {
		return nil, coded(CodeMalformed, err)
	}
	if err := s.pruneExpired(ctx); err != nil {
		return nil, err
	}
	lock := s.channelLock(request.ChannelID)
	lock.Lock()
	defer lock.Unlock()
	if _, exists := s.store.admissionEntry(request.ChannelID); exists {
		return nil, coded(CodeExists, errors.New("channel already exists"))
	}
	if err := s.checkOpenAdmission(request.PayerIdentityKey); err != nil {
		return nil, err
	}
	tip, err := s.chain.CurrentHeight(ctx)
	if err != nil {
		return nil, fmt.Errorf("read header tip: %w", err)
	}
	minLock := uint64(tip) + uint64(s.config.MinLockBlocks())
	maxLock := uint64(tip) + uint64(s.config.MaxLockBlocks)
	if request.DepositValue < s.Terms().MinDeposit || request.DepositValue > MaxSatoshis || request.Fee < s.config.MinFeeSatoshis || request.Fee >= request.DepositValue ||
		uint64(request.RefundLockTime) < minLock || uint64(request.RefundLockTime) > maxLock || request.RefundLockTime >= 500_000_000 {
		return nil, coded(CodeTermsViolation, errors.New("open is outside advertised terms"))
	}
	payerKey, nodeKey, err := DeriveKeys(ctx, s.wallet, request.ChannelID, request.PayerIdentityKey)
	if err != nil {
		return nil, coded(CodeMalformed, err)
	}
	record := &Record{
		ChannelID: request.ChannelID, PayerIdentityKey: request.PayerIdentityKey,
		PayerKey: payerKey.ToDERHex(), NodeKey: nodeKey.ToDERHex(),
		DepositTxID: request.DepositTxID, DepositVout: request.DepositVout, DepositValue: request.DepositValue,
		RefundLockTime: request.RefundLockTime, Fee: request.Fee, State: StateOpened,
		CloseDueHeight: request.RefundLockTime - s.config.CloseMarginBlocks, OpenedAt: s.now().Unix(),
	}
	refund, err := refundFor(record)
	if err != nil {
		return nil, coded(CodeTermsViolation, err)
	}
	digest, err := SignatureHashFor(refund)
	if err != nil {
		return nil, err
	}
	signature, err := s.signNodeDigest(ctx, request.ChannelID, request.PayerIdentityKey, digest)
	if err != nil {
		return nil, err
	}
	if err := verifyTransactionSignature(signature, digest, nodeKey); err != nil {
		return nil, fmt.Errorf("wallet returned an invalid refund signature: %w", err)
	}
	record.RefundSignature = hex.EncodeToString(signature)
	if err := s.store.Insert(record); err != nil {
		return nil, err
	}
	return &OpenResponse{ChannelID: request.ChannelID, RefundSig: record.RefundSignature}, nil
}

func (s *Service) Fund(ctx context.Context, channelID, payerIdentity string, depositBEEF []byte) (*FundResponse, error) {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	if err := s.checkBEEFSize(depositBEEF); err != nil {
		return nil, err
	}
	if err := s.pruneExpired(ctx); err != nil {
		return nil, err
	}
	lock := s.channelLock(channelID)
	lock.Lock()
	defer lock.Unlock()
	record, ok := s.store.Get(channelID)
	if !ok || record.PayerIdentityKey != payerIdentity {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	// A write-uncertain record answers nothing, not even an identical resend (CH2 nit):
	// its file may already hold a later state than memory.
	if s.store.IsUnavailable(channelID) {
		return nil, coded(CodeUnavailable, errors.New("channel durability is uncertain until restart"))
	}
	if record.State == StateAwaitingConfirmation && bytes.Equal(record.DepositBEEF, depositBEEF) {
		return &FundResponse{ChannelID: channelID, State: record.State}, nil
	}
	if record.State != StateOpened {
		return nil, coded(CodeTermsViolation, errors.New("channel is not open"))
	}
	tx, err := parseAtomicBEEF(ctx, depositBEEF, s.chain)
	if err != nil {
		return nil, coded(CodeMalformed, err)
	}
	if tx.TxID().String() != record.DepositTxID {
		return nil, coded(CodeTermsViolation, errors.New("deposit txid differs from open"))
	}
	if err := validateDeposit(tx, record, true); err != nil {
		return nil, coded(CodeTermsViolation, err)
	}
	updated, err := s.store.Update(channelID, func(next *Record) error {
		if next.State != StateOpened {
			return coded(CodeTermsViolation, errors.New("channel is no longer open"))
		}
		next.DepositBEEF = append([]byte(nil), depositBEEF...)
		next.State = StateAwaitingConfirmation
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &FundResponse{ChannelID: channelID, State: updated.State}, nil
}

func (s *Service) signNodeDigest(ctx context.Context, channelID, payerIdentity string, digest []byte) ([]byte, error) {
	payer, err := ec.PublicKeyFromString(payerIdentity)
	if err != nil {
		return nil, err
	}
	result, err := s.wallet.CreateSignature(ctx, wallet.CreateSignatureArgs{
		EncryptionArgs:     keyArgs(channelID, payer, true),
		HashToDirectlySign: digest,
	}, Originator)
	if err != nil || result == nil || result.Signature == nil {
		return nil, fmt.Errorf("sign refund: %w", err)
	}
	der, err := result.Signature.ToDER()
	if err != nil {
		return nil, fmt.Errorf("encode refund signature: %w", err)
	}
	return append(der, byte(SignatureHash)), nil
}

func validateOpenShape(request OpenRequest) error {
	if len(request.ChannelID) != 64 || request.ChannelID != lowerHex(request.ChannelID) ||
		len(request.DepositTxID) != 64 || request.DepositTxID != lowerHex(request.DepositTxID) {
		return fmt.Errorf("channelId and depositTxid must be 64 lowercase hex characters")
	}
	if _, err := parsePublicKey(request.PayerIdentityKey); err != nil {
		return err
	}
	return nil
}

func refundFor(record *Record) (*transaction.Transaction, error) {
	payer, err := hex.DecodeString(record.PayerKey)
	if err != nil {
		return nil, err
	}
	node, err := hex.DecodeString(record.NodeKey)
	if err != nil {
		return nil, err
	}
	channelScript, err := ChannelScript(payer, node)
	if err != nil {
		return nil, err
	}
	payerScript, err := P2PKHScript(payer)
	if err != nil {
		return nil, err
	}
	return BuildRefund(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, record.RefundLockTime, channelScript, payerScript)
}
