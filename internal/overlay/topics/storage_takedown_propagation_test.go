package topics_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// newUHRPPropagationPair is the shared two-host RV harness. Both the generic
// pure-revocation test and the storage takedown acceptance use the same SHIP
// discovery and propagation path.
func newUHRPPropagationPair(t *testing.T) (*engine.Engine, *engine.Engine) {
	t.Helper()
	firstHost := newTestEngine(t)
	secondHost := newTestEngine(t)
	mux := http.NewServeMux()
	v3engine.NewHandlers(secondHost).Register(mux, nil)
	secondServer := httptest.NewServer(mux)
	t.Cleanup(secondServer.Close)
	shipBeef := shipAdvertisementBEEF(t, secondServer.URL)
	var slapBeef []byte
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lookup" {
			http.NotFound(w, r)
			return
		}
		var question lookup.LookupQuestion
		if err := json.NewDecoder(r.Body).Decode(&question); err != nil {
			http.Error(w, "invalid lookup question", http.StatusBadRequest)
			return
		}
		var beef []byte
		switch question.Service {
		case "ls_slap":
			beef = slapBeef
		case "ls_ship":
			beef = shipBeef
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(&lookup.LookupAnswer{
			Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{{Beef: beef, OutputIndex: 0}},
		})
	}))
	t.Cleanup(tracker.Close)
	slapBeef = slapAdvertisementBEEF(t, tracker.URL)
	firstHost.Advertiser = propagationAdvertiser{}
	firstHost.SLAPTrackers = []string{tracker.URL}
	return firstHost, secondHost
}

type takedownActionWallet struct {
	wallet.Interface
	t            *testing.T
	mu           sync.Mutex
	output       *wallet.Output
	beef         []byte
	pending      *transaction.Transaction
	action       *wallet.Action
	labels       []string
	source       *wallet.Output
	sourceBEEF   []byte
	networkCalls int
}

func (w *takedownActionWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(args.Inputs) == 0 && len(args.Outputs) == 0 && args.Options != nil && len(args.Options.SendWith) == 1 {
		if w.action == nil || !w.action.Txid.IsEqual(&args.Options.SendWith[0]) {
			return nil, errors.New("sendWith action is missing")
		}
		if w.action.Status == wallet.ActionStatusNoSend {
			w.action.Status = wallet.ActionStatusUnproven
			w.networkCalls++
		}
		return &wallet.CreateActionResult{SendWithResults: []wallet.SendWithResult{{
			Txid: args.Options.SendWith[0], Status: wallet.ActionResultStatusUnproven,
		}}}, nil
	}
	if len(args.Inputs) == 0 {
		if len(args.Outputs) != 1 {
			return nil, errors.New("mint needs one output")
		}
		lock := script.NewFromBytes(args.Outputs[0].LockingScript)
		tx := overlaytest.SpendingTx(w.t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: args.Outputs[0].Satoshis})
		beef, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			return nil, err
		}
		body, err := beef.Bytes()
		if err != nil {
			return nil, err
		}
		outpoint := transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
		w.output = &wallet.Output{
			Satoshis: args.Outputs[0].Satoshis, LockingScript: append([]byte(nil), args.Outputs[0].LockingScript...),
			Spendable: true, Tags: append([]string(nil), args.Outputs[0].Tags...), Outpoint: outpoint,
		}
		w.beef = append([]byte(nil), body...)
		w.networkCalls++
		return &wallet.CreateActionResult{Tx: body, Txid: *tx.TxID()}, nil
	}
	parsed, err := transaction.NewBeefFromBytes(args.InputBEEF)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	for _, input := range args.Inputs {
		txid := input.Outpoint.Txid
		tx.AddInput(&transaction.TransactionInput{
			SourceTXID: &txid, SourceTxOutIndex: input.Outpoint.Index,
			SourceTransaction: parsed.FindTransactionByHash(&txid), SequenceNumber: transaction.DefaultSequenceNumber,
		})
	}
	payout := script.Script{script.OpTRUE}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &payout})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	body, err := beef.Bytes()
	if err != nil {
		return nil, err
	}
	w.pending = tx
	w.labels = append([]string(nil), args.Labels...)
	w.action = &wallet.Action{
		Txid: *tx.TxID(), Status: wallet.ActionStatusUnsigned,
		Labels: append([]string(nil), args.Labels...),
		Inputs: []wallet.ActionInput{{SourceOutpoint: args.Inputs[0].Outpoint}},
	}
	return &wallet.CreateActionResult{SignableTransaction: &wallet.SignableTransaction{Tx: body, Reference: []byte("revoke")}}, nil
}

func (w *takedownActionWallet) ListActions(_ context.Context, args wallet.ListActionsArgs, _ string) (*wallet.ListActionsResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	result := &wallet.ListActionsResult{}
	if w.action != nil && tagsContainAll(w.action.Labels, args.Labels) {
		result.Actions = []wallet.Action{*w.action}
		result.TotalActions = 1
	}
	return result, nil
}

func (w *takedownActionWallet) AbortAction(_ context.Context, args wallet.AbortActionArgs, _ string) (*wallet.AbortActionResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// The toolbox aborts by the CreateAction reference or by txid; accept both.
	ref := string(args.Reference)
	if w.action == nil || (ref != w.action.Txid.String() && ref != "revoke") {
		return nil, errors.New("abort action is missing")
	}
	if w.source != nil {
		output := *w.source
		w.output = &output
		w.beef = append([]byte(nil), w.sourceBEEF...)
	}
	w.pending, w.action, w.source, w.sourceBEEF = nil, nil, nil, nil
	return &wallet.AbortActionResult{Aborted: true}, nil
}

func (w *takedownActionWallet) SignAction(_ context.Context, args wallet.SignActionArgs, _ string) (*wallet.SignActionResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil {
		return nil, errors.New("no pending revocation")
	}
	for index, spend := range args.Spends {
		unlock := script.Script(spend.UnlockingScript)
		w.pending.Inputs[index].UnlockingScript = &unlock
	}
	beef, err := transaction.NewBeefFromTransaction(w.pending)
	if err != nil {
		return nil, err
	}
	body, err := beef.Bytes()
	if err != nil {
		return nil, err
	}
	txid := *w.pending.TxID()
	if w.output != nil {
		output := *w.output
		w.source = &output
		w.sourceBEEF = append([]byte(nil), w.beef...)
	}
	status := wallet.ActionStatusUnproven
	if args.Options != nil && args.Options.NoSend != nil && *args.Options.NoSend {
		status = wallet.ActionStatusNoSend
	} else {
		w.networkCalls++
	}
	w.action = &wallet.Action{
		Txid: txid, Status: status, Labels: append([]string(nil), w.labels...),
		Inputs: []wallet.ActionInput{{SourceOutpoint: transaction.Outpoint{Txid: *w.pending.Inputs[0].SourceTXID, Index: w.pending.Inputs[0].SourceTxOutIndex}}},
	}
	w.pending, w.output, w.beef = nil, nil, nil
	return &wallet.SignActionResult{Tx: body, Txid: txid}, nil
}

func (w *takedownActionWallet) ListOutputs(ctx context.Context, args wallet.ListOutputsArgs, originator string) (*wallet.ListOutputsResult, error) {
	if args.Basket != "uhrp advertisements" {
		return w.Interface.ListOutputs(ctx, args, originator)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	result := &wallet.ListOutputsResult{}
	if w.output != nil && tagsContainAll(w.output.Tags, args.Tags) {
		output := *w.output
		result.Outputs = []wallet.Output{output}
		result.TotalOutputs = 1
		result.BEEF = append([]byte(nil), w.beef...)
	}
	return result, nil
}

func tagsContainAll(have, want []string) bool {
	for _, query := range want {
		found := false
		for _, tag := range have {
			found = found || tag == query
		}
		if !found {
			return false
		}
	}
	return true
}

func TestStorageTakedownRevocationLeavesSecondHostLookup(t *testing.T) {
	testStorageTakedownPropagation(t, "")
}

func TestStorageTakedownCrashTransitionsLeaveSecondHostLookup(t *testing.T) {
	for _, point := range []string{
		filestorage.TakedownAfterMarker,
		filestorage.TakedownAfterCreateAction,
		filestorage.TakedownAfterSignAction,
		filestorage.TakedownAfterBEEFWrite,
		filestorage.TakedownAfterSubmit,
		filestorage.TakedownAfterUnlink,
	} {
		t.Run(point, func(t *testing.T) { testStorageTakedownPropagation(t, point) })
	}
}

func testStorageTakedownPropagation(t *testing.T, crashPoint string) {
	t.Helper()
	ctx := context.Background()
	firstHost, secondHost := newUHRPPropagationPair(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	private, err := wallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	actionWallet := &takedownActionWallet{Interface: private, t: t}
	root := t.TempDir()
	crashed := false
	opts := filestorage.Options{
		Dir: filepath.Join(root, filestorage.DirName), Enabled: true, MaxBytes: 1 << 20, MaxObjectBytes: 1 << 20,
		MinRetentionMinutes: 1, MaxRetentionMinutes: 600, MinFreeBytes: 0,
		FreeBytes: func(string) (int64, error) { return 1 << 30, nil },
		TakedownFailpoint: func(point string) error {
			if point == crashPoint && !crashed {
				crashed = true
				return errors.New("simulated takedown crash")
			}
			return nil
		},
	}
	store, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if store != nil {
			_ = store.Close()
		}
	})
	content := []byte("propagated storage deletion")
	reservation, err := store.Reserve(int64(len(content)), 60, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := store.Put(reservation.ID, bytes.NewReader(content), filestorage.PutMeta{RetentionMinutes: 60})
	if err != nil {
		t.Fatal(err)
	}
	submit := filestorage.SubmitAdvert(func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		_, err := firstHost.Submit(ctx, tagged, engine.SubmitModeCurrent, nil)
		return err
	})
	advertiser := filestorage.NewAdvertiser(actionWallet, "https://storage.example", submit)
	if _, err := store.AdvertiseObject(ctx, advertiser, obj.ID); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(content)
	query, _ := json.Marshal(topics.UHRPLookupQuery{ContentHash: hex.EncodeToString(hash[:])})
	question := &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query}
	if answer, err := secondHost.Lookup(ctx, question); err != nil || len(answer.Outputs) != 1 {
		t.Fatalf("second host before delete = %+v, %v", answer, err)
	}
	takedownErr := store.TakedownObject(ctx, advertiser, obj.ID)
	if crashPoint == "" {
		if takedownErr != nil {
			t.Fatal(takedownErr)
		}
	} else {
		if takedownErr == nil || !crashed {
			t.Fatalf("crash at %q = %v, crashed=%v", crashPoint, takedownErr, crashed)
		}
		opts = store.Options()
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store, err = filestorage.Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RetryAdvertisements(ctx, advertiser); err != nil {
			t.Fatalf("resume %q: %v", crashPoint, err)
		}
	}
	srv := api.NewServer(api.ServerConfig{})
	t.Cleanup(srv.Close)
	srv.SetStorage(store, store.Options())
	request := httptest.NewRequest(http.MethodGet, "/cdn/"+obj.ID, nil)
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("CDN after delete = %d, want 404", recorder.Code)
	}
	if answer, err := secondHost.Lookup(ctx, question); err != nil || len(answer.Outputs) != 0 {
		t.Fatalf("second host after delete = %+v, %v", answer, err)
	}
	actionWallet.mu.Lock()
	networkCalls := actionWallet.networkCalls
	actionWallet.mu.Unlock()
	if networkCalls != 2 {
		t.Fatalf("wallet network actions = %d, want mint + one revocation", networkCalls)
	}
}
