package main

import (
	"net/http"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestWalletWithdrawCLIHasAdminRouteParity(t *testing.T) {
	address := walletTestAddress(t)
	stub, configPath, _ := newWalletStub(t, jsonAnswer(http.StatusOK,
		`{"txid":"abcd","satoshis":980,"fee_satoshis":20,"destination":"`+address+`","source":"source:0"}`))
	out, stderr, code := runWallet(t, "", "withdraw", "--address", address, "--yes", "-config", configPath)
	if code != 0 || stderr != "" || !strings.Contains(out, "Withdrew 980 sats") {
		t.Fatalf("address withdrawal: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if stub.count("/admin/wallet/withdraw") != 1 || !strings.Contains(stub.lastBody(), `"address":"`+address+`"`) {
		t.Fatalf("admin route calls=%d body=%s", stub.count("/admin/wallet/withdraw"), stub.lastBody())
	}

	operator, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	publicKey := operator.PubKey().ToDERHex()
	stub.answer = jsonAnswer(http.StatusOK,
		`{"txid":"ef01","satoshis":970,"fee_satoshis":30,"destination":"`+address+`",`+
			`"destination_derivation":{"protocol":[2,"earnings withdrawal"],"key_id":"invoice","sender_identity_key":"`+publicKey+`"}}`)
	out, stderr, code = runWallet(t, "", "withdraw", "--public-key", publicKey, "--yes", "-config", configPath)
	if code != 0 || stderr != "" || !strings.Contains(out, "Recipient derivation:") || !strings.Contains(out, `key ID "invoice"`) {
		t.Fatalf("public-key withdrawal: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if stub.count("/admin/wallet/withdraw") != 2 || !strings.Contains(stub.lastBody(), `"public_key":"`+publicKey+`"`) {
		t.Fatalf("public-key route calls=%d body=%s", stub.count("/admin/wallet/withdraw"), stub.lastBody())
	}

	before := stub.count("/admin/wallet/withdraw")
	for _, args := range [][]string{
		{"withdraw", "--yes"},
		{"withdraw", "--address", address, "--public-key", publicKey, "--yes"},
		{"withdraw", "--address", "1BoatSLRHtKNngkdXEeobR76b53LETtpyX", "--yes"},
		{"withdraw", "--address", walletTestnetAddress(t), "--yes"},
	} {
		if _, _, code := runWallet(t, "", append(args, "-config", configPath)...); code != 1 {
			t.Fatalf("invalid arguments %v returned code %d", args, code)
		}
	}
	if stub.count("/admin/wallet/withdraw") != before {
		t.Fatal("invalid withdrawal arguments reached the node")
	}
}
