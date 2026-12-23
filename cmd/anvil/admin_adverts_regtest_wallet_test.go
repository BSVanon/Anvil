package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

func openAdvertRegtestWallet(t *testing.T, f *advertAdminFixture, rpc advertRegtestRPC) (*anvilwallet.NodeWallet, *headers.Store, *txrelay.Broadcaster, *advertARC, *transaction.Transaction) {
	t.Helper()
	root := f.ops.DataDir
	chain, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	proofs, err := spv.NewProofStore(filepath.Join(root, "proofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proofs.Close() })

	sender, pub := wallet.AnyoneKey()
	prefix, suffix := []byte("advert wallet"), []byte("regtest only")
	lock, err := brc29.LockForCounterparty(sender, brc29.KeyID{
		DerivationPrefix: base64.StdEncoding.EncodeToString(prefix),
		DerivationSuffix: base64.StdEncoding.EncodeToString(suffix),
	}, f.key.PubKey())
	if err != nil {
		t.Fatal(err)
	}
	addr, err := script.NewAddressFromPublicKeyHash((*lock)[3:23], false)
	if err != nil {
		t.Fatal(err)
	}
	block := rpc.mine(t, 1, addr.AddressString)[0]
	rpc.mine(t, 100, regtestAdvertMiner(t))
	rpc.seedHeaders(t, chain)
	fund := rpc.coinbase(t, block)
	beef, err := fund.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proofs.StoreBEEF(beef); err != nil {
		t.Fatal(err)
	}

	posts := &advertARC{}
	arc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err != nil {
			t.Errorf("decode configured endpoint payload: %v", err)
			w.WriteHeader(400)
			return
		}
		id, err := rpc.call(r.Context(), "sendrawtransaction", tx.Hex())
		if err != nil || id != tx.TxID().String() {
			t.Errorf("node did not accept withdrawal: %v, %s", err, id)
			w.WriteHeader(502)
			return
		}
		posts.mu.Lock()
		posts.posts = append(posts.posts, id)
		posts.mu.Unlock()
		_ = json.NewEncoder(w).Encode(txrelay.ARCResponse{TxID: id, Status: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(arc.Close)
	client := txrelay.NewARCClient(arc.URL, "")
	logger := newFederationTestLogger()
	walk := txrelay.NewBroadcaster(txrelay.NewMempool(), client, logger)
	dir := filepath.Join(root, "wallet")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	nw, err := anvilwallet.New(f.key.Wif(), dir, chain, proofs, walk, client, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	result, err := nw.Wallet().InternalizeAction(t.Context(), wallet.InternalizeActionArgs{
		Tx: beef, Description: "Receive mature local funding",
		Outputs: []wallet.InternalizeOutput{{
			OutputIndex: 0, Protocol: wallet.InternalizeProtocolWalletPayment,
			PaymentRemittance: &wallet.Payment{DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: pub},
		}},
	}, "")
	if err != nil || result == nil || !result.Accepted {
		t.Fatalf("fund toolbox wallet: %+v %v", result, err)
	}
	return nw, chain, walk, posts, fund
}

func regtestAdvertMiner(t *testing.T) string {
	t.Helper()
	address, err := script.NewAddressFromPublicKeyHash(make([]byte, 20), false)
	if err != nil {
		t.Fatal(err)
	}
	return address.AddressString
}

func (r advertRegtestRPC) mine(t *testing.T, n int, address string) []string {
	t.Helper()
	var blocks []string
	if err := json.Unmarshal([]byte(r.must(t, "generatetoaddress", strconv.Itoa(n), address)), &blocks); err != nil || len(blocks) != n {
		t.Fatalf("mine %d blocks: %v", n, err)
	}
	return blocks
}

type advertRegtestBlock struct {
	Height     uint32
	MerkleRoot string
	Tx         []string
}

func (r advertRegtestRPC) block(ctx context.Context, hash string) (advertRegtestBlock, error) {
	var block advertRegtestBlock
	text, err := r.call(ctx, "getblock", hash, "1")
	if err == nil {
		err = json.Unmarshal([]byte(text), &block)
	}
	return block, err
}

func (r advertRegtestRPC) seedHeaders(t *testing.T, store *headers.Store) {
	t.Helper()
	tip, err := r.CurrentHeight(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	prev, err := store.HashAtHeight(store.Tip())
	if err != nil {
		t.Fatal(err)
	}
	var batch []*wire.BlockHeader
	for height := store.Tip() + 1; height <= tip; height++ {
		block, err := r.block(t.Context(), r.must(t, "getblockhash", strconv.FormatUint(uint64(height), 10)))
		if err != nil || block.Height != height {
			t.Fatalf("read regtest block height %d: %+v %v", height, block, err)
		}
		root, err := p2pchainhash.NewHashFromStr(block.MerkleRoot)
		if err != nil {
			t.Fatal(err)
		}
		// The wallet's test store uses its own genesis. Store each actual
		// regtest Merkle root at its original height using test linkage.
		header := wire.NewBlockHeader(1, prev, root, 0x1d00ffff, height)
		batch = append(batch, header)
		hash := header.BlockHash()
		prev = &hash
	}
	if err := store.AddHeaders(store.Tip()+1, batch); err != nil {
		t.Fatal(err)
	}
}

func (r advertRegtestRPC) coinbase(t *testing.T, hash string) *transaction.Transaction {
	t.Helper()
	block, err := r.block(t.Context(), hash)
	if err != nil || len(block.Tx) != 1 {
		t.Fatalf("coinbase block: %+v %v", block, err)
	}
	beef, _, err := r.FetchBEEFQuiet(t.Context(), block.Tx[0])
	if err != nil || len(beef) == 0 {
		t.Fatalf("coinbase proof unavailable: %v", err)
	}
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func (r advertRegtestRPC) FetchBEEFQuiet(ctx context.Context, id string) ([]byte, string, error) {
	row, err := r.call(ctx, "getrawtransaction", id, "1")
	if err != nil {
		return nil, "", err
	}
	var info struct{ Hex, BlockHash string }
	if err := json.Unmarshal([]byte(row), &info); err != nil || info.BlockHash == "" {
		return nil, "", err
	}
	block, err := r.block(ctx, info.BlockHash)
	if err != nil {
		return nil, "", err
	}
	if len(block.Tx) == 0 || len(block.Tx) > 2 {
		return nil, "", fmt.Errorf("unexpected regtest block transaction count %d", len(block.Tx))
	}
	leaves := make([]*transaction.PathElement, 0, len(block.Tx))
	for i, entry := range block.Tx {
		hash, err := chainhash.NewHashFromHex(entry)
		if err != nil {
			return nil, "", err
		}
		leaf := &transaction.PathElement{Offset: uint64(i), Hash: hash}
		if entry == id {
			leaf.Txid = new(true)
		}
		leaves = append(leaves, leaf)
	}
	tx, err := transaction.NewTransactionFromHex(info.Hex)
	if err != nil {
		return nil, "", err
	}
	tx.MerklePath = transaction.NewMerklePath(block.Height, [][]*transaction.PathElement{leaves})
	raw, err := tx.AtomicBEEF(false)
	return raw, "regtest", err
}

type advertMintFunding struct {
	wallet.Interface
	key *ec.PrivateKey
	tx  *transaction.Transaction
}

func (m advertMintFunding) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(m.tx, 0, nil)
	for _, out := range args.Outputs {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: out.Satoshis, LockingScript: script.NewFromBytes(out.LockingScript)})
	}
	tx.AddOutput(&transaction.TransactionOutput{
		Satoshis:      m.tx.Outputs[0].Satoshis - tx.TotalOutputSatoshis() - 2_000,
		LockingScript: m.tx.Outputs[0].LockingScript,
	})
	unlock, err := p2pkh.Unlock(m.key, nil)
	if err != nil {
		return nil, err
	}
	sig, err := unlock.Sign(tx, 0)
	if err != nil {
		return nil, err
	}
	tx.Inputs[0].UnlockingScript = sig
	beef, err := tx.AtomicBEEF(false)
	return &wallet.CreateActionResult{Tx: beef}, err
}

func (r advertRegtestRPC) mintAdverts(t *testing.T, f *advertAdminFixture) (transaction.Outpoint, transaction.Outpoint) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(key.PubKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	block := r.mine(t, 1, address.AddressString)[0]
	r.mine(t, 100, regtestAdvertMiner(t))
	funding := r.coinbase(t, block)
	chain := f.eng.ChainTracker.(*headers.Store)
	mint := federation.NewAdvertiser(advertMintFunding{Interface: f.adv.Wallet, key: key, tx: funding}, f.adv.HostingURL,
		f.seed.ship, f.seed.slap, f.seed.store)
	tagged, err := mint.CreateAdvertisements([]*advertiser.AdvertisementData{
		{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_regtest"},
		{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_regtest"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	r.must(t, "sendrawtransaction", tx.Hex())
	r.mine(t, 1, regtestAdvertMiner(t))
	r.seedHeaders(t, chain)
	tagged.Beef, _, err = r.FetchBEEFQuiet(t.Context(), tx.TxID().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := advertRevocationSubmitter(f.eng)(t.Context(), tagged); err != nil {
		t.Fatal(err)
	}
	ship := transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	slap := transaction.Outpoint{Txid: *tx.TxID(), Index: 1}
	f.lookup(t, "ls_ship", `{"topics":["tm_regtest"]}`, ship)
	f.lookup(t, "ls_slap", `{"service":"ls_regtest"}`, slap)
	return ship, slap
}
