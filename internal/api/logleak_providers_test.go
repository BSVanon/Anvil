package api

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/broadcaster"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGT9GR2ProviderHelpers(t *testing.T) {
	t.Run("raw", func(t *testing.T) {
		for _, variant := range []string{"subject", "mismatch"} {
			t.Run(variant, func(t *testing.T) { logLeakWoCRaw(t, variant) })
		}
	})
	t.Run("arc", func(t *testing.T) {
		s := testlog.For("GT-9/arc")
		capture := testlog.Start(t)
		var calls int
		client := &http.Client{Transport: testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(s.Upstream)), Header: make(http.Header)}, nil
		})}
		arc := &broadcaster.Arc{ApiUrl: "https://broadcast.example.org", Client: client, Verbose: true}
		_, err := arc.ArcBroadcast(t.Context(), transaction.NewTransaction())
		require.Error(t, err)
		require.Equal(t, 1, calls)
		checkLogLeak(t, "GT-9/arc", s.InOutput(capture.Finish()))
	})
	t.Run("wrong proof", func(t *testing.T) {
		for _, variant := range []string{"store error", "negative verdict"} {
			t.Run(variant, func(t *testing.T) { logLeakWrongProof(t, variant) })
		}
	})
	t.Run("lookup SDK", logLeakSDKLookup)
}

func logLeakWoCRaw(t *testing.T, variant string) {
	t.Helper()
	id := "GT-9/raw"
	if variant == "subject" {
		id += "/subject"
	}
	s := testlog.For(id)
	capture := testlog.Start(t)
	locking := &script.Script{script.OpFALSE, script.OpRETURN}
	require.NoError(t, locking.AppendPushData([]byte(s.Upstream)))
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	s.Body = hex.EncodeToString([]byte(s.Upstream))
	if variant == "subject" {
		s.TxID = tx.TxID().String()
	}
	var calls int
	netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Contains(t, r.URL.Path, s.TxID)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tx.Hex())), Header: make(http.Header)}, nil
	}))
	p, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: "https://raw.example.org"}, slog.Default())
	require.NoError(t, err)
	raw, _, err := p.FetchRawTx(t.Context(), s.TxID)
	require.Equal(t, 1, calls)
	if variant == "mismatch" {
		require.ErrorIs(t, err, txsource.ErrMiss)
	} else {
		require.NoError(t, err)
		require.Equal(t, tx.Bytes(), raw)
		require.Contains(t, string(raw), s.Upstream)
	}
	checkLogLeak(t, id, s.InOutput(capture.Finish()))
}

type logLeakHeaderLookup struct {
	spv.HeaderLookup
	err   error
	calls int
}

func (h *logLeakHeaderLookup) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	h.calls++
	return false, h.err
}

func logLeakWrongProof(t *testing.T, variant string) {
	t.Helper()
	caseID := "GT-9/proof"
	if variant == "negative verdict" {
		caseID += "/negative"
	}
	s := testlog.For(caseID)
	raw, id, proof, _ := buildTestBeefTx(t)
	s.TxID = id
	capture := testlog.Start(t)
	var raws, proofs, info int
	netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch {
		case strings.HasSuffix(r.URL.Path, "/hex"):
			raws++
			body = raw
		case strings.HasSuffix(r.URL.Path, "/proof/tsc"):
			proofs++
			body = proof
		case strings.HasSuffix(r.URL.Path, id):
			info++
			body = `{"blockheight":1,"description":"` + s.Upstream + `"}`
		default:
			status, body = http.StatusBadGateway, s.Upstream
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	}))
	const origin = "https://proof.example.org"
	p, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: origin}, slog.Default())
	require.NoError(t, err)
	f := spv.NewProofFetcher(nil, slog.Default())
	f.SetBaseURL(origin)
	f.SetProviders(p)
	node := &logLeakHeaderLookup{}
	want := "merkle root does not match this node's headers at height 1"
	if variant == "store error" {
		node.err = errors.New(s.Upstream)
		want = "header unreadable"
	}
	f.SetHeaderLookup(node)
	_, _, err = f.FetchBEEF(id)
	require.ErrorContains(t, err, want)
	require.Equal(t, 1, raws)
	require.Equal(t, 1, proofs)
	require.Equal(t, 1, info)
	require.Equal(t, 1, node.calls)
	checkLogLeak(t, caseID, s.InOutput(capture.Finish()))
}

type logLeakFailingBody struct{ value string }

func (b logLeakFailingBody) Read([]byte) (int, error) { return 0, errors.New(b.value) }
func (b logLeakFailingBody) Close() error             { return nil }

func logLeakSDKLookup(t *testing.T) {
	s := testlog.For("GT-9/resolver")
	capture := testlog.Start(t)
	var calls atomic.Int32
	netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: logLeakFailingBody{s.Upstream}, Header: make(http.Header)}, nil
	}))
	resolver := lookup.NewLookupResolver(&lookup.LookupResolver{
		Facilitator:   &lookup.HTTPSOverlayLookupFacilitator{Client: netguard.TrustedClient(netguard.TimeoutOptions(0))},
		HostOverrides: map[string][]string{"ls_fixture": {"https://peer.example.org"}},
	})
	_, err := resolver.Query(t.Context(), &lookup.LookupQuestion{Service: "ls_fixture"})
	require.ErrorContains(t, err, "no-successful-responses")
	require.EqualValues(t, 1, calls.Load())
	checkLogLeak(t, "GT-9/resolver", s.InOutput(capture.Finish()))
}
