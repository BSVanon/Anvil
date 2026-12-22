package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type noSendRegtestRPC struct {
	cli  string
	args []string
}

func (r noSendRegtestRPC) call(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, r.cli, append(append([]string(nil), r.args...), args...)...)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("regtest %s: %w: %s", args[0], err, raw)
	}
	return strings.TrimSpace(string(raw)), nil
}

func (r noSendRegtestRPC) require(t *testing.T, args ...string) string {
	t.Helper()
	result, err := r.call(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func startNoSendRegtest(t *testing.T, bin string) noSendRegtestRPC {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	args := []string{
		"-regtest", "-datadir=" + dir, fmt.Sprintf("-rpcport=%d", port),
		"-rpcuser=regtest", "-rpcpassword=" + rand.Text(),
	}
	r := noSendRegtestRPC{cli: filepath.Join(bin, "bitcoin-cli"), args: args}
	cmd := exec.Command(filepath.Join(bin, "bitcoind"), append(append([]string(nil), args...),
		"-server", "-rpcbind=127.0.0.1", "-listen=0", "-connect=0", "-dnsseed=0",
		"-discover=0", "-disablewallet", "-txindex=1", "-printtoconsole=1",
		"-excessiveblocksize=128000000", "-maxstackmemoryusageconsensus=100000000",
		"-minminingtxfee=0.00000100", "-minrelaytxfee=0.00000100")...)
	logFile, err := os.Create(filepath.Join(dir, "bitcoind.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := r.call(ctx, "stop"); err != nil {
			_ = cmd.Process.Kill()
		}
		if err := cmd.Wait(); err != nil && !t.Failed() {
			t.Errorf("regtest shutdown: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	info, err := r.call(ctx, "-rpcwait", "getblockchaininfo")
	if err != nil {
		log, _ := os.ReadFile(logFile.Name())
		if len(log) > 1600 {
			log = log[len(log)-1600:]
		}
		t.Fatalf("node startup: %v\n%s", err, log)
	}
	var chain struct{ Chain string }
	if err := json.Unmarshal([]byte(info), &chain); err != nil || chain.Chain != "regtest" {
		t.Fatalf("unexpected chain %q: %v", chain.Chain, err)
	}
	return r
}

type noSendRegtestBlock struct {
	Hash       string
	Height     uint32
	MerkleRoot string
	Tx         []string
}

func (r noSendRegtestRPC) mine(t *testing.T, count, address string) []string {
	t.Helper()
	var blocks []string
	if err := json.Unmarshal([]byte(r.require(t, "generatetoaddress", count, address)), &blocks); err != nil || len(blocks) == 0 {
		t.Fatalf("mine blocks: %v", err)
	}
	return blocks
}

func (r noSendRegtestRPC) proof(t *testing.T, blockHash, txid string) *wdk.MerklePathResult {
	t.Helper()
	var block noSendRegtestBlock
	err := json.Unmarshal([]byte(r.require(t, "getblock", blockHash, "1")), &block)
	if err != nil || len(block.Tx) < 1 || len(block.Tx) > 2 {
		t.Fatalf("expected a block with one or two transactions: %+v error=%v", block, err)
	}
	level := make([]*transaction.PathElement, 0, len(block.Tx))
	for i, hash := range block.Tx {
		id, err := chainhash.NewHashFromHex(hash)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &transaction.PathElement{Offset: uint64(i), Hash: id}
		if hash == txid {
			marked := true
			leaf.Txid = &marked
		}
		level = append(level, leaf)
	}
	path := transaction.NewMerklePath(block.Height, [][]*transaction.PathElement{level})
	root, err := path.ComputeRootHex(&txid)
	if err != nil || root != block.MerkleRoot {
		t.Fatalf("proof root=%s, node merkle root=%s, error=%v", root, block.MerkleRoot, err)
	}
	return &wdk.MerklePathResult{
		MerklePath: path,
		BlockHeader: &wdk.MerklePathBlockHeader{
			Height: block.Height, Hash: block.Hash, MerkleRoot: block.MerkleRoot,
		},
	}
}

func (f *noSendLifecycle) recordRegtestProof(t *testing.T, txid string, proof *wdk.MerklePathResult, tip uint32) {
	t.Helper()
	root, err := chainhash.NewHashFromHex(proof.BlockHeader.MerkleRoot)
	if err != nil {
		t.Fatal(err)
	}
	f.network.mu.Lock()
	defer f.network.mu.Unlock()
	f.network.tip = tip
	f.network.roots[proof.BlockHeader.Height] = *root
	f.network.proofs[txid] = proof
}

func requireNoSendRegtestBin(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("ANVIL_NOSEND_REGTEST_BIN")
	if os.Getenv("CODEX_NET") != "1" || bin == "" {
		t.Skip("requires CODEX_NET=1 and ANVIL_NOSEND_REGTEST_BIN pointing to local BSV node binaries")
	}
	return bin
}

func TestNoSendLifecycleRegtest(t *testing.T) {
	bin := requireNoSendRegtestBin(t)
	t.Run("sendWith", func(t *testing.T) { runNoSendRegtest(t, bin, false) })
	t.Run("internalize-mined", func(t *testing.T) { runNoSendRegtest(t, bin, true) })
}

func fundNoSendRegtest(t *testing.T, rpc noSendRegtestRPC, f *noSendLifecycle) string {
	t.Helper()
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	sender, pub := sdk.AnyoneKey()
	prefix, suffix := []byte("regtest source"), []byte("regtest coin")
	lock, err := brc29.LockForCounterparty(sender, brc29.KeyID{
		DerivationPrefix: base64.StdEncoding.EncodeToString(prefix),
		DerivationSuffix: base64.StdEncoding.EncodeToString(suffix),
	}, key.PubKey())
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKeyHash((*lock)[3:23], false)
	if err != nil {
		t.Fatal(err)
	}
	unowned, err := script.NewAddressFromPublicKeyHash(make([]byte, 20), false)
	if err != nil {
		t.Fatal(err)
	}
	fundingBlock := rpc.mine(t, "1", address.AddressString)[0]
	rpc.mine(t, "100", unowned.AddressString)
	var block noSendRegtestBlock
	if err := json.Unmarshal([]byte(rpc.require(t, "getblock", fundingBlock, "1")), &block); err != nil || len(block.Tx) != 1 {
		t.Fatalf("funding block=%+v error=%v", block, err)
	}
	f.funding = block.Tx[0]
	coinbaseHex := rpc.require(t, "getrawtransaction", f.funding)
	coinbase, err := transaction.NewTransactionFromHex(coinbaseHex)
	if err != nil {
		t.Fatal(err)
	}
	fundingProof := rpc.proof(t, fundingBlock, f.funding)
	f.recordRegtestProof(t, f.funding, fundingProof, 101)
	coinbase.MerklePath = fundingProof.MerklePath
	beef, err := coinbase.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.wallet.inner.InternalizeAction(f.ctx, sdk.InternalizeActionArgs{
		Tx: beef, Description: "Receive mature regtest coinbase",
		Outputs: []sdk.InternalizeOutput{{
			OutputIndex: 0, Protocol: sdk.InternalizeProtocolWalletPayment,
			PaymentRemittance: &sdk.Payment{
				DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: pub,
			},
		}},
	}, "anvil")
	if err != nil || result == nil || !result.Accepted {
		t.Fatalf("internalize mature funding: result=%+v error=%v", result, err)
	}
	return unowned.AddressString
}

func runNoSendRegtest(t *testing.T, bin string, proofOnly bool) {
	t.Helper()
	rpc := startNoSendRegtest(t, bin)
	f := openNoSendLifecycle(t)
	miner := fundNoSendRegtest(t, rpc, f)
	f.build(t)
	f.requireState(t, noSendParked)
	txid := f.signed.Txid.String()
	if posted := rpc.require(t, "sendrawtransaction", f.raw.Hex()); posted != txid {
		t.Fatalf("node accepted %s, expected %s", posted, txid)
	}
	if err := f.network.broadcast(f.raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	postCount := 0
	if !proofOnly {
		postCount = 1
		retireRegtestWithDuplicate(t, f, rpc)
		f.requireState(t, noSendSent)
	}
	advertBlock := rpc.mine(t, "1", miner)[0]
	proof := rpc.proof(t, advertBlock, txid)
	f.recordRegtestProof(t, txid, proof, 102)
	if proofOnly {
		f.raw.MerklePath = proof.MerklePath
		proven, err := f.raw.AtomicBEEF(false)
		if err != nil {
			t.Fatal(err)
		}
		f.internalizeChange(t, proven, f.changes(t, txid)[0])
	} else if _, err := f.wallet.provider.SynchronizeTransactionStatuses(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.requireState(t, noSendMined)
	f.requirePosts(t, postCount)
	if got := rpc.require(t, "gettxout", f.funding, "0"); got != "" && got != "null" {
		t.Fatalf("mined funding input still unspent: %s", got)
	}

	// Spend change in a second noSend action and submit it exactly once ourselves.
	// The toolbox signs the spend and regtest checks the signatures and outpoints.
	f.funding = txid
	f.buildFollowup(t)
	child := f.signed.Txid.String()
	if posted := rpc.require(t, "sendrawtransaction", f.raw.Hex()); posted != child {
		t.Fatalf("node accepted %s, expected change spend %s", posted, child)
	}
	childBlock := rpc.mine(t, "1", miner)[0]
	rpc.proof(t, childBlock, child)
	for _, input := range f.raw.Inputs {
		if got := rpc.require(t, "gettxout", txid, fmt.Sprint(input.SourceTxOutIndex)); got != "" && got != "null" {
			t.Fatalf("confirmed change input %s.%d still unspent", txid, input.SourceTxOutIndex)
		}
	}
	f.requirePosts(t, postCount)
}

func retireRegtestWithDuplicate(t *testing.T, f *noSendLifecycle, rpc noSendRegtestRPC) {
	t.Helper()
	txid := f.signed.Txid.String()
	f.network.postRaw = func(raw []byte) error {
		if _, err := rpc.call(f.ctx, "getmempoolentry", txid); err != nil {
			return err
		}
		_, err := rpc.call(f.ctx, "sendrawtransaction", fmt.Sprintf("%x", raw))
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 27 || !strings.Contains(err.Error(), "Transaction already in the mempool") {
			return fmt.Errorf("expected an actual mempool duplicate refusal: %v", err)
		}
		stored, err := rpc.call(f.ctx, "getrawtransaction", txid)
		if err != nil {
			return err
		}
		if stored != fmt.Sprintf("%x", raw) {
			return fmt.Errorf("mempool did not contain the exact signed bytes for %s", txid)
		}
		return nil
	}
	f.network.script([]noSendPostAnswer{noSendAlreadyKnown}, wdk.ResultStatusForTxIDKnown)
	sent, err := f.sendWith()
	if err != nil || sent == nil || len(sent.SendWithResults) != 1 ||
		sent.SendWithResults[0].Status != sdk.ActionResultStatusUnproven || sent.SendWithResults[0].Txid != f.signed.Txid {
		t.Fatalf("retire: result=%+v error=%v", sent, err)
	}
}

func (f *noSendLifecycle) buildFollowup(t *testing.T) {
	t.Helper()
	previous := f.funding
	f.buildSigned(t)
	if len(f.raw.Inputs) == 0 {
		t.Fatal("follow-up has no inputs")
	}
	for _, input := range f.raw.Inputs {
		if input.SourceTXID.String() != previous {
			t.Fatalf("follow-up funded by %s, expected change from %s", input.SourceTXID.String(), previous)
		}
	}
}
