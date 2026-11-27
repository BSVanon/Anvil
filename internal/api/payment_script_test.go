package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/errs"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

// scriptBomb is the reviewer's slow unlocking script: a 1000-byte push, doubled
// with OP_DUP OP_CAT, then hashed again and again with OP_DUP OP_SHA256 OP_DROP.
func scriptBomb(doublings, hashes int) *bsvscript.Script {
	s := &bsvscript.Script{}
	_ = s.AppendPushData(bytes.Repeat([]byte{0x42}, 1000))
	for i := 0; i < doublings; i++ {
		_ = s.AppendOpcodes(bsvscript.OpDUP, bsvscript.OpCAT)
	}
	for i := 0; i < hashes; i++ {
		_ = s.AppendOpcodes(bsvscript.OpDUP, bsvscript.OpSHA256, bsvscript.OpDROP)
	}
	return s
}

// fourKBBomb is the 4 KB shape the reviewer timed at 13.4 s: a 16 MB element
// hashed 1021 times, 4094 bytes in all.
func fourKBBomb() *bsvscript.Script { return scriptBomb(14, 1021) }

// nonceSpend builds a transaction whose input 0 spends a fresh P2PKH output
// locked to key, at a random outpoint, and whose output pays payeeSats to
// payeeScriptHex. With unlock nil it signs input 0 with key; otherwise
// unlock is the input's unlocking script. The input carries its source
// output (SetSourceTxOutput), as every input of an Extended Format
// transaction does, so the tx is ready for checkNonceUnlockingScript and
// runNonceScripts (payment_bounds.go) — shared P2PKH-spend verification also
// used by the surviving X-Bsv-Payment path (payment_direct_verify.go). The
// name predates the removed X402-Proof scheme, which exercised the same
// shared checks through its own nonce input.
func nonceSpend(t *testing.T, key *ec.PrivateKey, version uint32, payeeSats uint64, payeeScriptHex string, unlock *bsvscript.Script) *transaction.Transaction {
	t.Helper()
	addr, err := bsvscript.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatalf("address: %v", err)
	}
	sourceLock, err := p2pkh.Lock(addr)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	var randTxID [32]byte
	if _, err := rand.Read(randTxID[:]); err != nil {
		t.Fatalf("random txid: %v", err)
	}
	sourceTxID := chainhash.Hash(randTxID)
	tx := transaction.NewTransaction()
	tx.Version = version
	in := &transaction.TransactionInput{SourceTXID: &sourceTxID, SourceTxOutIndex: 0, SequenceNumber: 0xffffffff}
	in.SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: sourceLock})
	tx.AddInput(in)
	payee, err := bsvscript.NewFromHex(payeeScriptHex)
	if err != nil {
		t.Fatalf("payee script: %v", err)
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: payeeSats, LockingScript: payee})
	if unlock != nil {
		tx.Inputs[0].UnlockingScript = unlock
		return tx
	}
	tmpl, err := p2pkh.Unlock(key, nil)
	if err != nil {
		t.Fatalf("unlock template: %v", err)
	}
	tx.Inputs[0].UnlockingScriptTemplate = tmpl
	if err := tx.Sign(); err != nil {
		t.Fatalf("sign: %v", err)
	}
	return tx
}

// serveGate runs one request through pg's middleware in front of a 200 handler.
func serveGate(pg *PaymentGate, method, target, header, value string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "localhost"
	if header != "" {
		req.Header.Set(header, value)
	}
	w := httptest.NewRecorder()
	pg.Middleware(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })(w, req)
	return w
}

func mustKey(t *testing.T) *ec.PrivateKey {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	return key
}

func TestNonceScriptFlags(t *testing.T) {
	unmined := scriptflag.MainNetActivationHeights.BlockValidationFlags(math.MaxUint32, math.MaxUint32)
	if want := unmined &^ (scriptflag.Chronicle | scriptflag.UTXOAfterChronicle); nonceScriptFlags != want {
		t.Fatalf("flags %b, want spv.Verify's unmined flags %b without the Chronicle bits", nonceScriptFlags, want)
	}
	for _, tc := range []struct {
		name string
		flag scriptflag.Flag
		want bool
	}{
		{"VerifySigPushOnly", scriptflag.VerifySigPushOnly, true},
		{"VerifyLowS", scriptflag.VerifyLowS, true},
		{"VerifyNullFail", scriptflag.VerifyNullFail, true},
		{"VerifyDERSignatures", scriptflag.VerifyDERSignatures, true},
		{"VerifyStrictEncoding", scriptflag.VerifyStrictEncoding, true},
		{"EnableSighashForkID", scriptflag.EnableSighashForkID, true}, // set by WithForkID before
		{"UTXOAfterGenesis", scriptflag.UTXOAfterGenesis, true},       // set by WithAfterGenesis before
		{"Genesis", scriptflag.Genesis, true},
		{"UTXOAfterChronicle", scriptflag.UTXOAfterChronicle, false},
		{"Chronicle", scriptflag.Chronicle, false},
	} {
		if got := nonceScriptFlags.HasFlag(tc.flag); got != tc.want {
			t.Errorf("%s set = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The interpreter itself refuses a script that is not push-only, for every
// transaction version, before running it.
func TestNonceScriptsRefuseNonPushOnly(t *testing.T) {
	previous := nonceScriptTimeout
	nonceScriptTimeout = 5 * time.Second // long enough that running the bomb shows
	t.Cleanup(func() { nonceScriptTimeout = previous })
	for _, version := range []uint32{1, 2} {
		tx := nonceSpend(t, mustKey(t), version, 500, testPayeeScript(t), fourKBBomb())
		start := time.Now()
		err := runNonceScripts(tx, 0, tx.Inputs[0].SourceTxOutput())
		elapsed := time.Since(start)
		if !errs.IsErrorCode(err, errs.ErrNotPushOnly) {
			t.Fatalf("version %d: err = %v, want ErrNotPushOnly", version, err)
		}
		if elapsed > 100*time.Millisecond {
			t.Fatalf("version %d: refused after %s, want under 100ms", version, elapsed)
		}
		t.Logf("version %d: 4094-byte bomb refused in %s", version, elapsed)
	}
}

// A slow script stops at nonceScriptTimeout. The slow part is in the locking
// script, since the unlocking script must be push-only.
func TestNonceScriptsStopAtTimeout(t *testing.T) {
	previous := nonceScriptTimeout
	nonceScriptTimeout = 100 * time.Millisecond
	t.Cleanup(func() { nonceScriptTimeout = previous })
	slow := scriptBomb(14, 300)
	slowLock := bsvscript.Script((*slow)[1003:]) // the opcodes after the 1000-byte push
	seed := &bsvscript.Script{}
	_ = seed.AppendPushData(bytes.Repeat([]byte{0x42}, 1000))
	tx := nonceSpend(t, mustKey(t), 1, 500, testPayeeScript(t), seed)
	start := time.Now()
	err := runNonceScripts(tx, 0, &transaction.TransactionOutput{LockingScript: &slowLock, Satoshis: 1})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || !errs.IsErrorCode(err, errs.ErrExecutionCancelled) {
		t.Fatalf("err = %v, want the interpreter cancelled by its deadline", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("stopped after %s, want about the 100ms deadline", elapsed)
	}
	t.Logf("slow script stopped after %s with a 100ms deadline", elapsed)
}

// Anything that cannot be a P2PKH spend of the source output is refused
// with errNonceUnlockingNotP2PKH, before the interpreter ever runs. This is
// checkNonceUnlockingScript's own shape check (payment_bounds.go), shared
// infrastructure also used by the surviving X-Bsv-Payment verification
// (payment_direct_verify.go).
func TestNonceUnlockingMustBeP2PKHShaped(t *testing.T) {
	key := mustKey(t)
	addr, err := bsvscript.NewAddressFromPublicKey(key.PubKey(), true)
	if err != nil {
		t.Fatalf("address: %v", err)
	}
	p2pkhLock, err := p2pkh.Lock(addr)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	notP2PKHLock, err := bsvscript.NewFromHex("51") // OP_TRUE
	if err != nil {
		t.Fatalf("not-P2PKH lock: %v", err)
	}
	sig := bytes.Repeat([]byte{0x30}, 71)
	pub := key.PubKey().Compressed()
	pushes := func(items ...[]byte) *bsvscript.Script {
		s := &bsvscript.Script{}
		for _, item := range items {
			_ = s.AppendPushData(item)
		}
		return s
	}
	withOps := func(s *bsvscript.Script, ops ...byte) *bsvscript.Script { _ = s.AppendOpcodes(ops...); return s }
	cases := []struct {
		name    string
		unlock  *bsvscript.Script
		locking *bsvscript.Script
	}{
		{"4 KB bomb", fourKBBomb(), p2pkhLock},
		{"push-only but oversized", pushes(sig, pub, bytes.Repeat([]byte{1}, 60)), p2pkhLock},
		{"not push-only", withOps(pushes(sig), bsvscript.OpDUP), p2pkhLock},
		{"three pushes", pushes([]byte{1}, pub, pub), p2pkhLock},
		{"one push", pushes(sig), p2pkhLock},
		{"small-integer opcode", withOps(pushes(sig), bsvscript.Op1), p2pkhLock},
		{"74-byte signature", pushes(bytes.Repeat([]byte{0x30}, 74), pub), p2pkhLock},
		{"32-byte public key", pushes(sig, pub[:32]), p2pkhLock},
		{"truncated push", &bsvscript.Script{0x00, 0x48, 0x30, 0x45}, p2pkhLock},
		{"source lock not P2PKH", pushes(sig, pub), notP2PKHLock},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			err := checkNonceUnlockingScript(tc.locking, tc.unlock)
			elapsed := time.Since(start)
			if !errors.Is(err, errNonceUnlockingNotP2PKH) {
				t.Fatalf("err = %v, want errNonceUnlockingNotP2PKH", err)
			}
			if elapsed > 100*time.Millisecond {
				t.Fatalf("refused after %s, want under 100ms", elapsed)
			}
		})
	}
	// A signed spend has the shape and passes the interpreter.
	tx := nonceSpend(t, key, 2, 500, testPayeeScript(t), nil)
	if err := checkNonceUnlockingScript(p2pkhLock, tx.Inputs[0].UnlockingScript); err != nil {
		t.Fatalf("signed version-2 spend shape: %v", err)
	}
	if err := runNonceScripts(tx, 0, tx.Inputs[0].SourceTxOutput()); err != nil {
		t.Fatalf("signed version-2 spend interpreter: %v", err)
	}
}

// Through the HTTP gate: an X-Bsv-Payment whose input carries the 4 KB bomb
// as its unlocking script is refused within the bound, and a genuinely
// signed spend is accepted. Replaces TestX402NonceScriptThroughGate, which
// routed the same bomb fixture through the removed X402-Proof scheme's
// nonce input; checkNonceUnlockingScript and runNonceScripts are shared, so
// the surviving X-Bsv-Payment path needs the same bound.
func TestDirectPaymentNonceScriptThroughGate(t *testing.T) {
	payee := testPayeeScript(t)
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: mockARCServer(t)})
	key := mustKey(t)

	bomb := nonceSpend(t, key, 2, 200, payee, fourKBBomb())
	bombHex, err := bomb.EFHex()
	if err != nil {
		t.Fatalf("serialize bomb: %v", err)
	}
	start := time.Now()
	w := serveGate(pg, http.MethodGet, "/status", HeaderBSVPayment, bombHex)
	elapsed := time.Since(start)
	if w.Code != http.StatusPaymentRequired {
		t.Fatalf("bomb: got %d %s, want 402 from the input script check", w.Code, w.Body.String())
	}
	// The bomb is refused for its shape (checkNonceUnlockingScript, well
	// short of running the interpreter on it), which carries no
	// *paymentRefusal and so writes a plain, uncoded 402 naming the reason
	// in its message rather than a coded one — codeOf is checked too, in
	// case a future change routes this rejection through a coded path instead.
	if code := codeOf(t, w); code != codeDirectPaymentUnverifiable && !strings.Contains(w.Body.String(), "not a P2PKH spend") {
		t.Fatalf("bomb: got code %q body %s, want code %s or \"not a P2PKH spend\"", code, w.Body.String(), codeDirectPaymentUnverifiable)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("bomb refused after %s, want under 100ms", elapsed)
	}
	t.Logf("4094-byte bomb payment refused in %s", elapsed)

	good := nonceSpend(t, key, 1, 200, payee, nil)
	goodHex, err := good.EFHex()
	if err != nil {
		t.Fatalf("serialize signed spend: %v", err)
	}
	if w := serveGate(pg, http.MethodGet, "/status", HeaderBSVPayment, goodHex); w.Code != http.StatusOK || w.Header().Get(HeaderX402Receipt) == "" {
		t.Fatalf("signed spend: got %d %s, want 200 with a receipt", w.Code, w.Body.String())
	}
}
