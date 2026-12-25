package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/auth/transports"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// sdk411Step is one recorded general request: its wire form as AuthFetch
// handed it to fetch, and the exact bytes AuthFetch signed for it.
type sdk411Step struct {
	Method      string            `json:"method"`
	Target      string            `json:"target"`
	Headers     map[string]string `json:"headers"`
	AuthHeaders []string          `json:"authHeaders"`
	Body        *string           `json:"body"`
	Preimage    *string           `json:"preimage"`
	Status      int               `json:"status"`
	Transports  *string           `json:"transports"`
}

type sdk411Vector struct {
	ID        string       `json:"id"`
	Row       string       `json:"row"`
	Transport string       `json:"transport"`
	Payment   *string      `json:"payment"`
	Outcome   any          `json:"outcome"`
	Steps     []sdk411Step `json:"steps"`
}

type sdk411Corpus struct {
	SDK     string         `json:"sdk"`
	Vectors []sdk411Vector `json:"vectors"`
}

func readSDK411Corpus(t *testing.T) sdk411Corpus {
	t.Helper()
	raw, err := os.ReadFile(sdk411CorpusFile)
	require.NoError(t, err)
	var corpus sdk411Corpus
	require.NoError(t, json.Unmarshal(raw, &corpus))
	require.Equal(t, "@bsv/sdk@4.1.1", corpus.SDK)
	return corpus
}

func (s sdk411Step) body(t *testing.T) []byte {
	t.Helper()
	if s.Body == nil {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(*s.Body)
	require.NoError(t, err)
	return raw
}

// multipart reports a payment form: a form whose first part is the payment
// (the production recognizer), not a call whose own body is a form.
func (s sdk411Step) multipart() bool {
	boundary := brc105BoundaryPattern.FindStringSubmatch(s.Headers["content-type"])
	if boundary == nil || s.Body == nil {
		return false
	}
	body, err := base64.StdEncoding.DecodeString(*s.Body)
	return err == nil && brc105MultipartRequest{boundary: boundary[1] + boundary[2], wire: body}.startsWithPayment()
}

// withPayment is s with the recorded stub payment replaced by payment, in the
// header or in the multipart form, every other byte unchanged.
func (s sdk411Step) withPayment(t *testing.T, recorded, payment string) sdk411Step {
	t.Helper()
	out := s
	out.Headers = map[string]string{}
	for name, value := range s.Headers {
		out.Headers[name] = value
	}
	if value, ok := out.Headers["x-bsv-payment"]; ok {
		require.Equal(t, recorded, value)
		out.Headers["x-bsv-payment"] = payment
		return out
	}
	body := s.body(t)
	require.Equal(t, 1, bytes.Count(body, []byte(recorded)), "the form carries the recorded payment once")
	encoded := base64.StdEncoding.EncodeToString(bytes.Replace(body, []byte(recorded), []byte(payment), 1))
	out.Body = &encoded
	return out
}

// sdk411Preimage serializes a wire request as SDK 4.1.1's serializeRequest
// does (AuthFetch.js): request ID, method, pathname, search, the included
// headers in AuthFetch's order, then the body, or -1 when there is none.
func sdk411Preimage(requestID []byte, method, target string, headers map[string]string, body []byte) []byte {
	path, query, hasQuery := strings.Cut(target, "?")
	w := util.NewWriter()
	w.WriteBytes(requestID)
	w.WriteString(method)
	w.WriteOptionalString(path)
	if hasQuery {
		query = "?" + query
	}
	w.WriteOptionalString(query)
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	// AuthFetch sorts with localeCompare: in en-US every punctuation mark
	// of the token alphabet sorts before digits, underscore first.
	const order = "_-!.'*&#%`^+|~$0123456789abcdefghijklmnopqrstuvwxyz"
	sort.Slice(names, func(i, j int) bool {
		a, b := names[i], names[j]
		for k := 0; k < min(len(a), len(b)); k++ {
			if a[k] != b[k] {
				return strings.IndexByte(order, a[k]) < strings.IndexByte(order, b[k])
			}
		}
		return len(a) < len(b)
	})
	w.WriteVarInt(uint64(len(names)))
	for _, name := range names {
		w.WriteString(name)
		w.WriteString(headers[name])
	}
	w.WriteIntBytesOptional(body)
	return w.Buf
}

// sdk411Transport sends each general message as the exact recorded wire
// request, signed over sdk411Preimage, with the auth headers AuthFetch sends
// (no X-BSV-Auth-Message-Type). The handshake goes through the SDK transport.
type sdk411Transport struct {
	*transports.SimplifiedHTTPTransport
	client *http.Client
	base   string
	next   sdk411Step
	body   []byte
	reply  *http.Response
	data   []byte
	// chunked sends bodies with no declared length.
	chunked bool
}

func (tr *sdk411Transport) Send(ctx context.Context, message *auth.AuthMessage) error {
	if message.MessageType != auth.MessageTypeGeneral {
		return tr.SimplifiedHTTPTransport.Send(ctx, message)
	}
	var body io.Reader
	if tr.body != nil {
		body = bytes.NewReader(tr.body)
	}
	req, err := http.NewRequestWithContext(ctx, tr.next.Method, tr.base+tr.next.Target, body)
	if err != nil {
		return err
	}
	if tr.chunked && body != nil {
		req.ContentLength, req.GetBody = -1, nil
	}
	for name, value := range tr.next.Headers {
		req.Header.Set(name, value)
	}
	req.Header.Set(brc104.HeaderVersion, message.Version)
	req.Header.Set(brc104.HeaderIdentityKey, message.IdentityKey.ToDERHex())
	req.Header.Set(brc104.HeaderNonce, message.Nonce)
	req.Header.Set(brc104.HeaderYourNonce, message.YourNonce)
	req.Header.Set(brc104.HeaderSignature, hex.EncodeToString(message.Signature))
	req.Header.Set(brc104.HeaderRequestID, base64.StdEncoding.EncodeToString(message.Payload[:brc104.RequestIDLength]))
	resp, err := tr.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tr.data, err = io.ReadAll(resp.Body)
	tr.reply = resp
	return err
}

// sdk411Client replays recorded steps as one SDK caller on one session.
type sdk411Client struct {
	t      *testing.T
	peer   *auth.Peer
	tr     *sdk411Transport
	server *ec.PublicKey
}

func newSDK411Client(t *testing.T, caller wallet.Interface, client *http.Client, base, serverHex string) *sdk411Client {
	t.Helper()
	inner, err := transports.NewSimplifiedHTTPTransport(&transports.SimplifiedHTTPTransportOptions{BaseURL: base, Client: client})
	require.NoError(t, err)
	tr := &sdk411Transport{SimplifiedHTTPTransport: inner, client: client, base: base}
	server, err := ec.PublicKeyFromString(serverHex)
	require.NoError(t, err)
	return &sdk411Client{t: t, peer: auth.NewPeer(&auth.PeerOptions{Wallet: caller, Transport: tr}), tr: tr, server: server}
}

type sdk411Reply struct {
	status int
	header http.Header
	body   string
	proto  int
}

func (c *sdk411Client) send(step sdk411Step) sdk411Reply {
	c.t.Helper()
	requestID := make([]byte, brc104.RequestIDLength)
	_, _ = rand.Read(requestID)
	c.tr.next, c.tr.body = step, step.body(c.t)
	payload := sdk411Preimage(requestID, step.Method, step.Target, step.Headers, c.tr.body)
	require.NoError(c.t, c.peer.ToPeer(c.t.Context(), payload, c.server, 10000))
	require.NotNil(c.t, c.tr.reply)
	return sdk411Reply{status: c.tr.reply.StatusCode, header: c.tr.reply.Header, body: string(c.tr.data), proto: c.tr.reply.ProtoMajor}
}

// sdk411Payment is what AuthFetch builds for an offer: a payment to the key
// derived from prefix and a fresh suffix, made by the caller's wallet.
func sdk411Payment(t *testing.T, caller wallet.Interface, offer http.Header, serverHex string) (payment, txid string) {
	t.Helper()
	server, err := ec.PublicKeyFromString(serverHex)
	require.NoError(t, err)
	prefix := offer.Get(headerBRC105Prefix)
	require.NotEmpty(t, prefix)
	sats, err := strconv.ParseUint(offer.Get(headerBRC105Sats), 10, 64)
	require.NoError(t, err)
	suffix := make([]byte, 32)
	_, _ = rand.Read(suffix)
	encodedSuffix := base64.StdEncoding.EncodeToString(suffix)
	key, err := caller.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: brc121Protocol, KeyID: prefix + " " + encodedSuffix,
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: server},
	}}, "")
	require.NoError(t, err)
	address, err := bsvscript.NewAddressFromPublicKey(key.PublicKey, true)
	require.NoError(t, err)
	lock, err := p2pkh.Lock(address)
	require.NoError(t, err)
	created, err := caller.CreateAction(t.Context(), wallet.CreateActionArgs{
		Description: "BRC-105 HTTP request payment",
		Outputs:     []wallet.CreateActionOutput{{LockingScript: *lock, Satoshis: sats, OutputDescription: "HTTP request payment"}},
	}, "")
	require.NoError(t, err)
	parsed := parseBRC105Transaction(created.Tx)
	require.NotNil(t, parsed)
	raw, err := json.Marshal(struct {
		DerivationPrefix string `json:"derivationPrefix"`
		DerivationSuffix string `json:"derivationSuffix"`
		Transaction      string `json:"transaction"`
	}{prefix, encodedSuffix, base64.StdEncoding.EncodeToString(created.Tx)})
	require.NoError(t, err)
	return string(raw), parsed.Subject.String()
}

// sdk411HandlerRequest is the request the paid handler sees for step: the
// header form as sent, or the multipart form after the production unwrap
// (unwrapBRC105Multipart, with the row's inner-type rule).
func sdk411HandlerRequest(t *testing.T, step sdk411Step) (*http.Request, bool) {
	t.Helper()
	body := step.body(t)
	r := httptest.NewRequest(step.Method, "https://node.invalid"+step.Target, bytes.NewReader(body))
	for name, value := range step.Headers {
		r.Header.Set(name, value)
	}
	if strings.HasPrefix(step.Target, "/svc/") {
		r = withSidecarEntry(r, sdk411SidecarEntry) // the side-car rows' unwrap rule
	}
	if !step.multipart() {
		if r.Header.Get(HeaderBSVPayment) == "" {
			r.Header.Set(HeaderBSVPayment, "{}") // a quote: hash the body as a payment would
		}
		return withBRC105BodyHash(r, body), true
	}
	boundary := brc105BoundaryPattern.FindStringSubmatch(step.Headers["content-type"])
	require.NotNil(t, boundary)
	form := brc105MultipartRequest{boundary: boundary[1] + boundary[2], wire: body, maxBody: 1 << 30}
	r = r.WithContext(context.WithValue(r.Context(), brc105MultipartKey{}, form))
	var seen *http.Request
	recorder := httptest.NewRecorder()
	(&Server{}).unwrapBRC105Multipart(http.HandlerFunc(func(_ http.ResponseWriter, inner *http.Request) {
		seen = inner
	})).ServeHTTP(recorder, r)
	return seen, seen != nil && hasBRC105MultipartPayment(seen)
}

// sdk411Binding is the transport-neutral binding of what the handler sees for
// step: storage's binding without its storage-v1 tag, else the hash a
// multipart-v1 record names (brc105NeutralContentType).
func sdk411Binding(t *testing.T, step sdk411Step) string {
	t.Helper()
	r, ok := sdk411HandlerRequest(t, step)
	require.True(t, ok, "the recorded form parses")
	if isBRC105StorageRequest(r) {
		return strings.TrimPrefix(brc105RecoveryBinding(r), brc105StorageRecoveryVersion)
	}
	if _, sidecarRequest := sidecarEntryOf(r); sidecarRequest {
		// The side-car rows bind the side-car request scope: the request
		// headers the side-car is forwarded, Content-Type as the handler
		// sees it, and the body's digest.
		return bindSidecarRequest(r, sdk411SidecarEntry, "payer", sha256.Sum256(readAllBody(t, r))).binding
	}
	return brc105RecoveryBindingForType(r, brc105NeutralContentType(r.Header.Get("Content-Type")))
}

// sdk411SidecarEntry is the side-car the corpus vectors name (/svc/x/...).
var sdk411SidecarEntry = sidecar.DefaultEntry("x", "http://127.0.0.1:1")
