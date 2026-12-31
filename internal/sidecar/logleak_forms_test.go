package sidecar

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGT12SidecarForms(t *testing.T) {
	for _, encoding := range []string{"urlencoded", "multipart"} {
		var checks testlog.ProbeChecks
		for _, fail := range []bool{false, true} {
			name := encoding + "/success"
			if fail {
				name = encoding + "/refused"
			}
			checks.Run(t, name, fail, func(t *testing.T) {
				s := testlog.For("GT-12/form/" + name)
				capture := testlog.Start(t)
				var body bytes.Buffer
				contentType := "application/x-www-form-urlencoded"
				if encoding == "multipart" {
					writer := multipart.NewWriter(&body)
					require.NoError(t, writer.SetBoundary(s.Form))
					contentType = writer.FormDataContentType()
					require.NoError(t, writer.WriteField("value", s.Form))
					require.NoError(t, writer.Close())
				} else {
					body.WriteString(url.Values{"value": {s.Form}}.Encode())
				}
				var calls atomic.Int32
				forwarded := make(chan http.Header, 1)
				upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/health" {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					calls.Add(1)
					forwarded <- r.Header.Clone()
					parse := r.ParseForm
					if encoding == "multipart" {
						parse = func() error { return r.ParseMultipartForm(1024) }
					}
					if err := parse(); err != nil {
						t.Errorf("upstream form decode: %v", err)
					}
					if got := r.PostForm.Get("value"); got != s.Form {
						t.Errorf("upstream form value = %q", got)
					}
					if fail {
						w.Header().Set("X-Upstream-Detail", s.Upstream)
						w.WriteHeader(http.StatusPaymentRequired)
						_, _ = io.WriteString(w, s.Upstream)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]bool{"accepted": true})
				}))
				upstream.Config.ErrorLog = capture.ErrorLog()
				upstream.Start()
				defer upstream.Close()
				registry := New(t.TempDir(), slog.Default())
				require.NoError(t, registry.Add(DefaultEntry(s.Form, upstream.URL)))
				registry.probe(t.Context(), registry.services[s.Form])
				entry, ok := registry.Get(s.Form)
				require.True(t, ok)
				req := httptest.NewRequest(http.MethodPost, "/svc/"+s.Form+"/"+s.Path+"?probe="+s.Query, &body)
				req.Header.Set("Content-Type", contentType)
				req.Header.Set("Referer", "https://client.example/"+s.Referer)
				testlog.AuditRequest(t, req, "/svc/{name}/{path...}", s, map[testlog.RequestValue]string{
					{Surface: "header", Name: "content-type", Value: "application/x-www-form-urlencoded"}: "selects the form parser",
				})
				w := httptest.NewRecorder()
				failure := registry.Forward(w, req, entry, Caller{IdentityKey: s.Address})
				testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
				require.EqualValues(t, 1, calls.Load())
				logLeakForwardMetadata(t, &s, <-forwarded)
				if fail {
					require.Equal(t, Unavailable(http.StatusBadGateway), failure)
					require.Empty(t, w.Body.String())
					testlog.RequireRefusalHeaders(t, http.Header{}, w.Result().Header, nil, "")
				} else {
					require.Nil(t, failure)
					require.Equal(t, http.StatusOK, w.Code)
					require.JSONEq(t, `{"accepted":true}`, w.Body.String())
					checks.Success(t, w.Result().Header, "application/json", int(calls.Load()))
				}
				upstream.Close()
				out := capture.Finish()
				found := append(s.InOutput(out), s.InHeaders(w.Result().Header)...)
				found = append(found, s.Find("failure", fmt.Sprint(failure))...)
				testlog.Check(t, append(found, s.Find("body", w.Body.String())...))
			})
		}
		t.Run("coverage "+encoding, func(t *testing.T) { require.True(t, checks.Complete()) })
	}
}
