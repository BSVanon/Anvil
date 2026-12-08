package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	bsvbase58 "github.com/bsv-blockchain/go-sdk/compat/base58"
)

// walletStub is a node whose /wallet answers a test controls. It records
// every authenticated request.
type walletStub struct {
	mu     sync.Mutex
	paths  []string
	bodies []string
	token  string
	answer func(w http.ResponseWriter, r *http.Request)
}

func (s *walletStub) count(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.paths {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	return n
}

func (s *walletStub) lastBody() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bodies) == 0 {
		return ""
	}
	return s.bodies[len(s.bodies)-1]
}

// newWalletStub starts a stub node and a config pointing at it.
func newWalletStub(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) (*walletStub, string, *httptest.Server) {
	t.Helper()
	stub := &walletStub{answer: answer}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+stub.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		stub.mu.Lock()
		stub.paths = append(stub.paths, r.URL.RequestURI())
		stub.bodies = append(stub.bodies, string(body))
		stub.mu.Unlock()
		stub.answer(w, r)
	}))
	t.Cleanup(ts.Close)
	configPath, token, _ := walletTestConfig(t, ts.URL)
	stub.token = token
	return stub, configPath, ts
}

func jsonAnswer(status int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func TestWalletSendRefusesWithoutConfirmation(t *testing.T) {
	stub, configPath, _ := newWalletStub(t, jsonAnswer(200, `{"txid":"abcd","status":"accepted","satoshis":1000}`))
	stubBond(t, 5000, nil)
	address := walletTestAddress(t)

	for _, tc := range []struct{ name, stdin string }{
		{"closed stdin", ""}, {"no", "no\n"}, {"blank", "\n"}, {"other", "send it\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, code := runWallet(t, tc.stdin, "send", address, "1000", "-config", configPath)
			if code != 1 || stub.count("/wallet/send") != 0 || !strings.Contains(stderr, "nothing was sent") || out != "" {
				t.Fatalf("code=%d out=%q stderr=%q", code, out, stderr)
			}
		})
	}
	t.Run("no terminal refuses without --yes even when stdin says yes", func(t *testing.T) {
		_, stderr, code := runWalletTTY(t, false, "yes\n", "send", address, "1000", "-config", configPath)
		if code != 1 || stub.count("/wallet/send") != 0 || !strings.Contains(stderr, "no terminal") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
	t.Run("typed yes sends, the prompt shows the bond and warns about it", func(t *testing.T) {
		out, stderr, code := runWallet(t, "yes\n", "send", address, "1000", "-config", configPath)
		if code != 0 || stub.count("/wallet/send") != 1 || !strings.Contains(out, "accepted") || !strings.Contains(out, "abcd") {
			t.Fatalf("code=%d out=%q", code, out)
		}
		if !strings.Contains(stderr, "5000 sats") || !strings.Contains(stderr, "spend the outputs that make up the bond") {
			t.Fatalf("prompt = %q", stderr)
		}
	})
	t.Run("--yes sends without a prompt, with a valid fixed description", func(t *testing.T) {
		before := stub.count("/wallet/send")
		_, stderr, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
		if code != 0 || stub.count("/wallet/send") != before+1 || strings.Contains(stderr, "Type yes") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
		var sent struct {
			To          string `json:"to"`
			Satoshis    uint64 `json:"satoshis"`
			Description string `json:"description"`
		}
		if err := json.Unmarshal([]byte(stub.lastBody()), &sent); err != nil {
			t.Fatal(err)
		}
		if sent.To != address || sent.Satoshis != 1000 || sent.Description != walletSendDescription || len(sent.Description) < 5 || len(sent.Description) > 2000 {
			t.Fatalf("sent %#v", sent)
		}
	})
	t.Run("-- ends flag parsing", func(t *testing.T) {
		before := stub.count("/wallet/send")
		_, _, code := runWallet(t, "", "send", "--yes", "-config", configPath, "--", address, "1000")
		if code != 0 || stub.count("/wallet/send") != before+1 {
			t.Fatalf("code=%d", code)
		}
		_, _, code = runWallet(t, "", "send", "-config", configPath, "--", address, "1000", "--yes")
		if code != 1 || stub.count("/wallet/send") != before+1 {
			t.Fatalf("a flag after -- must be an argument, not a flag: code=%d", code)
		}
	})
	t.Run("bad arguments never reach the node", func(t *testing.T) {
		before := stub.count("/wallet/send")
		for _, args := range [][]string{
			{"send", address}, {"send", address, "0", "--yes"}, {"send", address, "-5", "--yes"},
			{"send", "not-an-address", "1000", "--yes"}, {"send", "1111111111111111111114oLvT3", "1000", "--yes"},
			{"send", walletTestnetAddress(t), "1000", "--yes"},
		} {
			_, _, code := runWallet(t, "yes\n", append(args, "-config", configPath)...)
			if code != 1 {
				t.Fatalf("%v: code=%d, want refusal", args, code)
			}
		}
		if stub.count("/wallet/send") != before {
			t.Fatalf("node saw sends from bad arguments")
		}
	})
}

func TestWalletSendAnswers(t *testing.T) {
	address := walletTestAddress(t)
	t.Run("queued send says it is retried every 5 minutes", func(t *testing.T) {
		_, configPath, _ := newWalletStub(t, jsonAnswer(200, `{"txid":"abcd","status":"sending"}`))
		out, _, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
		if code != 0 || !strings.Contains(out, "every 5 minutes") {
			t.Fatalf("code=%d out=%q", code, out)
		}
	})
	t.Run("a refused send keeps its txid", func(t *testing.T) {
		_, configPath, _ := newWalletStub(t, jsonAnswer(422, `{"txid":"feed01","status":"failed","error":"transaction was conclusively refused"}`))
		_, stderr, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
		if code != 1 || !strings.Contains(stderr, "conclusively refused") || !strings.Contains(stderr, "feed01") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
	t.Run("a server error leaves the send outcome unknown", func(t *testing.T) {
		_, configPath, _ := newWalletStub(t, jsonAnswer(http.StatusInternalServerError, `{"error":"send could not finish"}`))
		_, stderr, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
		if code != 1 || !strings.Contains(stderr, "check anvil wallet outputs before sending again") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
}

func TestWalletTransportFailures(t *testing.T) {
	address := walletTestAddress(t)
	t.Run("a refused connection says not answering and that nothing was sent", func(t *testing.T) {
		_, configPath, ts := newWalletStub(t, jsonAnswer(200, `{}`))
		ts.Close()
		_, stderr, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
		if code != 1 || !strings.Contains(stderr, "not answering") || !strings.Contains(stderr, "nothing was sent") || strings.Contains(stderr, "outcome unknown") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
	t.Run("a reset after the request was written is an unknown outcome", func(t *testing.T) {
		_, configPath, _ := newWalletStub(t, func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		})
		_, stderr, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
		if code != 1 || !strings.Contains(stderr, "outcome unknown: check anvil wallet outputs before sending again") || strings.Contains(stderr, "not answering") {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
	})
	t.Run("an oversize answer is an error, never a truncation", func(t *testing.T) {
		big := `{"txid":"abcd","status":"accepted","pad":"` + strings.Repeat("x", walletCLIMaxBody) + `"}`
		_, configPath, _ := newWalletStub(t, jsonAnswer(200, big))
		out, stderr, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
		if code != 1 || out != "" || !strings.Contains(stderr, "larger than") || !strings.Contains(stderr, "outcome unknown") {
			t.Fatalf("code=%d out=%q stderr=%.200q", code, out, stderr)
		}
	})
	t.Run("an error body carrying the token is masked", func(t *testing.T) {
		var stub *walletStub
		stub, configPath, _ := newWalletStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("failure for Bearer " + stub.token))
		})
		out, stderr, _ := runWallet(t, "", "outputs", "-config", configPath)
		if strings.Contains(out+stderr, stub.token) || !strings.Contains(stderr, "<redacted>") {
			t.Fatalf("stderr=%q", stderr)
		}
	})
	t.Run("a token straddling the error cut is fully masked", func(t *testing.T) {
		var stub *walletStub
		stub, configPath, _ := newWalletStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(strings.Repeat("x", 195) + stub.token))
		})
		out, stderr, _ := runWallet(t, "", "outputs", "-config", configPath)
		if strings.Contains(out+stderr, stub.token[:5]) {
			t.Fatalf("stderr=%q", stderr)
		}
	})
}

func TestWalletAddressValidation(t *testing.T) {
	const valid = "1111111111111111111114oLvT2"
	payload, err := bsvbase58.Decode(valid)
	if err != nil || len(payload) != 25 {
		t.Fatalf("valid vector did not decode: payload=%x err=%v", payload, err)
	}
	first := sha256.Sum256(payload[:21])
	checksum := sha256.Sum256(first[:])
	if !bytes.Equal(checksum[:4], payload[21:]) {
		t.Fatal("valid vector has an invalid checksum")
	}

	typo := walletTestAddress(t)
	if typo[1] == '2' {
		typo = typo[:1] + "3" + typo[2:]
	} else {
		typo = typo[:1] + "2" + typo[2:]
	}
	for _, tc := range []struct {
		name    string
		address string
		valid   bool
	}{
		{"valid mainnet P2PKH", valid, true},
		{"single-character typo", typo, false},
		{"invalid checksum", "1111111111111111111114oLvT3", false},
		{"testnet P2PKH", walletTestnetAddress(t), false},
		{"P2SH", "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkWalletAddress(tc.address)
			if (err == nil) != tc.valid {
				t.Fatalf("checkWalletAddress(%q) error=%v, valid=%t", tc.address, err, tc.valid)
			}
		})
	}
}

func TestWalletRouteErrorMasksTokenBeforeTruncating(t *testing.T) {
	const token = "test-token"
	err := (&walletNode{token: token}).routeError(http.StatusInternalServerError, []byte(strings.Repeat("x", 195)+token))
	if strings.Contains(err.Error(), token[:5]) {
		t.Fatal("route error leaked a token prefix")
	}
}

func TestWalletArguments(t *testing.T) {
	stub, configPath, _ := newWalletStub(t, jsonAnswer(200, `{"address":"1x","utxos_found":1,"internalized":1,"totalOutputs":0,"outputs":[]}`))
	stubBond(t, 0, nil)
	t.Run("flags before the subcommand still run it", func(t *testing.T) {
		_, _, code := runWallet(t, "", "-config", configPath, "scan")
		if code != 0 || stub.count("/wallet/scan") != 1 {
			t.Fatalf("code=%d scans=%d", code, stub.count("/wallet/scan"))
		}
		_, _, code = runWallet(t, "", "-json", "-config", configPath, "outputs", "--list")
		if code != 0 || stub.count("/wallet/outputs") != 1 {
			t.Fatalf("code=%d", code)
		}
	})
	t.Run("a stray positional argument is refused, not dropped", func(t *testing.T) {
		before := stub.count("/wallet/")
		for _, args := range [][]string{
			{"scan", "extra", "-config", configPath}, {"outputs", "extra", "-config", configPath},
			{"-config", configPath, "--", "extra"}, {"bogus", "-config", configPath},
		} {
			_, _, code := runWallet(t, "", args...)
			if code != 1 {
				t.Fatalf("%v: code=%d, want refusal", args, code)
			}
		}
		if stub.count("/wallet/") != before {
			t.Fatal("the node saw a request from refused arguments")
		}
	})
	t.Run("-h prints usage without FATAL", func(t *testing.T) {
		for _, args := range [][]string{{"-h"}, {"scan", "-h"}, {"send", "-help"}} {
			_, stderr, code := runWallet(t, "", args...)
			if code != 0 || strings.Contains(stderr, "FATAL") || !strings.Contains(stderr, "usage: anvil wallet") {
				t.Fatalf("%v: code=%d stderr=%q", args, code, stderr)
			}
		}
	})
	t.Run("scan -address is checked locally", func(t *testing.T) {
		before := stub.count("/wallet/scan")
		for _, bad := range []string{"nonsense", walletTestnetAddress(t)} {
			if _, _, code := runWallet(t, "", "scan", "-address", bad, "-config", configPath); code != 1 {
				t.Fatalf("%q: code=%d", bad, code)
			}
		}
		if stub.count("/wallet/scan") != before {
			t.Fatal("a bad scan address reached the node")
		}
		if _, _, code := runWallet(t, "", "scan", "-address", walletTestAddress(t), "-config", configPath); code != 0 {
			t.Fatalf("good address: code=%d", code)
		}
	})
	t.Run("an unavailable bond lookup is shown, not hidden", func(t *testing.T) {
		stubBond(t, 0, errors.New("lookup down"))
		out, _, code := runWallet(t, "", "-config", configPath)
		if code != 0 || !strings.Contains(out, "unavailable") {
			t.Fatalf("code=%d out=%q", code, out)
		}
		jsonOut, _, _ := runWallet(t, "", "-config", configPath, "-json")
		if !strings.Contains(jsonOut, `"bond_sats": null`) || !strings.Contains(jsonOut, "bond_error") {
			t.Fatalf("json = %s", jsonOut)
		}
	})
}

func TestWalletScanWithErrorsExitsNonZero(t *testing.T) {
	_, configPath, _ := newWalletStub(t, jsonAnswer(200, `{"address":"1x","utxos_found":3,"internalized":1,"errors":2,"total_satoshis":10}`))
	out, stderr, code := runWallet(t, "", "scan", "-config", configPath)
	if code != 1 || !strings.Contains(out, "2 errors") || !strings.Contains(stderr, "2 errors") {
		t.Fatalf("code=%d out=%q stderr=%q", code, out, stderr)
	}
}

func TestWalletCLINeverPrintsTheOperatorToken(t *testing.T) {
	stub, configPath, ts := newWalletStub(t, jsonAnswer(200, `{"txid":"abcd","status":"accepted","totalOutputs":0,"outputs":[]}`))
	stubBond(t, 7, nil)
	address := walletTestAddress(t)
	for _, args := range [][]string{
		{"-config", configPath}, {"-config", configPath, "-json"},
		{"outputs", "-config", configPath}, {"scan", "-config", configPath},
		{"send", address, "1000", "--yes", "-config", configPath}, {"send", address, "1000", "-config", configPath, "-json", "--yes"},
		{"send", address, "1000", "-config", configPath}, {"nonsense"}, {"-h"},
	} {
		out, stderr, _ := runWallet(t, "", args...)
		if strings.Contains(out+stderr, stub.token) {
			t.Fatalf("%v printed the operator token", args)
		}
	}
	ts.Close()
	out, stderr, code := runWallet(t, "", "outputs", "-config", configPath)
	if code != 1 || !strings.Contains(stderr, "not answering") || strings.Contains(out+stderr, stub.token) {
		t.Fatalf("down node: code=%d stderr=%q", code, stderr)
	}
}
