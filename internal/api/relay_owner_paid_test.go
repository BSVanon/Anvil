package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/relay"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
)

type relayChannelRig struct {
	f      *channelPaidFixture
	stub   *relayStub
	url    string
	client *authhttp.AuthFetch
	seen   *brc105CaptureTransport
}

// newRelayChannelRig is the channel fixture's server with the owner relay on at
// the route price (5), one destination stub, and an authenticated client.
func newRelayChannelRig(t *testing.T, perHost int) *relayChannelRig {
	t.Helper()
	f := newChannelPaidFixture(t)
	stub := newRelayStub(t, relayReply(http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, "destination"))
	f.srv.SetRelay(relay.New(relay.Options{
		PriceSats: 5, MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 50, MaxInFlight: 4,
		FreePerAddressPerHour: 10, FreePerIdentityPerHour: 1, FreeNodePerHour: 10, PerHostPerMinute: perHost,
	}))
	f.srv.SetRelayAccess("open", nil)
	ts := httptest.NewServer(f.srv.Handler())
	t.Cleanup(ts.Close)
	seen := &brc105CaptureTransport{base: http.DefaultTransport}
	return &relayChannelRig{f: f, stub: stub, url: ts.URL, seen: seen,
		client: authhttp.New(f.payerWallet, authhttp.WithHttpClient(&http.Client{Transport: seen}), authhttp.WithoutLogging())}
}

// post relays one body; its error is returned, not fatal, because the client
// refuses a 402 it cannot pay.
func (rig *relayChannelRig) post(t *testing.T, headers map[string]string) (*http.Response, string, error) {
	t.Helper()
	payload, _ := json.Marshal(relayRequest{To: relayTestDestination, ContentType: "text/plain", Body: base64.StdEncoding.EncodeToString([]byte("body"))})
	all := map[string]string{"Content-Type": "application/json"}
	for name, value := range headers {
		all[name] = value
	}
	resp, err := rig.client.Fetch(context.Background(), rig.url+"/relay/q", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodPost, Headers: all, Body: payload})
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw), nil
}

func (rig *relayChannelRig) channelHeaders(seq, amount uint64, signedAmount uint64) map[string]string {
	return map[string]string{
		headerChannelID: rig.f.channelID, headerChannelSeq: channelNo(seq), headerChannelAmount: channelNo(amount),
		headerChannelSig: rig.f.signature(signedAmount),
	}
}

// A channel update pays the relay's fallback through the gate's dispatch: the
// relay forwards, the channel is debited, and the free allowance is untouched.
func TestRelayPaidFallbackAcceptsAChannelUpdate(t *testing.T) {
	rig := newRelayChannelRig(t, 10)
	resp, body, err := rig.post(t, rig.channelHeaders(1, 5, 5))
	if err != nil || resp.StatusCode != http.StatusOK || rig.stub.count() != 1 {
		t.Fatalf("channel-paid relay: status=%v error=%v body=%s destination calls=%d", resp, err, body, rig.stub.count())
	}
	if record, _ := rig.f.store.Get(rig.f.channelID); record.LastSequence != 1 || record.LastAmount != 5 {
		t.Fatalf("channel record after the paid relay = seq %d amount %d, want 1 and 5", record.LastSequence, record.LastAmount)
	}
	// The free allowance (one per identity) is still whole: a plain relay is served.
	if resp, body, err = rig.post(t, nil); err != nil || resp.StatusCode != http.StatusOK || rig.stub.count() != 2 {
		t.Fatalf("free relay after a paid one: status=%v error=%v body=%s", resp, err, body)
	}
}

// With the allowance spent, the 402 offers every method the gate offers, the
// channel among them, not BRC-105 alone.
func TestRelaySpentAllowanceOffersTheGatesMethods(t *testing.T) {
	rig := newRelayChannelRig(t, 10)
	if resp, body, err := rig.post(t, nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("free relay: %v %v %s", resp, err, body)
	}
	_, _, _ = rig.post(t, nil) // the allowance is spent: a 402 the client cannot pay
	offer := rig.seen.challenge()
	if offer.Get(headerChannelAccept) != "1" || offer.Get(headerBRC105Prefix) == "" || offer.Get(headerBRC121Sats) != "5" {
		t.Fatalf("offer headers = %v, want the channel and BRC-105 offers at 5 sats", offer)
	}
	if rig.stub.count() != 1 {
		t.Fatalf("a refused relay reached the destination: calls=%d", rig.stub.count())
	}
}

// A refused channel update is not relayed and gives its destination-host slot
// back, so the honest update that follows is served within the host's limit.
func TestRelayRefusedChannelUpdateReleasesTheHostSlot(t *testing.T) {
	rig := newRelayChannelRig(t, 1)
	// The client cannot pay a 402 that carries no BRC-105 version, so it
	// returns an error; the wire capture holds the 402 the node answered.
	_, _, err := rig.post(t, rig.channelHeaders(1, 5, 9)) // signed for another amount
	refusal := rig.seen.challenge()
	if err == nil || refusal.Get(headerChannelError) != channels.CodeBadSignature || rig.stub.count() != 0 {
		t.Fatalf("bad channel update: error=%v refusal=%v destination calls=%d, want a channel refusal and no relay", err, refusal, rig.stub.count())
	}
	if resp, body, err := rig.post(t, rig.channelHeaders(1, 5, 5)); err != nil || resp.StatusCode != http.StatusOK || rig.stub.count() != 1 {
		t.Fatalf("honest update after the refusal: status=%v error=%v body=%s", resp, err, body)
	}
	// The host's one slot is now used by the paid relay: the next is refused by the host limit.
	if resp, _, err := rig.post(t, rig.channelHeaders(2, 10, 10)); err != nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second paid relay to the same host: status=%v error=%v, want 429", resp, err)
	}
	if record, _ := rig.f.store.Get(rig.f.channelID); record.LastSequence != 1 {
		t.Fatalf("a host-refused relay debited the channel: seq %d", record.LastSequence)
	}
}
