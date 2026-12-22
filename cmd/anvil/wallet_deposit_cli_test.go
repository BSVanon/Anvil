package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWalletDepositCLIHasAdminRouteParity(t *testing.T) {
	const payload = `{"tx":[1,2,3],"outputs":[{"outputIndex":0,"protocol":"wallet payment"}]}`
	const reply = `{"txid":"abcd","satoshis":1000,"default_balance":1200}`
	file := filepath.Join(t.TempDir(), "args.json")
	if err := os.WriteFile(file, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	var conflict atomic.Bool
	stub, configPath, _ := newWalletStub(t, func(w http.ResponseWriter, r *http.Request) {
		if conflict.Load() {
			jsonAnswer(http.StatusConflict, `{"error":"ERR_DEPOSIT_CONFLICT"}`)(w, r)
			return
		}
		jsonAnswer(http.StatusOK, reply)(w, r)
	})
	out, stderr, code := runWallet(t, "", "-file", file, "deposit", "-config", configPath)
	if code != 0 || stderr != "" || !strings.Contains(out, "Deposited 1000 sats (txid abcd). Default balance is 1200 sats.") {
		t.Fatalf("deposit: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if stub.count("/admin/wallet/deposit") != 1 || stub.lastBody() != payload {
		t.Fatalf("deposit route calls=%d body=%s", stub.count("/admin/wallet/deposit"), stub.lastBody())
	}
	out, stderr, code = runWallet(t, "", "deposit", "-file", file, "-json", "-config", configPath)
	if code != 0 || stderr != "" {
		t.Fatalf("JSON deposit: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	require.JSONEq(t, reply, out)
	conflict.Store(true)
	_, stderr, code = runWallet(t, "", "deposit", "-file", file, "-config", configPath)
	if code != 1 || !strings.Contains(stderr, "ERR_DEPOSIT_CONFLICT") {
		t.Fatalf("deposit error: code=%d stderr=%q", code, stderr)
	}
}
