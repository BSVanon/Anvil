package main

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

var errSeedRevoke = errors.New("seed wallet: revoke recorded")

var seedNonce atomic.Uint32

// seedWallet signs for real (BRC-42 keys) and funds an advert mint by wrapping
// its outputs in an input-less transaction. A revoke (any action with inputs)
// is recorded and refused, so a test sees exactly which outpoints would be
// spent.
type seedWallet struct {
	wallet.Interface
	pw      *wallet.Wallet
	revokes *[][]transaction.Outpoint
}

func (w seedWallet) GetPublicKey(ctx context.Context, args wallet.GetPublicKeyArgs, o string) (*wallet.GetPublicKeyResult, error) {
	return w.pw.GetPublicKey(ctx, args, o)
}

func (w seedWallet) CreateSignature(ctx context.Context, args wallet.CreateSignatureArgs, o string) (*wallet.CreateSignatureResult, error) {
	return w.pw.CreateSignature(ctx, args, o)
}

func (w seedWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	if len(args.Inputs) > 0 {
		spent := make([]transaction.Outpoint, 0, len(args.Inputs))
		for _, in := range args.Inputs {
			spent = append(spent, in.Outpoint)
		}
		*w.revokes = append(*w.revokes, spent)
		return nil, errSeedRevoke
	}
	tx := transaction.NewTransaction()
	for _, out := range args.Outputs {
		ls := script.Script(out.LockingScript)
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &ls, Satoshis: out.Satoshis})
	}
	// A unique trailing output keeps two mints of the same advert distinct.
	nonce := script.Script{0x6a, 0x04, byte(seedNonce.Add(1)), 0, 0, 0}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &nonce})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	b, err := beef.Bytes()
	if err != nil {
		return nil, err
	}
	return &wallet.CreateActionResult{Tx: b}, nil
}

// advertSeed admits adverts through the real library lookup services, so the
// stored records are in the library's own form.
type advertSeed struct {
	t          *testing.T
	store      *anvilstorage.Storage
	db         *leveldb.DB
	dbPath     string
	ship       *federation.SHIPStorage
	slap       *federation.SLAPStorage
	shipLookup engine.LookupService
	slapLookup engine.LookupService
}

func newAdvertSeed(t *testing.T) *advertSeed {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "overlay")
	db, err := leveldb.OpenFile(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	s := &advertSeed{t: t, store: store, db: db, dbPath: dbPath, ship: federation.NewSHIPStorage(db), slap: federation.NewSLAPStorage(db)}
	s.shipLookup, s.slapLookup = ship.NewLookupService(s.ship), slap.NewLookupService(s.slap)
	return s
}

// node is one advertiser identity at one domain over the shared storage.
func (s *advertSeed) node(domain string, revokes *[][]transaction.Outpoint) *federation.Advertiser {
	s.t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		s.t.Fatal(err)
	}
	return s.nodeWithKey(domain, key, revokes)
}

func (s *advertSeed) nodeWithKey(domain string, key *ec.PrivateKey, revokes *[][]transaction.Outpoint) *federation.Advertiser {
	s.t.Helper()
	pw, err := wallet.NewWallet(key)
	if err != nil {
		s.t.Fatal(err)
	}
	return federation.NewAdvertiser(seedWallet{pw: pw, revokes: revokes}, domain, s.ship, s.slap, s.store)
}

// mint creates and admits one advert, returning its outpoint.
func (s *advertSeed) mint(adv *federation.Advertiser, protocol overlay.Protocol, name string) transaction.Outpoint {
	s.t.Helper()
	time.Sleep(2 * time.Millisecond) // distinct record times
	tagged, err := adv.CreateAdvertisements([]*oa.AdvertisementData{{Protocol: protocol, TopicOrServiceName: name}})
	if err != nil {
		s.t.Fatal(err)
	}
	beef, tx, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil {
		s.t.Fatal(err)
	}
	txid := tx.TxID()
	topic, lookup := "tm_ship", s.shipLookup
	if protocol == overlay.ProtocolSLAP {
		topic, lookup = "tm_slap", s.slapLookup
	}
	ctx := context.Background()
	ingress := provenance.WithIngress(ctx, provenance.IngressMember)
	if err := s.store.InsertOutputs(ingress, topic, txid, []uint32{0}, nil, beef, nil); err != nil {
		s.t.Fatal(err)
	}
	if err := lookup.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{Topic: topic, OutputIndex: 0, AtomicBEEF: tagged.Beef}); err != nil {
		s.t.Fatal(err)
	}
	return transaction.Outpoint{Txid: *txid, Index: 0}
}

// stubTopic and stubService only need to be present in an engine's registry.
type stubTopic struct{ engine.TopicManager }

func (stubTopic) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

type stubService struct{ engine.LookupService }

func (stubService) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

func seedEngine(adv *federation.Advertiser, domain string, topics, services []string) *engine.Engine {
	cfg := &engine.Config{HostingURL: domain, Advertiser: adv, Managers: map[string]engine.TopicManager{}, LookupServices: map[string]engine.LookupService{}}
	for _, name := range topics {
		cfg.Managers[name] = stubTopic{}
	}
	for _, name := range services {
		cfg.LookupServices[name] = stubService{}
	}
	return engine.NewEngine(cfg)
}
