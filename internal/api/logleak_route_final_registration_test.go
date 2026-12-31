package api

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func logLeakGatewayRegistration(method string) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		probe := logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
			t := c.t
			srv, member, file := certificateTestServer(t)
			defer srv.Close()
			domain := c.s.Path + ".example.org"
			decoy := c.s.Form + ".example.org"
			identity, err := member.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
			require.NoError(t, err)
			owner := identity.PublicKey.ToDERHex()
			c.s.RegisterExact("registration owner", owner)
			otherLine := fmt.Sprintf("domain %s  # registered-by %s\n", decoy, owner)
			targetLine := fmt.Sprintf("domain %s  # registered-by %s\n", domain, owner)
			before, after := otherLine, otherLine+targetLine
			path, body := "/gateway/sites", fmt.Sprintf(`{"domain":%q}`, domain)
			status := http.StatusCreated
			refusal := logLeakJSONContract(400, `{"status":"error","code":"ERR_INVALID_DOMAIN","description":"Invalid domain."}`)
			if method == http.MethodDelete {
				path, body, status = path+"/"+domain, "", http.StatusOK
				before, after = after, before
				if !success {
					before = otherLine
					refusal = logLeakJSONContract(404, `{"status":"error","code":"ERR_REGISTRATION_NOT_FOUND","description":"Domain removal was refused."}`)
				}
			} else if !success {
				body = fmt.Sprintf(`{"domain":%q}`, domain+"/")
			}
			require.NoError(t, os.WriteFile(file, []byte(before), 0o600))
			reloads := 0
			srv.SetGatewayRegistrationReload(func() { reloads++ })
			prior := c.wrapHandler
			c.wrapHandler = func(s *Server, next http.Handler) http.Handler {
				if prior != nil {
					next = prior(s, next)
				}
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == path {
						_, outer := s.Mux().Handler(r)
						want := "/gateway/sites"
						if method == http.MethodDelete {
							want += "/"
						}
						if outer != want {
							t.Errorf("outer registration = %q, want %q", outer, want)
						}
					}
					next.ServeHTTP(w, r)
				})
			}
			answer := c.request(srv, member, method, path, body, nil)
			stored, err := os.ReadFile(file)
			require.NoError(t, err)
			if !success {
				require.Equal(t, before, string(stored))
				require.Zero(t, reloads)
				c.checkPrivacy(answer, c.s.Find("body", string(answer.body)))
				refusal.withHeaders(brc31Headers.header(false), logLeakAuthResponseHeaders...).
					check(t, answer.code, answer.header, string(answer.body), c.s)
				return 0
			}
			require.Equal(t, after, string(stored))
			logLeakFinalSuccess(c, answer, status, `{"status":"success"}`)
			return reloads
		})
		probe(t, checks)
	}
}

// The fixture wallet produces the certificate proof during the BRC-103
// handshake. Track its generated values before the request reaches the mux.
func auditLogLeakCertificateResponse(r *http.Request, s *testlog.Sentinels) (bool, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return false, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var message auth.AuthMessage
	if err := json.Unmarshal(body, &message); err != nil || message.MessageType != auth.MessageTypeCertificateResponse {
		return false, nil
	}
	s.RegisterByteArray("certificate response signature", message.Signature)
	s.RegisterExact("certificate response signature hex", hex.EncodeToString(message.Signature))
	s.RegisterExact("certificate response signature base64", base64.StdEncoding.EncodeToString(message.Signature))
	values, err := logLeakRequestValues(r, *s)
	if err != nil {
		return true, err
	}
	for _, value := range values {
		if value.Surface != "body" {
			continue
		}
		switch value.Name {
		case "nonce", "certificates.*.fields.role", "certificates.*.keyring.role",
			"certificates.*.serialNumber", "certificates.*.signature", "certificates.*.type":
			s.RegisterExact("certificate proof "+value.Name, value.Value)
		}
	}
	return true, checkLogLeakRequestValues(values, *s)
}
