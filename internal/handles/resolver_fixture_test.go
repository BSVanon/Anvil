package handles

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

type resolveFixture struct {
	t *testing.T
	r *Resolver
	e *evidenceFixture

	req          Request
	view         CandidateView
	candidateErr error
	ready        bool
	hosts        []string
	advert       AdvertChoice
	advertErr    error
	mined        bool
	txs          map[transaction.Outpoint]*transaction.Transaction
	answer       func(string, bool) scriptedWatchAnswer
	selected     func(Request, bool)
	beforeReturn func(context.Context) error
	decisions    atomic.Int32
	offset       atomic.Int64

	mu    sync.Mutex
	calls map[string][]bool
}

func newResolveFixture(t *testing.T) *resolveFixture {
	t.Helper()
	key, _ := ec.PrivateKeyFromBytes([]byte{42})
	f := &resolveFixture{
		t: t, e: newEvidenceFixture(t), ready: true,
		req:   Request{Handle: "fixture", Domain: "handle.example.net", Certifier: hex.EncodeToString(key.PubKey().Compressed()), Purpose: PurposeDisplay},
		hosts: []string{"http://127.0.0.1", "https://messages.example.net/inbox"},
		txs:   make(map[transaction.Outpoint]*transaction.Transaction),
		calls: make(map[string][]bool),
	}
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		require.Empty(t, log.String())
	})
	f.answer = func(string, bool) scriptedWatchAnswer { return f.e.unspent() }
	return f
}

func (f *resolveFixture) config() Config {
	return Config{
		Settings: Settings{RevocationMaxAge: 300 * time.Second, CheckTimeout: time.Second},
		BeginIdentityReadinessClaim: func() func() bool {
			f.decisions.Add(1)
			return func() bool { return f.ready }
		},
		Snapshots: f, Headers: f,
		NewWatcher: func(slots chan struct{}) (RevocationWatcher, error) {
			require.Equal(f.t, maxChildCalls, cap(slots))
			return f, nil
		},
		Spender: evidenceLookup(func(ctx context.Context, id string) (*transaction.Transaction, uint32, error) {
			height := uint32(spendwatch.UnminedTransactionHeight)
			if f.mined {
				height = f.e.tx.MerklePath.BlockHeight
			}
			return f.e.tx, height, nil
		}),
		ReadFocus: func(ctx context.Context, snap DecisionSnapshot, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
			if s, ok := snap.(resolveSnapshot); !ok || s.owner != f || s.candidateRead.Load() != 1 ||
				!provenance.IsPublicRequest(ctx) || topic != topics.IdentityTopicName ||
				opts != (storage.FocusOptions{Public: true, WithTx: true, MaxBEEF: 1 << 20}) {
				f.t.Error("unexpected focus read")
			}
			return storage.Focus{Class: storage.Live, Tx: f.txs[*op]}, nil
		},
		Hooks: Hooks{
			Now:          func() time.Time { return f.e.now.Add(time.Duration(f.offset.Load())) },
			WorkSelected: f.selected,
			BeforeReturn: f.beforeReturn,
		},
	}
}

func (f *resolveFixture) row(subject, seed byte, competitor bool, rev transaction.Outpoint) string {
	f.t.Helper()
	if competitor {
		return f.rowWithField(subject, seed, rev, "profile", true)
	}
	return f.rowWithField(subject, seed, rev, "", false)
}

func (f *resolveFixture) rowWithField(subject, seed byte, rev transaction.Outpoint, extra wallet.CertificateFieldNameUnder50Bytes, revealExtra bool) string {
	t := f.t
	t.Helper()
	ctx := t.Context()
	subjectKey, _ := ec.PrivateKeyFromBytes([]byte{subject})
	certifier, _ := ec.PrivateKeyFromBytes([]byte{42})
	sw, err := wallet.NewCompletedProtoWallet(subjectKey)
	require.NoError(t, err)
	cw, err := wallet.NewCompletedProtoWallet(certifier)
	require.NoError(t, err)
	issuer := wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: certifier.PubKey()}
	anyone := wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}
	fields := map[wallet.CertificateFieldNameUnder50Bytes]string{"handle": "Fixture", "domain": "HANDLE.EXAMPLE.NET"}
	names := []wallet.CertificateFieldNameUnder50Bytes{"handle", "domain"}
	if extra != "" {
		fields[extra] = "fixture"
	}
	if revealExtra {
		names = append(names, extra)
	}
	encrypted, err := certificates.CreateCertificateFields(ctx, sw.ProtoWallet, issuer, fields, false, "")
	require.NoError(t, err)
	cert := &certificates.Certificate{
		Type: CertificateType, SerialNumber: wallet.StringBase64(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32))),
		Subject: *subjectKey.PubKey(), Certifier: *certifier.PubKey(), RevocationOutpoint: &rev, Fields: encrypted.CertificateFields,
	}
	require.NoError(t, cert.Sign(ctx, cw))
	keys, err := certificates.CreateKeyringForVerifier(ctx, sw.ProtoWallet, issuer, anyone, cert.Fields, names,
		encrypted.MasterKeyring, cert.SerialNumber, false, "")
	require.NoError(t, err)
	body, err := json.Marshal(certificates.NewVerifiableCertificate(cert, keys))
	require.NoError(t, err)
	pd := pushdrop.PushDrop{Wallet: sw}
	lock, err := pd.Lock(ctx, [][]byte{body}, wallet.Protocol{Protocol: "identity", SecurityLevel: wallet.SecurityLevelEveryApp},
		"1", anyone, true, true, pushdrop.LockBefore)
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
	op := transaction.Outpoint{Txid: *tx.TxID()}
	f.txs[op] = tx
	f.view.Rows = append(f.view.Rows, CandidateRow{Outpoint: op, Subject: hex.EncodeToString(subjectKey.PubKey().Compressed())})
	return rev.String()
}

func point(seed byte) transaction.Outpoint {
	return transaction.Outpoint{Txid: chainhash.Hash{seed}, Index: 1}
}

func (f *resolveFixture) TipRef() (headers.TipRef, error) { return f.e.tip, nil }
func (f *resolveFixture) HeaderAtHeightRef(h uint32) ([]byte, headers.TipRef, error) {
	return f.e.reader.headers.HeaderAtHeightRef(h)
}

type resolveSnapshot struct {
	owner         *resolveFixture
	view          CandidateView
	advert        AdvertChoice
	candidateRead *atomic.Int32
}

func (f *resolveFixture) GetSnapshot() (DecisionSnapshot, error) {
	view := f.view
	if len(view.Rows) > MaxCandidateRows {
		view.Rows, view.Overflow = view.Rows[:MaxCandidateRows], true
	}
	advert := f.advert
	for i, host := range f.hosts {
		if selected, ok := SelectMessageBoxHost([]string{host}); ok {
			advert.Host, advert.Outpoint = selected, point(byte(i+1))
			break
		}
	}
	return resolveSnapshot{f, view, advert, new(atomic.Int32)}, nil
}
func (s resolveSnapshot) Candidates(ctx context.Context, _ Request) (CandidateView, error) {
	if !provenance.IsPublicRequest(ctx) {
		s.owner.t.Error("candidate read lacks public requester")
	}
	s.candidateRead.Add(1)
	return s.view, s.owner.candidateErr
}
func (s resolveSnapshot) SelectAdvert(ctx context.Context, _ string) (AdvertChoice, error) {
	if !provenance.IsPublicRequest(ctx) {
		s.owner.t.Error("advert read lacks public requester")
	}
	return s.advert, s.owner.advertErr
}
func (resolveSnapshot) PublicAdmissionSeq(string) (uint64, error) { return 0, nil }
func (resolveSnapshot) Release()                                  {}

func (f *resolveFixture) CheckDetailed(ctx context.Context, key string) (spendwatch.DetailedResult, error) {
	return f.check(ctx, key, false)
}
func (f *resolveFixture) CheckDetailedFresh(ctx context.Context, key string) (spendwatch.DetailedResult, error) {
	return f.check(ctx, key, true)
}
func (f *resolveFixture) check(ctx context.Context, key string, fresh bool) (spendwatch.DetailedResult, error) {
	if !provenance.IsPublicRequest(ctx) || !logquiet.Quiet(ctx) {
		f.t.Error("watcher context lacks public or quiet marker")
	}
	f.mu.Lock()
	f.calls[key] = append(f.calls[key], fresh)
	f.mu.Unlock()
	answer := f.answer(key, fresh)
	return answer.result, answer.err
}

func (f *resolveFixture) start() {
	var err error
	f.r, err = New(f.config())
	require.NoError(f.t, err)
}

func (f *resolveFixture) resolve(want Reason) Result {
	f.t.Helper()
	if f.r == nil {
		f.start()
	}
	result, err := f.r.Resolve(f.t.Context(), f.req)
	require.NoError(f.t, err)
	if want != "" {
		require.Equal(f.t, unavailable(want), result)
	} else {
		require.Equal(f.t, OutcomeFound, result.Outcome, "reason %s", result.Reason)
		require.Empty(f.t, result.Reason)
		require.NotNil(f.t, result.Binding)
	}
	return result
}
