package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const walletSendCheckWarning = "outcome unknown: check anvil wallet outputs before sending again"

// A 200 that does not carry a txid and a status is not a completed send: the
// command exits 1, prints nothing as a result, and says the outcome is
// unknown, in plain and in --json mode.
func TestWalletSendRefusesAnIncompleteSuccessAnswer(t *testing.T) {
	address := walletTestAddress(t)
	for _, body := range []string{
		`{}`, `{"status":"accepted"}`, `{"txid":"abcd"}`, `{"txid":"","status":"accepted"}`,
		`{"txid":"abcd","status":""}`, `[]`, `null`, `"sent"`, `not json`, ``,
	} {
		for _, mode := range []string{"", "--json"} {
			t.Run(fmt.Sprintf("%q %s", body, mode), func(t *testing.T) {
				_, configPath, _ := newWalletStub(t, jsonAnswer(200, body))
				args := []string{"send", address, "1000", "--yes", "-config", configPath}
				if mode != "" {
					args = append(args, mode)
				}
				out, stderr, code := runWallet(t, "", args...)
				if code != 1 || out != "" || !strings.Contains(stderr, walletSendCheckWarning) {
					t.Fatalf("code=%d out=%q stderr=%q", code, out, stderr)
				}
			})
		}
	}
}

func TestWalletSendCompleteAnswersStillPrint(t *testing.T) {
	address := walletTestAddress(t)
	_, configPath, _ := newWalletStub(t, jsonAnswer(200, `{"txid":"abcd","status":"accepted","satoshis":1000}`))
	out, _, code := runWallet(t, "", "send", address, "1000", "--yes", "-config", configPath)
	if code != 0 || !strings.Contains(out, "Send accepted: 1000 sats to "+address+", txid abcd") {
		t.Fatalf("code=%d out=%q", code, out)
	}
	out, _, code = runWallet(t, "", "send", address, "1000", "--yes", "--json", "-config", configPath)
	if code != 0 || !strings.Contains(out, `"txid": "abcd"`) {
		t.Fatalf("code=%d out=%q", code, out)
	}
}

// Every server-side answer to a send, with or without a JSON error, leaves
// the outcome unknown and says to check before sending again.
func TestWalletSendServerErrorsWarnToCheckBeforeSendingAgain(t *testing.T) {
	address := walletTestAddress(t)
	for _, status := range []int{500, 501, 502, 503, 504, 599} {
		for name, body := range map[string]string{"json": `{"error":"broadcast unavailable"}`, "text": "upstream failure", "empty": ""} {
			for _, mode := range []string{"", "--json"} {
				t.Run(fmt.Sprintf("%d %s %s", status, name, mode), func(t *testing.T) {
					_, configPath, _ := newWalletStub(t, func(w http.ResponseWriter, r *http.Request) {
						w.WriteHeader(status)
						_, _ = w.Write([]byte(body))
					})
					args := []string{"send", address, "1000", "--yes", "-config", configPath}
					if mode != "" {
						args = append(args, mode)
					}
					_, stderr, code := runWallet(t, "", args...)
					if code != 1 || !strings.Contains(stderr, walletSendCheckWarning) {
						t.Fatalf("code=%d stderr=%q", code, stderr)
					}
				})
			}
		}
	}
}
