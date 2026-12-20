package authentication_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

type multipartFixtureSigner struct {
	wallet.Interface
	body     []byte
	preimage []byte
}

func (w multipartFixtureSigner) CreateSignature(ctx context.Context, args wallet.CreateSignatureArgs, originator string) (*wallet.CreateSignatureResult, error) {
	if bytes.HasSuffix(args.Data, w.body) {
		args.Data = w.preimage
	}
	return w.Interface.CreateSignature(ctx, args, originator)
}

type multipartTransport func(*http.Request) (*http.Response, error)

func (f multipartTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMultipartRequestSignatureThroughMiddleware(t *testing.T) {
	var fixture struct {
		Method, Target, Body string
		Headers              map[string]string
		RequestID, Preimage  []byte
	}
	raw, err := os.ReadFile("testdata/multipart-request.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &fixture))

	const origin = "http://node.invalid"
	legacyRequest := httptest.NewRequest(fixture.Method, origin+fixture.Target, strings.NewReader(fixture.Body))
	for name, value := range fixture.Headers {
		legacyRequest.Header.Set(name, value)
	}
	legacy, err := authpayload.FromHTTPRequest(fixture.RequestID, legacyRequest)
	require.NoError(t, err)
	require.NotEqual(t, fixture.Preimage, legacy)

	for _, tc := range []struct {
		name     string
		preimage []byte
		mutate   func(*http.Request)
	}{
		{name: "SDK full", preimage: fixture.Preimage},
		{name: "legacy stripped", preimage: legacy},
		{name: "wrong boundary", preimage: fixture.Preimage, mutate: func(r *http.Request) {
			r.Header.Set("Content-Type", "multipart/form-data; boundary=changed")
		}},
		{name: "legacy changed body", preimage: legacy, mutate: func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(strings.Replace(fixture.Body, "fixture-105", "fixture-999", 1)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody, gotType string
			handler := middleware.NewAuth(wallet.NewTestWalletForRandomKey(t)).HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				gotBody, gotType = string(body), r.Header.Get("Content-Type")
				w.WriteHeader(http.StatusNoContent)
			}))
			stopped := errors.New("fixture response captured")
			var status int
			transport := multipartTransport(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if r.Method != fixture.Method || r.URL.RequestURI() != fixture.Target {
					handler.ServeHTTP(rec, r)
					return rec.Result(), nil
				}
				// The Go client emits a stripped Content-Type and a random
				// request ID. Send the fixture's wire header and request ID
				// and read the result here, before its response matching.
				r.Header.Set("Content-Type", fixture.Headers["content-type"])
				r.Header.Set(brc104.HeaderRequestID, base64.StdEncoding.EncodeToString(fixture.RequestID))
				if tc.mutate != nil {
					tc.mutate(r)
				}
				handler.ServeHTTP(rec, r)
				status = rec.Code
				return nil, stopped
			})
			signer := multipartFixtureSigner{wallet.NewTestWalletForRandomKey(t), []byte(fixture.Body), tc.preimage}
			client := authhttp.New(signer, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
			_, err := client.Fetch(t.Context(), origin+fixture.Target, &authhttp.SimplifiedFetchRequestOptions{
				Method: fixture.Method, Headers: fixture.Headers, Body: []byte(fixture.Body),
			})
			require.ErrorIs(t, err, stopped)
			if tc.mutate != nil {
				require.NotEqual(t, http.StatusNoContent, status)
				require.Empty(t, gotBody)
				return
			}
			require.Equal(t, http.StatusNoContent, status)
			require.Equal(t, fixture.Body, gotBody)
			require.Equal(t, fixture.Headers["content-type"], gotType)
		})
	}
}
