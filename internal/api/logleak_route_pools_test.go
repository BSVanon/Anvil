package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func logLeakPoolOwner(operation string) logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		rig := newPoolRig(t, capbox.Options{})
		_, owner, signer := newKeyWallet(t)
		c.s.Address = owner
		path := "/pools/" + operation
		if !success {
			return c.poolOwnerRefusal(rig, signer, operation, path)
		}
		if operation == "create" {
			answer := c.ownerRequest(rig, signer, path, logLeakBoxJSON{})
			pools, err := rig.store.ListPools(owner)
			require.NoError(t, err)
			require.Len(t, pools, 1)
			c.s.Path = pools[0].ID
			c.accept(answer, logLeakBoxJSON{"status": "success", "pool": capbox.PoolView{
				ID: pools[0].ID, CreatedAt: rig.clock.Now().Unix(),
			}})
			return len(pools)
		}
		return c.poolOwnerSuccess(rig, owner, signer, operation, path)
	})
}

func (c *logLeakBoxCall) poolOwnerRefusal(rig *queueRig, signer wallet.Interface, operation, path string) int {
	c.t.Helper()
	payload := logLeakBoxJSON{"pool": c.s.Path}
	contract := logLeakCodedError(404, "ERR_POOL_NOT_FOUND", "No pool or item with that ID belongs to this identity.")
	switch operation {
	case "create":
		payload = logLeakBoxJSON{"unexpected": c.s.Body}
		contract = logLeakCodedError(400, "ERR_INVALID_POOL_REQUEST", "The request body is not a valid pool request.")
	case "publish":
		payload["items"] = []string{b64(c.s.Body)}
	case "fallback":
		payload["item"] = b64(c.s.Body)
	case "remove":
		payload["item"] = c.s.Form
	}
	c.refuse(c.ownerRequest(rig, signer, path, payload), contract, nil)
	return 0
}

func (c *logLeakBoxCall) poolOwnerSuccess(rig *queueRig, owner string, signer wallet.Interface, operation, path string) int {
	t := c.t
	pool, err := rig.store.CreatePool(owner)
	require.NoError(t, err)
	c.s.Path = pool.ID
	payload := logLeakBoxJSON{"pool": pool.ID}
	want := logLeakBoxJSON{"status": "success"}
	if operation == "list" || operation == "remove" {
		ids, err := rig.store.PublishItems(owner, pool.ID, [][]byte{[]byte(c.s.Body)})
		require.NoError(t, err)
		require.Len(t, ids, 1)
		c.s.Form = ids[0]
		if operation == "list" {
			decoy, err := rig.store.CreatePool(owner)
			require.NoError(t, err)
			decoyIDs, err := rig.store.PublishItems(owner, decoy.ID, [][]byte{[]byte("out-of-scope-pool-item")})
			require.NoError(t, err)
			c.freshWrite = func(value string) {
				require.NoError(t, rig.store.DeleteItem(owner, pool.ID, ids[0]))
				fresh, err := rig.store.PublishItems(owner, pool.ID, [][]byte{[]byte(value)})
				require.NoError(t, err)
				require.Len(t, fresh, 1)
				c.s.RegisterExact("fresh pool item", value)
				c.s.RegisterExact("fresh pool item ID", fresh[0])
				pool.Items = 1
				want["pool"] = capbox.PoolDetail{PoolView: pool, ItemIDs: fresh}
			}
			answer := c.ownerRequest(rig, signer, path, payload)
			require.NotContains(t, string(answer.body), decoy.ID)
			require.Len(t, decoyIDs, 1)
			require.NotContains(t, string(answer.body), decoyIDs[0])
			c.accept(answer, want)
			return logLeakBoxItemCount(t, answer, "pool", "item_ids")
		} else {
			payload["item"] = ids[0]
			want["removed"] = true
		}
	}
	switch operation {
	case "publish":
		payload["items"] = []string{b64(c.s.Body)}
	case "fallback":
		payload["item"] = b64(c.s.Body)
		want["fallback"] = true
	case "delete":
		want["deleted"] = true
	}

	answer := c.ownerRequest(rig, signer, path, payload)
	if operation == "delete" {
		pools, err := rig.store.ListPools(owner)
		require.NoError(t, err)
		require.Empty(t, pools)
		c.accept(answer, want)
		return 1 - len(pools)
	}
	detail, err := rig.store.PoolItems(owner, pool.ID)
	require.NoError(t, err)
	var visits int
	switch operation {
	case "publish":
		require.Len(t, detail.ItemIDs, 1)
		want["item_ids"] = detail.ItemIDs
		visits = detail.Items
	case "remove":
		require.Empty(t, detail.ItemIDs)
		visits = 1 - detail.Items
	case "fallback":
		require.True(t, detail.HasFallback)
		reply, err := rig.store.Claim(capbox.ClaimRequest{Pool: pool.ID, Client: "verify-fallback"})
		require.NoError(t, err)
		require.Equal(t, []byte(c.s.Body), reply.Item)
		visits = 1
	}
	c.accept(answer, want)
	return visits
}

func logLeakPoolClaim() logLeakCountedProbe {
	return logLeakBoxProbe(true, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		rig := newPoolRig(t, capbox.Options{})
		_, owner, _ := newKeyWallet(t)
		pool, err := rig.store.CreatePool(owner)
		require.NoError(t, err)
		_, err = rig.store.PublishItems(owner, pool.ID, [][]byte{[]byte(c.s.Body)})
		require.NoError(t, err)
		_, capability, err := rig.store.Create(owner, capbox.QueueOptions{})
		require.NoError(t, err)
		id := pool.ID
		if !success {
			id = c.s.TxID[:32]
		}
		c.s.Path, c.s.Form = id, capability
		before := logLeakBoxCounter(poolSingleUseClaims.Name())
		answer := c.request(rig.srv, nil, http.MethodPost, "/pool/"+id+"/claim", "", http.Header{
			queueSecretHeader: {capability},
		})
		detail, err := rig.store.PoolItems(owner, pool.ID)
		require.NoError(t, err)
		if success {
			c.accept(answer, logLeakBoxJSON{"status": "success", "item": b64(c.s.Body)})
			require.Empty(t, detail.ItemIDs)
		} else {
			c.refuse(answer, logLeakJSONContract(404, poolRefusedBody), nil)
			require.Len(t, detail.ItemIDs, 1)
		}
		return int(logLeakBoxCounter(poolSingleUseClaims.Name()) - before)
	})
}
