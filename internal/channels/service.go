package channels

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/spv"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type ProofSource interface {
	FetchBEEF(string) ([]byte, string, error)
	TxStatus(string) (*spv.TxStatusResult, error)
}

type ContextualProofSource interface {
	TxStatusContext(context.Context, string) (*spv.TxStatusResult, error)
}

type Service struct {
	config      Config
	store       *Store
	wallet      KeyWallet
	chain       chaintracker.ChainTracker
	proofs      ProofSource
	identityKey string
}

func NewService(ctx context.Context, cfg Config, store *Store, keyWallet KeyWallet, chain chaintracker.ChainTracker, proofs ProofSource) (*Service, error) {
	if !cfg.Enabled {
		return nil, fmt.Errorf("channels are disabled")
	}
	if store == nil || keyWallet == nil || chain == nil || proofs == nil {
		return nil, fmt.Errorf("channel service dependencies are unavailable")
	}
	if cfg.CloseMarginBlocks == 0 || cfg.CloseMarginBlocks > (^(uint32(0))-6)/2 || cfg.DefaultLockBlocks < cfg.MinLockBlocks() || cfg.DefaultLockBlocks > cfg.MaxLockBlocks || cfg.MaxLockBlocks == 0 || cfg.MinFeeSatoshis >= MaxSatoshis {
		return nil, fmt.Errorf("invalid channel settings")
	}
	identity, err := keyWallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, Originator)
	if err != nil || identity == nil || identity.PublicKey == nil {
		return nil, fmt.Errorf("read node identity key: %w", err)
	}
	return &Service{config: cfg, store: store, wallet: keyWallet, chain: chain, proofs: proofs, identityKey: identity.PublicKey.ToDERHex()}, nil
}

func (s *Service) Terms() Terms {
	return Terms{
		NodeIdentityKey: s.identityKey, MinDeposit: s.config.MinFeeSatoshis + 1,
		MinFee: s.config.MinFeeSatoshis, MinLock: s.config.MinLockBlocks(), MaxLock: s.config.MaxLockBlocks,
		CloseMarginBlocks: s.config.CloseMarginBlocks, MinConfirmations: 1,
	}
}

func (s *Service) Open(ctx context.Context, request OpenRequest) (*OpenResponse, error) {
	if err := validateOpenShape(request); err != nil {
		return nil, coded(CodeMalformed, err)
	}
	if _, exists := s.store.Get(request.ChannelID); exists {
		return nil, coded(CodeExists, errors.New("channel already exists"))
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
		CloseDueHeight: request.RefundLockTime - s.config.CloseMarginBlocks,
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

func (s *Service) Fund(ctx context.Context, channelID string, depositBEEF []byte) (*FundResponse, error) {
	record, ok := s.store.Get(channelID)
	if !ok {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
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

func (s *Service) Credit(ctx context.Context, channelID string) (*Record, error) {
	record, ok := s.store.Get(channelID)
	if !ok {
		return nil, coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	if len(record.DepositBEEF) == 0 || record.State == StateOpened {
		return record, coded(CodeNotCredited, errors.New("deposit has not been funded"))
	}
	if record.State == StateClosing || record.State == StateClosed || record.State == StateRefunded {
		return record, coded(CodeClosed, errors.New("channel is closed"))
	}
	status, err := s.txStatus(ctx, record.DepositTxID)
	if err != nil || status == nil || !status.Found || !status.Mined {
		s.deactivate(channelID, record)
		return record, coded(CodeNotCredited, errors.New("deposit is not confirmed"))
	}
	tip, err := s.chain.CurrentHeight(ctx)
	if err != nil || tip < status.BlockHeight || tip-status.BlockHeight+1 < 1 {
		s.deactivate(channelID, record)
		return record, coded(CodeNotCredited, errors.New("deposit lacks confirmations on the node header chain"))
	}
	proofBEEF, _, err := s.proofs.FetchBEEF(record.DepositTxID)
	if err != nil {
		s.deactivate(channelID, record)
		return record, coded(CodeNotCredited, errors.New("deposit proof is unavailable"))
	}
	tx, err := parseAtomicBEEF(ctx, proofBEEF, s.chain)
	if err != nil || tx.TxID().String() != record.DepositTxID {
		s.deactivate(channelID, record)
		return record, coded(CodeNotCredited, errors.New("deposit proof does not verify"))
	}
	if err := validateDeposit(tx, record, false); err != nil {
		s.deactivate(channelID, record)
		return record, coded(CodeNotCredited, err)
	}
	if depth, err := confirmedDepth(ctx, tx, s.chain); err != nil || depth < 1 {
		s.deactivate(channelID, record)
		return record, coded(CodeNotCredited, errors.New("deposit proof is not confirmed"))
	}
	return s.store.Update(channelID, func(next *Record) error {
		next.State = StateActive
		next.ConfirmationBEEF = append([]byte(nil), proofBEEF...)
		return nil
	})
}

func (s *Service) deactivate(channelID string, record *Record) {
	if record == nil || record.State != StateActive {
		return
	}
	_, _ = s.store.Update(channelID, func(next *Record) error {
		if next.State == StateActive {
			next.State = StateAwaitingConfirmation
			next.ConfirmationBEEF = nil
		}
		return nil
	})
}

func (s *Service) txStatus(ctx context.Context, txid string) (*spv.TxStatusResult, error) {
	if contextual, ok := s.proofs.(ContextualProofSource); ok {
		return contextual.TxStatusContext(ctx, txid)
	}
	return s.proofs.TxStatus(txid)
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
