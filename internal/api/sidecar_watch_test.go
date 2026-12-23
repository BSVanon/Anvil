package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/bsv-blockchain/go-sdk/script"
	p2phash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

// watchTestAddress is the i-th distinct valid mainnet P2PKH address.
func watchTestAddress(t *testing.T, i int) string {
	t.Helper()
	hash := make([]byte, 20)
	hash[0], hash[1] = byte(i>>8), byte(i)
	hash[19] = 0x42
	address, err := script.NewAddressFromPublicKeyHash(hash, true)
	require.NoError(t, err)
	return address.AddressString
}

func watchBody(addresses ...string) []byte {
	raw, _ := json.Marshal(map[string][]string{"addresses": addresses})
	return raw
}

func watchServer(t *testing.T) (*Server, *mempool.Watcher) {
	t.Helper()
	watcher := mempool.NewWatcher(nil, slog.Default())
	srv := NewServer(ServerConfig{Watcher: watcher, AuthToken: "operator-token"})
	t.Cleanup(srv.Close)
	return srv, watcher
}

func operatorWatchCall(srv *Server, method string, body []byte, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/mempool/watch", bytes.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	return w
}

func TestWatchScopeAddRemoveAndCap(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "watcher", []string{"watch"}, nil)
	one, two := watchTestAddress(t, 1), watchTestAddress(t, 2)

	reply := f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(one, two, one))
	require.Equal(t, http.StatusOK, reply.status, reply.body)
	require.JSONEq(t, `{"added":2,"watching":2}`, reply.body)
	require.True(t, watcher.Has(one))
	require.True(t, watcher.Has(two))

	reply = f.call(t, caller, http.MethodDelete, "/mempool/watch", watchBody(one, watchTestAddress(t, 9)))
	require.Equal(t, http.StatusOK, reply.status, reply.body)
	require.JSONEq(t, `{"removed":1,"watching":1}`, reply.body)
	require.False(t, watcher.Has(one))
	require.True(t, watcher.Has(two))

	// Fill the entry to its cap, then one address more is refused whole.
	var fill []string
	for i := 100; len(fill) < maxSidecarWatchAddresses-1; i++ {
		fill = append(fill, watchTestAddress(t, i))
	}
	reply = f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(fill...))
	require.Equal(t, http.StatusOK, reply.status, reply.body)
	require.JSONEq(t, fmt.Sprintf(`{"added":%d,"watching":%d}`, len(fill), maxSidecarWatchAddresses), reply.body)
	before := watcher.Count()
	extra, extra2 := watchTestAddress(t, 5000), watchTestAddress(t, 5001)
	reply = f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(extra))
	require.Equal(t, http.StatusUnprocessableEntity, reply.status, reply.body)
	require.Contains(t, reply.body, `"code":"ERR_SIDECAR_WATCH_LIMIT"`)
	reply = f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(fill[0], extra2))
	require.Equal(t, http.StatusUnprocessableEntity, reply.status, reply.body) // nothing of a refused request is added
	require.Equal(t, before, watcher.Count())
	require.False(t, watcher.Has(extra2))
	// Addresses already held do not count twice, and a removal frees room.
	reply = f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(fill[0], two))
	require.Equal(t, http.StatusOK, reply.status, reply.body)
	require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodDelete, "/mempool/watch", watchBody(fill[0])).status)
	require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(extra)).status)

	// A bad request is refused with a fixed code and adds nothing.
	for _, body := range [][]byte{[]byte(`not json`), watchBody(), watchBody("not-an-address"), watchBody(watchTestAddress(t, 7000), "x")} {
		reply = f.call(t, caller, http.MethodPost, "/mempool/watch", body)
		require.Equal(t, http.StatusBadRequest, reply.status, reply.body)
		require.Contains(t, reply.body, `"code":"ERR_SIDECAR_WATCH_REQUEST"`)
		require.NotContains(t, reply.body, "not-an-address")
	}
	require.False(t, watcher.Has(watchTestAddress(t, 7000)))
}

func TestWatchScopeLeavesOperatorWatchesAlone(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	first := f.add(t, "first", []string{"watch"}, nil)
	second := f.add(t, "second", []string{"watch"}, nil)
	own, shared, mine := watchTestAddress(t, 1), watchTestAddress(t, 2), watchTestAddress(t, 3)
	require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodPost, watchBody(own), "operator-token").Code)

	// The operator's address is the side-car's claim too, and removing the
	// claim leaves the operator's watch alone.
	reply := f.call(t, first, http.MethodPost, "/mempool/watch", watchBody(own, mine))
	require.JSONEq(t, `{"added":2,"watching":2}`, reply.body)
	reply = f.call(t, first, http.MethodDelete, "/mempool/watch", watchBody(own))
	require.JSONEq(t, `{"removed":1,"watching":1}`, reply.body)
	require.True(t, watcher.Has(own))

	// An entry removes only what it claimed; an address both claimed stays
	// until both end their claims.
	require.Equal(t, http.StatusOK, f.call(t, first, http.MethodPost, "/mempool/watch", watchBody(shared)).status)
	require.Equal(t, http.StatusOK, f.call(t, second, http.MethodPost, "/mempool/watch", watchBody(shared)).status)
	reply = f.call(t, second, http.MethodDelete, "/mempool/watch", watchBody(mine))
	require.JSONEq(t, `{"removed":0,"watching":1}`, reply.body)
	require.True(t, watcher.Has(mine))
	f.call(t, first, http.MethodDelete, "/mempool/watch", watchBody(shared))
	require.True(t, watcher.Has(shared))
	f.call(t, second, http.MethodDelete, "/mempool/watch", watchBody(shared))
	require.False(t, watcher.Has(shared))

	// The operator's own routes and their answers are unchanged.
	require.Equal(t, http.StatusUnauthorized, operatorWatchCall(srv, http.MethodPost, watchBody(own), "").Code)
	require.Equal(t, "{\"error\":\"unauthorized\"}\n", operatorWatchCall(srv, http.MethodDelete, watchBody(own), "wrong").Body.String())
	w := operatorWatchCall(srv, http.MethodPost, watchBody(shared, "bad"), "operator-token")
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"added":1,"errors":["invalid address \"bad\"`)
	require.True(t, watcher.Has(shared))
	// An address the operator also added is kept when the side-car lets go.
	require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodPost, watchBody(mine), "operator-token").Code)
	reply = f.call(t, first, http.MethodDelete, "/mempool/watch", watchBody(mine))
	require.JSONEq(t, `{"removed":1,"watching":0}`, reply.body)
	require.True(t, watcher.Has(mine))
}

func TestWatchRoutesRefuseWithoutTheScope(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	address := watchTestAddress(t, 1)
	others := f.add(t, "others", []string{"publish", "broadcast", "private_read", "admin_read", "admin_write"}, []string{"watch.tx"})
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		requireScopedDenial(t, f.call(t, others, method, "/mempool/watch", watchBody(address)))
	}
	require.False(t, watcher.Has(address))
	// The scope grants these two routes only.
	watcherOnly := f.add(t, "watch-only", []string{"watch"}, nil)
	for _, route := range [][2]string{{http.MethodGet, "/mempool/watch"}, {http.MethodGet, "/mempool/watch/history"},
		{http.MethodGet, "/admin/node"}, {http.MethodPost, "/data"}} {
		require.Equal(t, http.StatusUnauthorized, f.call(t, watcherOnly, route[0], route[1], nil).status, route[1])
	}
}

func TestWatchScopeAddressReachesWatchTxEvents(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	watcher.SetSidecarEvents(f.control.Journal().RecordWatch)
	adder := f.add(t, "adder", []string{"watch"}, nil)
	reader := f.add(t, "reader", nil, []string{"watch.tx"})
	address := watchTestAddress(t, 11)

	tx := func(address string, sats int64) (p2phash.Hash, []byte) {
		parsed, err := script.NewAddressFromString(address)
		require.NoError(t, err)
		locking := append(append([]byte{0x76, 0xa9, 0x14}, parsed.PublicKeyHash...), 0x88, 0xac)
		msg := wire.NewMsgTx(1)
		msg.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&p2phash.Hash{}, 0), nil))
		msg.AddTxOut(wire.NewTxOut(sats, locking))
		var raw bytes.Buffer
		require.NoError(t, msg.Serialize(&raw))
		return msg.TxHash(), raw.Bytes()
	}
	// Before the side-car adds it, the address makes no event.
	beforeHash, beforeRaw := tx(address, 400)
	watcher.CheckTx(beforeHash, beforeRaw)
	require.Equal(t, http.StatusOK, f.call(t, adder, http.MethodPost, "/mempool/watch", watchBody(address)).status)
	afterHash, afterRaw := tx(address, 500)
	watcher.CheckTx(afterHash, afterRaw)

	var seen []string
	require.Eventually(t, func() bool {
		reply := f.call(t, reader, http.MethodGet, "/sidecar/v1/events?families=watch.tx&wait=1", nil)
		if reply.status != http.StatusOK {
			return false
		}
		var page struct {
			Events []struct {
				Family string          `json:"family"`
				Data   json.RawMessage `json:"data"`
			} `json:"events"`
		}
		require.NoError(t, json.Unmarshal([]byte(reply.body), &page))
		seen = seen[:0]
		for _, event := range page.Events {
			require.Equal(t, "watch.tx", event.Family)
			seen = append(seen, string(event.Data))
		}
		return len(seen) > 0
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, []string{fmt.Sprintf(`{"address":%q,"txid":%q}`, address, afterHash.String())}, seen)
}
