package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestPaymentRefusalBodiesPreservePublicMessages(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"direct payment unavailable", errDirectPaymentUnavailable},
		{"malformed", errPaymentMalformed("malformed payment")},
		{"unverifiable", directPaymentUnverifiable("unverifiable payment")},
		{"not accepted", paymentNotAccepted("private ARC status")},
		{"replayed", errPaymentReplayed("payment-id")},
		{"replay full", errPaymentReplayFull},
		{"too old", &paymentRefusal{code: codePaymentTooOld, msg: "payment too old; pay with a new transaction"}},
		{"headers behind", paymentNotFinal("private header detail")},
		{"busy", errDirectPaymentSubmitsBusy},
		{"submit uncertain", ambiguousPaymentSubmit(errors.New("private submit detail"))},
	}
	gate := &PaymentGate{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var refusal *paymentRefusal
			if !errors.As(tc.err, &refusal) {
				t.Fatalf("%T is not a paymentRefusal", tc.err)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/paid", nil)
			gate.writePaymentRejection(w, r, tc.err)
			var body codedError
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			want := "direct payment rejected: " + refusal.msg
			if body.Code != refusal.code || body.Description != want {
				t.Fatalf("body = %+v, want code %q and description %q", body, refusal.code, want)
			}
		})
	}
}

func TestPaymentScriptFailuresKeepUncodedPublicShape(t *testing.T) {
	cases := []struct {
		name     string
		sentinel error
		message  string
	}{
		{"shape", errDirectPaymentScriptShape, "input script is not a P2PKH spend"},
		{"execution", errDirectPaymentScriptVerify, "input script did not verify"},
	}
	gate := &PaymentGate{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("%w: private script detail", tc.sentinel)
			var refusal *paymentRefusal
			if errors.As(err, &refusal) {
				t.Fatalf("script failure is a coded payment refusal: %+v", refusal)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/paid", nil)
			gate.writePaymentRejection(w, r, err)
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			want := map[string]string{"error": "direct payment rejected: " + tc.message}
			if w.Code != http.StatusPaymentRequired || !reflect.DeepEqual(body, want) {
				t.Fatalf("response = %d %#v, want 402 %#v", w.Code, body, want)
			}
		})
	}
}

func TestBRC121RefusalBodiesPreservePublicMessages(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		message string
	}{
		{"mixed methods", errBRC121MixedMethods, "pay a request by one method: x-bsv-beef cannot be sent with X-Bsv-Payment or X402-Proof"},
		{"malformed", brc121Refuse(codeBRC121Malformed), "payment headers are missing or malformed"},
		{"stale", brc121Refuse(codeBRC121Stale), "x-bsv-time is outside the payment freshness window"},
		{"bad BEEF", brc121Refuse(codeBRC121BadBEEF), "x-bsv-beef must contain a supported Atomic BEEF"},
		{"underpaid", brc121Refuse(codeBRC121Underpaid), "the payment output is missing or underpaid"},
		{"wrong key", brc121Refuse(codeBRC121WrongKey), "the payment output does not pay the key derived by this node"},
		{"unverifiable", brc121Refuse(codeBRC121Unverifiable), "the payment inputs or proofs could not be verified"},
		{"replayed", brc121Refuse(codeBRC121Replayed), "payment was already used: one transaction pays for one request"},
		{"not accepted", brc121Refuse(codeBRC121NotAccepted), "payment was not accepted"},
		{"client busy", errBRC121ClientBusy, "the node cannot process the payment now; retry the same payment shortly"},
		{"submit slots busy", errBRC121SubmitsBusy, "the node cannot process the payment now; retry the same payment shortly"},
		{"wallet unavailable", errBRC121Wallet(errors.New("private wallet detail")), "the node wallet could not derive the payment locking script"},
		{"kept", errBRC121Kept(), "the node retained the payment for recovery; do not pay again; retry the same request shortly"},
		{"unrecorded", errBRC121Unrecorded(), "the node could not reserve the payment; do not pay again; retry the same request shortly"},
	}
	gate := &brc121Gate{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var refusal *brc121Refusal
			if !errors.As(tc.err, &refusal) {
				t.Fatalf("%T is not a brc121Refusal", tc.err)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/paid", nil)
			gate.writeBRC121Refusal(w, r, 0, tc.err)
			var body codedError
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			want := "BRC-121 payment refused: " + tc.message
			if body.Code != refusal.code || body.Description != want || body.Error != want {
				t.Fatalf("body = %+v, want code %q and description %q", body, refusal.code, want)
			}
		})
	}
}
