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
		name string
		err  error
	}{
		{"mixed methods", errBRC121MixedMethods},
		{"malformed", brc121Refuse(codeBRC121Malformed, "malformed payment")},
		{"stale", brc121Refuse(codeBRC121Stale, "stale payment")},
		{"bad BEEF", brc121Refuse(codeBRC121BadBEEF, "invalid BEEF")},
		{"underpaid", brc121Refuse(codeBRC121Underpaid, "underpaid")},
		{"wrong key", brc121Refuse(codeBRC121WrongKey, "wrong payment key")},
		{"unverifiable", brc121Refuse(codeBRC121Unverifiable, "unverifiable payment")},
		{"replayed", brc121Refuse(codeBRC121Replayed, "replayed payment")},
		{"not accepted", brc121Refuse(codeBRC121NotAccepted, "payment not accepted")},
		{"busy", errBRC121ClientBusy},
		{"wallet unavailable", errBRC121Wallet("wallet unavailable", errors.New("private wallet detail"))},
		{"kept", errBRC121Kept("payment-id", "recording is pending")},
		{"unrecorded", errBRC121Unrecorded("payment-id", "journal unavailable")},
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
			want := "BRC-121 payment refused: " + refusal.msg
			if body.Code != refusal.code || body.Description != want {
				t.Fatalf("body = %+v, want code %q and description %q", body, refusal.code, want)
			}
		})
	}
}
