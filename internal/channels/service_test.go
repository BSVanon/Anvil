package channels

import (
	"context"
	"encoding/hex"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkspv "github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type testChain struct {
	height uint32
	reject bool
	roots  map[uint32]chainhash.Hash
}

func (c *testChain) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	want, ok := c.roots[height]
	return !c.reject && ok && root != nil && want == *root, nil
}
func (c *testChain) CurrentHeight(context.Context) (uint32, error) { return c.height, nil }

type testProofs struct {
	status      *internals.TxStatusResult
	beef        []byte
	statusCalls atomic.Int64 // every TxStatus call (CH2-C2: none on a paid request)
}

func (p *testProofs) FetchBEEF(string) ([]byte, string, error) { return p.beef, "test", nil }
func (p *testProofs) TxStatus(string) (*internals.TxStatusResult, error) {
	p.statusCalls.Add(1)
	return p.status, nil
}

type channelFixture struct {
	t           *testing.T
	ctx         context.Context
	service     *Service
	store       *Store
	chain       *testChain
	proofs      *testProofs
	nodeWallet  *wallet.ProtoWallet
	payerWallet *wallet.ProtoWallet
	nodeID      *ec.PublicKey
	channelID   string
	record      *Record
	deposit     *transaction.Transaction
	fundBEEF    []byte
	proofBEEF   []byte
}

func newChannelFixture(t *testing.T, version uint32) *channelFixture {
	return newChannelFixtureWithConfig(t, version, Config{Enabled: true, CloseMarginBlocks: 10, DefaultLockBlocks: 50, MaxLockBlocks: 100, MinFeeSatoshis: 10})
}

func newChannelFixtureWithConfig(t *testing.T, version uint32, config Config) *channelFixture {
	t.Helper()
	ctx := context.Background()
	nodeWallet := protoWallet(t, fixedKey(21))
	payerWallet := protoWallet(t, fixedKey(22))
	nodeID, _ := ec.PublicKeyFromString(identityHex(t, nodeWallet))
	payerID := identityHex(t, payerWallet)
	channelID := strings.Repeat("31", 32)
	payerKey, nodeKey, err := DeriveKeys(ctx, nodeWallet, channelID, payerID)
	if err != nil {
		t.Fatal(err)
	}
	channelScript, _ := ChannelScript(payerKey.Compressed(), nodeKey.Compressed())
	funder := fixedKey(23)
	fundingScript, _ := P2PKHScript(funder.PubKey().Compressed())
	funding := transaction.NewTransaction()
	funding.Version = 1
	funding.AddOutput(&transaction.TransactionOutput{Satoshis: 20_000, LockingScript: fundingScript})
	setProof(funding, 50)
	flag := sighash.AllForkID
	template, err := p2pkh.Unlock(funder, &flag)
	if err != nil {
		t.Fatal(err)
	}
	deposit := transaction.NewTransaction()
	deposit.Version = version
	deposit.AddInputFromTx(funding, 0, template)
	deposit.AddOutput(&transaction.TransactionOutput{Satoshis: 10_000, LockingScript: channelScript})
	if err := deposit.Sign(); err != nil {
		t.Fatal(err)
	}
	fundBEEF, err := deposit.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	setProof(deposit, 90)
	proofBEEF, err := deposit.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	deposit.MerklePath = nil
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fundingRoot, depositRoot := funding.TxID(), deposit.TxID()
	chain := &testChain{height: 100, roots: map[uint32]chainhash.Hash{50: *fundingRoot, 90: *depositRoot}}
	proofs := &testProofs{status: &internals.TxStatusResult{Found: true}, beef: proofBEEF}
	service, err := NewService(ctx, config, store, nodeWallet, chain, proofs)
	if err != nil {
		t.Fatal(err)
	}
	request := OpenRequest{ChannelID: channelID, PayerIdentityKey: payerID, DepositTxID: deposit.TxID().String(), DepositValue: 10_000, RefundLockTime: 150, Fee: 100}
	response, err := service.Open(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(channelID)
	if response.RefundSig != record.RefundSignature {
		t.Fatal("open answered before the refund signature was stored")
	}
	return &channelFixture{t: t, ctx: ctx, service: service, store: store, chain: chain, proofs: proofs, nodeWallet: nodeWallet, payerWallet: payerWallet, nodeID: nodeID, channelID: channelID, record: record, deposit: deposit, fundBEEF: fundBEEF, proofBEEF: proofBEEF}
}

func setProof(tx *transaction.Transaction, height uint32) {
	yes := true
	id := tx.TxID()
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{{Offset: 0, Hash: id, Txid: &yes}}})
}

func (f *channelFixture) fund() {
	f.t.Helper()
	response, err := f.service.Fund(f.ctx, f.channelID, f.record.PayerIdentityKey, f.fundBEEF)
	if err != nil {
		f.t.Fatal(err)
	}
	if response.State != StateAwaitingConfirmation {
		f.t.Fatalf("fund state = %s", response.State)
	}
}

func (f *channelFixture) signature(amount uint64) string {
	f.t.Helper()
	record, _ := f.store.Get(f.channelID)
	payer, _ := hex.DecodeString(record.PayerKey)
	node, _ := hex.DecodeString(record.NodeKey)
	channelScript, _ := ChannelScript(payer, node)
	payerScript, _ := P2PKHScript(payer)
	nodeScript, _ := P2PKHScript(node)
	split, err := BuildSplit(record.DepositTxID, record.DepositVout, record.DepositValue, record.Fee, amount, channelScript, payerScript, nodeScript)
	if err != nil {
		f.t.Fatal(err)
	}
	digest, _ := SignatureHashFor(split)
	result, err := f.payerWallet.CreateSignature(f.ctx, wallet.CreateSignatureArgs{EncryptionArgs: keyArgs(f.channelID, f.nodeID, true), HashToDirectlySign: digest}, Originator)
	if err != nil {
		f.t.Fatal(err)
	}
	der, _ := result.Signature.ToDER()
	return hex.EncodeToString(append(der, byte(SignatureHash)))
}

func TestOpenRefundSignatureVerifiesAndRefundIsTimeLocked(t *testing.T) {
	f := newChannelFixture(t, 1)
	refund, err := refundFor(f.record)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := SignatureHashFor(refund)
	nodeKey, _ := parsePublicKey(f.record.NodeKey)
	nodeSig, _ := hex.DecodeString(f.record.RefundSignature)
	if err := verifyTransactionSignature(nodeSig, digest, nodeKey); err != nil {
		t.Fatalf("refund signature does not verify: %v", err)
	}
	result, err := f.payerWallet.CreateSignature(f.ctx, wallet.CreateSignatureArgs{EncryptionArgs: keyArgs(f.channelID, f.nodeID, true), HashToDirectlySign: digest}, Originator)
	if err != nil {
		t.Fatal(err)
	}
	payerDER, _ := result.Signature.ToDER()
	unlock, err := ChannelUnlockingScript(append(payerDER, byte(SignatureHash)), nodeSig)
	if err != nil {
		t.Fatal(err)
	}
	refund.Inputs[0].UnlockingScript = unlock
	if refund.Size() > 232 {
		t.Fatalf("refund size = %d, want at most 232", refund.Size())
	}
	f.chain.height = f.record.RefundLockTime - 2
	if valid, _ := sdkspv.Verify(f.ctx, refund, f.chain, nil); valid {
		t.Fatal("refund verified before nLockTime")
	}
	f.chain.height = f.record.RefundLockTime
	if valid, err := sdkspv.Verify(f.ctx, refund, f.chain, nil); err != nil || !valid {
		t.Fatalf("refund did not verify after nLockTime: valid=%v err=%v", valid, err)
	}
}

func TestFundRefusesVersionTwoDeposit(t *testing.T) {
	f := newChannelFixture(t, 2)
	if _, err := f.service.Fund(f.ctx, f.channelID, f.record.PayerIdentityKey, f.fundBEEF); ErrorCode(err) != CodeTermsViolation {
		t.Fatalf("version-2 deposit: %v", err)
	}
	record, _ := f.store.Get(f.channelID)
	if record.State != StateOpened || len(record.DepositBEEF) != 0 {
		t.Fatal("refused deposit changed durable state")
	}
}

func TestUnconfirmedDepositHasNoCreditThenMerkleProofActivates(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 1, Amount: 100, Signature: f.signature(100)}); ErrorCode(err) != CodeNotCredited {
		t.Fatalf("unconfirmed update: %v", err)
	}
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	record, err := f.service.Credit(f.ctx, f.channelID)
	if err != nil {
		t.Fatal(err)
	}
	if record.State != StateActive || len(record.ConfirmationBEEF) == 0 {
		t.Fatalf("confirmed channel = %+v", record)
	}
}

func TestUpdatesRequireIncreasingAmountAndCounterWithoutReplay(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 1, Amount: 100, Signature: f.signature(100)}); err != nil {
		t.Fatal(err)
	}
	for name, update := range map[string]Update{
		"lower amount":  {ChannelID: f.channelID, Sequence: 2, Amount: 99, Signature: f.signature(99)},
		"equal amount":  {ChannelID: f.channelID, Sequence: 2, Amount: 100, Signature: f.signature(100)},
		"lower counter": {ChannelID: f.channelID, Sequence: 1, Amount: 200, Signature: f.signature(200)},
		"identical":     {ChannelID: f.channelID, Sequence: 1, Amount: 100, Signature: f.signature(100)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := f.service.AcceptUpdate(f.ctx, update); ErrorCode(err) != CodeStale {
				t.Fatalf("got %v", err)
			}
		})
	}
	record, _ := f.store.Get(f.channelID)
	if record.LastSequence != 1 || record.LastAmount != 100 {
		t.Fatalf("stale resend changed credit: %+v", record)
	}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 9_901, Signature: f.signature(9_900)}); ErrorCode(err) != CodeExceedsDeposit {
		t.Fatalf("excess update: %v", err)
	}
}

func TestUpdatesRefuseBadSighashAndHighS(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	canonical, _ := hex.DecodeString(f.signature(100))
	wrong := append([]byte(nil), canonical...)
	wrong[len(wrong)-1] = 0x01
	sig, _ := ec.FromDER(canonical[:len(canonical)-1])
	high := &ec.Signature{R: new(big.Int).Set(sig.R), S: new(big.Int).Sub(ec.S256().N, sig.S)}
	highDER, _ := high.ToDER()
	for name, signature := range map[string]string{
		"wrong sighash": hex.EncodeToString(wrong),
		"high S":        hex.EncodeToString(append(highDER, byte(SignatureHash))),
		"bad signature": strings.Repeat("00", 10),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 1, Amount: 100, Signature: signature})
			if ErrorCode(err) != CodeBadSignature {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestStatusIsPayerOnlyAndUnknownIsIndistinguishable(t *testing.T) {
	f := newChannelFixture(t, 1)
	if _, err := f.service.StatusFor(f.ctx, f.channelID, f.record.PayerIdentityKey); err != nil {
		t.Fatal(err)
	}
	for _, query := range [][2]string{{f.channelID, fixedKey(99).PubKey().ToDERHex()}, {strings.Repeat("ff", 32), f.record.PayerIdentityKey}} {
		if _, err := f.service.StatusFor(f.ctx, query[0], query[1]); ErrorCode(err) != CodeUnknownChannel {
			t.Fatalf("private status leak: %v", err)
		}
	}
}

func TestReorgStopsCreditAndFurtherUpdates(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 1, Amount: 100, Signature: f.signature(100)}); err != nil {
		t.Fatal(err)
	}
	delete(f.chain.roots, 90) // the reorg drops the deposit's block from the node's headers; the status source agrees
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: false}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)}); ErrorCode(err) != CodeNotCredited {
		t.Fatalf("update after reorg: %v", err)
	}
	record, _ := f.store.Get(f.channelID)
	// The proof is kept through the deactivation (CH2-P5, CH2-C1): it
	// re-credits the channel locally once the headers hold it again.
	if record.State != StateAwaitingConfirmation || len(record.ConfirmationBEEF) == 0 || record.LastAmount != 100 {
		t.Fatalf("reorg state = %s proof=%d amount=%d", record.State, len(record.ConfirmationBEEF), record.LastAmount)
	}
	status, err := f.service.StatusFor(f.ctx, f.channelID, record.PayerIdentityKey)
	if err != nil || status.CreditedDeposit != 0 {
		t.Fatalf("reorg status = %+v, %v", status, err)
	}
}

func TestSameOutpointsRequiresEveryInput(t *testing.T) {
	a := transaction.NewTransaction()
	b := transaction.NewTransaction()
	a.Inputs = []*transaction.TransactionInput{nil}
	b.Inputs = []*transaction.TransactionInput{nil}
	if sameOutpoints(a, b) {
		t.Fatal("nil outpoints compared equal")
	}
}

func TestOpenEnforcesAdvertisedFeeAndLockRange(t *testing.T) {
	f := newChannelFixture(t, 1)
	base := OpenRequest{
		PayerIdentityKey: f.record.PayerIdentityKey, DepositTxID: strings.Repeat("51", 32),
		DepositValue: 1000, RefundLockTime: 150, Fee: 10,
	}
	tests := []struct {
		name string
		id   byte
		edit func(*OpenRequest)
	}{
		{"fee below minimum", 0x52, func(r *OpenRequest) { r.Fee = 9 }},
		{"fee consumes deposit", 0x53, func(r *OpenRequest) { r.Fee = r.DepositValue }},
		{"lock below minimum", 0x54, func(r *OpenRequest) { r.RefundLockTime = 125 }},
		{"lock above maximum", 0x55, func(r *OpenRequest) { r.RefundLockTime = 201 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := base
			request.ChannelID = strings.Repeat(hex.EncodeToString([]byte{test.id}), 32)
			test.edit(&request)
			if _, err := f.service.Open(f.ctx, request); ErrorCode(err) != CodeTermsViolation {
				t.Fatalf("got %v", err)
			}
			if _, exists := f.store.Get(request.ChannelID); exists {
				t.Fatal("refused open was stored")
			}
		})
	}
	if _, err := f.service.Open(f.ctx, OpenRequest{
		ChannelID: f.channelID, PayerIdentityKey: f.record.PayerIdentityKey, DepositTxID: f.record.DepositTxID,
		DepositValue: f.record.DepositValue, RefundLockTime: f.record.RefundLockTime, Fee: f.record.Fee,
	}); ErrorCode(err) != CodeExists {
		t.Fatalf("duplicate open: %v", err)
	}
}
