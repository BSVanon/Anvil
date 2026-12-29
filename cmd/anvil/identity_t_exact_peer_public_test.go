package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// v3.12.0 registers the D-3.1-j request builder used by the real asker. The
// daemon's /lookup serves the response. For the withheld arm the owner
// applies 3.0c's actual serving-withhold transition and settles the public
// view before returning, with the same node-wide proof mode as the control.
var identityTBuildExactPeerRequest func(context.Context, identityTResolveRequest) (*http.Request, error)
var identityTMarkExactPeerWithheld func(*identityTResolveFixture, transaction.Outpoint) error

func identityTExactPeerPublicView(t *testing.T) error {
	if identityTWriteExactPeer == nil || identityTBuildExactPeerRequest == nil {
		return identityTMissingSeam("v3.12.0 exact peer codec", []string{"RR12"})
	}
	if identityTMarkExactPeerWithheld == nil {
		return identityTMissingSeam("v3.12.0 peer serving-withhold fixture", []string{"RR12"})
	}
	f := newIdentityTResolveFixture(t, nil, 66)
	require.NoError(t, f.n.rt.anvilStore.InitializeProvenance(t.Context(), true))
	f.restart()
	req := func(handle string) *httptest.ResponseRecorder {
		r, err := identityTBuildExactPeerRequest(t.Context(), f.query(handle))
		require.NoError(t, err)
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/lookup", r.URL.Path)
		w := httptest.NewRecorder()
		f.n.handler.ServeHTTP(w, r)
		return w
	}

	protectedEmpty := req(identityTTarget)
	protectedRows := identityTAdmitProtectedRows(f)
	f.restart()
	identityTRequireProtectedRows(f, protectedRows)
	protected := req(identityTTarget)

	const handle = "withheld-only"
	withheldEmpty := req(handle)
	publicTx := f.admit(66, handle, identityTDomain, false, false)
	public := req(handle)
	point := identityTPoint(publicTx, 0)
	require.NoError(t, identityTMarkExactPeerWithheld(f, point))
	require.True(t, identityTVisible(f, t.Context(), point), "withhold must leave the engine record live")
	withheld := req(handle)
	return errors.Join(
		identityTExactPeerAnswer(protectedEmpty, f.query(identityTTarget), ""),
		identityTExactPeerAnswer(withheldEmpty, f.query(handle), ""),
		identityTExactPeerAnswer(public, f.query(handle), publicTx.TxID().String()),
		identityTCompareExactAnswers("protected-only overflow", protectedEmpty, protected),
		identityTCompareExactAnswers("withheld-only match", withheldEmpty, withheld))
}

func identityTExactPeerAnswer(w *httptest.ResponseRecorder, q identityTResolveRequest, txid string) error {
	headers := w.Result().Header
	// SECTION_IDENTITY_RECORDS.md D-3.1-j specifies the wire key for the normalized request.
	wantKey := sha256.Sum256([]byte(strings.Join([]string{"ls_identity exact v1", q.certifier, string(identityTHandleType), q.handle, q.domain}, "\x00")))
	complete := headers.Values("X-Overlay-Complete")
	total := headers.Values("X-Overlay-Total")
	var answer lookup.LookupAnswer
	wantCount, wantTotal := 0, "0"
	if txid != "" {
		wantCount, wantTotal = 1, "1"
	}
	contract := w.Code == http.StatusOK && len(headers.Values("X-Overlay-Exact")) == 1 &&
		headers.Get("X-Overlay-Exact") == "1" && len(headers.Values("X-Overlay-Exact-Key")) == 1 &&
		headers.Get("X-Overlay-Exact-Key") == hex.EncodeToString(wantKey[:]) && len(complete) == 1 &&
		(complete[0] == "false" && len(total) == 0 || complete[0] == "true" && len(total) == 1 && total[0] == wantTotal)
	decoded := json.Unmarshal(w.Body.Bytes(), &answer) == nil && answer.Type == lookup.AnswerTypeOutputList &&
		answer.Outputs != nil && len(answer.Outputs) == wantCount
	if decoded && txid != "" {
		item := answer.Outputs[0]
		decoded = item != nil && item.OutputIndex == 0
		if decoded {
			_, _, got, err := transaction.ParseBeef(item.Beef)
			decoded = err == nil && got != nil && got.String() == txid
		}
	}
	return errors.Join(faultCheckRule("RR12", "control did not return exact v1 headers", contract),
		faultCheckRule("RR12", "exact lookup control did not return the expected outputs", decoded))
}

func identityTCompareExactAnswers(label string, empty, hidden *httptest.ResponseRecorder) error {
	return errors.Join(
		faultCheckRule("RR12", label+" changed the status", empty.Code == hidden.Code),
		faultCheckRule("RR12", label+" changed the headers", reflect.DeepEqual(empty.Result().Header, hidden.Result().Header)),
		faultCheckRule("RR12", label+" changed the body", bytes.Equal(empty.Body.Bytes(), hidden.Body.Bytes())))
}
