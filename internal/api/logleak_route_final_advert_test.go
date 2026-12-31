package api

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

type logLeakAdvertWallet struct {
	wallet.Interface
	err   error
	reads int
}

func (w *logLeakAdvertWallet) GetPublicKey(ctx context.Context, args wallet.GetPublicKeyArgs, origin string) (*wallet.GetPublicKeyResult, error) {
	w.reads++
	if w.err != nil {
		return nil, w.err
	}
	return w.Interface.GetPublicKey(ctx, args, origin)
}

func logLeakAdvertRevoke() logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		dir := t.TempDir()
		db, err := leveldb.OpenFile(t.TempDir(), nil)
		require.NoError(t, err)
		defer db.Close()
		key, identity, base := newKeyWallet(t)
		w := &logLeakAdvertWallet{Interface: base}
		c.s.RegisterExact("advert owner", identity)
		shipStore, outputs := federation.NewSHIPStorage(db), storage.New(db)
		domain := "https://" + c.s.Path + ".example.org"
		adv := federation.NewAdvertiser(w, domain, shipStore, federation.NewSLAPStorage(db), outputs)
		srv := NewServer(ServerConfig{AuthToken: c.s.Form, Admin: AdminConfig{Advertisements: &AdminAdvertisements{
			Advertiser: adv, DataDir: dir, Poster: nodepost.Open(dir, 0, nodepost.Dependencies{}),
			Submit: func(context.Context, overlay.TaggedBEEF) error {
				t.Error("dry-run advert revocation submitted a transaction")
				return errors.New(c.s.Upstream)
			},
		}}})
		defer srv.Close()
		_, other, _ := newKeyWallet(t)
		c.s.RegisterExact("decoy advert owner", other)
		require.NoError(t, shipStore.StoreSHIPRecord(t.Context(), c.s.TxID, 0, other, domain, c.s.Query))
		var outpoint, topic string
		c.freshWrite = func(fresh string) {
			topic = c.s.Query + "-" + fresh
			pd := pushdrop.PushDrop{Wallet: base}
			lock, err := pd.Lock(t.Context(),
				[][]byte{[]byte(overlay.ProtocolSHIP), key.PubKey().Compressed(), []byte(domain), []byte(topic)},
				wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(overlay.ProtocolSHIP.ID())},
				"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
			require.NoError(t, err)
			tx := overlaytest.FundingTx()
			tx.Outputs[0].LockingScript = lock
			tx.MerklePath.Path[0][0].Hash = tx.TxID()
			beef, err := tx.BEEF()
			require.NoError(t, err)
			id := tx.TxID()
			op := transaction.Outpoint{Txid: *id}
			outpoint = op.String()
			c.s.RegisterExact("advert transaction ID", id.String())
			c.s.RegisterExact("advert outpoint", outpoint)
			c.s.RegisterExact("advert script", lock.String())
			c.s.RegisterExact("advert BEEF", hex.EncodeToString(beef))
			c.s.RegisterExact("advert transaction", tx.Hex())
			parsed, err := transaction.NewBeefFromBytes(beef)
			require.NoError(t, err)
			require.NoError(t, outputs.InsertOutputs(t.Context(), "tm_ship", id, []uint32{0}, nil, parsed, nil))
			require.NoError(t, shipStore.StoreSHIPRecord(t.Context(), hex.EncodeToString(id[:]), 0, identity, domain, topic))
			stored, err := outputs.FindOutput(t.Context(), &op, nil, nil, true)
			require.NoError(t, err)
			require.NotNil(t, stored.Beef)
			require.NotNil(t, stored.Beef.FindTransactionByHash(id))
			ad, err := federation.ParseAdvertisement(lock)
			require.NoError(t, err)
			require.Equal(t, identity, ad.IdentityKey)
			require.Equal(t, domain, ad.Domain)
			require.Equal(t, topic, ad.TopicOrService)
		}
		c.freshWrite.beforeRequest()
		if !success {
			w.err = errors.New(c.s.Upstream)
		}
		answer := c.request(srv, nil, http.MethodPost, "/admin/adverts/revoke",
			fmt.Sprintf(`{"dry_run":true,"outpoints":[%q]}`, outpoint), logLeakOperatorHeaders(c.s, "application/json"))
		require.Equal(t, 1, w.reads)
		if !success {
			logLeakFinalRefusal(c, answer, logLeakCodedError(503, "ERR_ADVERT_UNAVAILABLE", "ERR_ADVERT_UNAVAILABLE"), brc31Headers.header(false))
			return 0
		}
		fee, err := federation.EstimateAdvertisementRevokeFee(1)
		require.NoError(t, err)
		want := fmt.Sprintf(`{"selection":[{"protocol":"SHIP","topic_or_service":%q,"domain":%q,"outpoint":%q,"state":"current"}],"fee_satoshis":%d}`, topic, domain, outpoint, fee)
		logLeakFinalSuccess(c, answer, http.StatusOK, want)
		return w.reads
	})
}
