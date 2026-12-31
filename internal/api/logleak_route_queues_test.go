package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/stretchr/testify/require"
)

func logLeakQueueOwner(operation string) logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		clock := &logLeakReadClock{now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
		rig := newQueueRig(t, capbox.Options{Now: clock.read}, nil)
		_, owner, signer := newKeyWallet(t)
		c.s.Address = owner
		path := "/queues/" + operation
		if !success {
			payload := logLeakBoxJSON{"id": c.s.Path}
			contract := logLeakCodedError(404, "ERR_QUEUE_NOT_FOUND", "No live queue with that ID belongs to this identity.")
			if operation == "create" || operation == "list" {
				payload = logLeakBoxJSON{"unexpected": c.s.Body}
				contract = logLeakCodedError(400, "ERR_INVALID_QUEUE_OPTION", "The request body is not a valid queue request.")
			}
			if operation == "options" {
				payload["message_box"] = c.s.Body
			}
			c.refuse(c.ownerRequest(rig, signer, path, payload), contract, nil)
			return 0
		}

		want := logLeakBoxJSON{"status": "success"}
		if operation == "create" {
			events := countLogLeakHomeEvents(rig.store, owner)
			answer := c.ownerRequest(rig, signer, path, logLeakBoxJSON{"message_box": c.s.Body})
			queues, err := rig.store.List(owner)
			require.NoError(t, err)
			require.Len(t, queues, 1)
			require.Equal(t, c.s.Body, queues[0].MessageBox)
			require.Len(t, *events, 1)
			secret := logLeakBoxResponseField(t, answer, "secret")
			assertLogLeakQueueSecret(t, (*events)[0].Setup, queues[0].ID, secret)
			c.s.Form, c.s.Path = secret, queues[0].ID
			want["queue"], want["secret"] = queues[0], secret
			c.accept(answer, want)
			return len(*events)
		}

		queue, oldSecret, err := rig.store.Create(owner, capbox.QueueOptions{})
		require.NoError(t, err)
		c.s.Path, c.s.Form = queue.ID, oldSecret
		payload := logLeakBoxJSON{"id": queue.ID}
		if operation == "list" {
			_, other, _ := newKeyWallet(t)
			decoy, _, err := rig.store.Create(other, capbox.QueueOptions{})
			require.NoError(t, err)
			clock.arm((*capbox.Store).List)
			c.freshWrite = func(value string) {
				fresh, err := rig.store.Update(owner, queue.ID, capbox.QueueOptions{MessageBox: &value})
				require.NoError(t, err)
				c.s.RegisterExact("fresh queue message box", value)
				want["queues"] = []capbox.QueueView{fresh}
			}
			answer := c.ownerRequest(rig, signer, path, logLeakBoxJSON{})
			require.NotContains(t, string(answer.body), decoy.ID)
			visits := clock.witness(t, 2)
			c.accept(answer, want)
			return visits
		}
		if operation == "options" {
			payload["message_box"] = c.s.Body
		}
		events := countLogLeakHomeEvents(rig.store, owner)
		answer := c.ownerRequest(rig, signer, path, payload)
		require.Len(t, *events, 1)
		setup := (*events)[0].Setup
		require.NotNil(t, setup)
		require.Equal(t, queue.ID, setup.ID)
		switch operation {
		case "options":
			require.Equal(t, c.s.Body, setup.MessageBox)
			queue.MessageBox = c.s.Body
			want["queue"] = queue
		case "revoke":
			require.Equal(t, rig.clock.Now().Unix(), setup.RevokedAt)
			want["revoked"] = true
		case "rotate":
			secret := logLeakBoxResponseField(t, answer, "secret")
			require.NotEqual(t, oldSecret, secret)
			assertLogLeakQueueSecret(t, setup, queue.ID, secret)
			c.s.Panic = secret
			want["secret"] = secret
			want["previous_secret_valid_until"] = rig.clock.Now().Add(capbox.DefaultRotationGrace).Unix()
		}
		c.accept(answer, want)
		return len(*events)
	})
}

func assertLogLeakQueueSecret(t *testing.T, setup *capbox.HomeSetupCopy, id, secret string) {
	t.Helper()
	require.NotNil(t, setup)
	require.Equal(t, id, setup.ID)
	raw, err := hex.DecodeString(secret)
	require.NoError(t, err)
	require.Len(t, raw, capbox.SecretBytes)
	require.Contains(t, setup.SecretHashes, capbox.HomeSecret{Hash: fmt.Sprintf("%x", sha256.Sum256([]byte(secret)))})
}

func logLeakQueueSend() logLeakCountedProbe {
	return logLeakBoxProbe(true, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		rig, payee := paidQueueRig(t)
		_, owner, _ := newKeyWallet(t)
		mode := capbox.ModePaid
		queue, _, err := rig.store.Create(owner, capbox.QueueOptions{Mode: &mode})
		require.NoError(t, err)
		quote, err := rig.store.Quote(queue.ID, "fixture")
		require.NoError(t, err)
		c.s.Path, c.s.Form = queue.ID, quote.ID
		headers := http.Header{"Content-Type": {"text/plain"}, queueQuoteHeader: {quote.ID}}
		if success {
			payment := signedEFPaying(t, paidOut{payee, 10})
			_, tx, err := decodeDirectPaymentHeader(payment)
			require.NoError(t, err)
			c.s.TxID, c.s.Panic = tx.TxID().String(), payment
			headers.Set(HeaderBSVPayment, payment)
		}
		answer := c.request(rig.srv, nil, http.MethodPost, "/q/"+queue.ID, c.s.Body, headers)
		stored, err := rig.srv.msgStore.List(owner, capbox.DefaultMessageBox)
		require.NoError(t, err)
		if success {
			require.Len(t, stored, 1)
			require.Equal(t, c.s.Body, stored[0].Body)
			require.Equal(t, capbox.SenderPrefix+queue.ID, stored[0].Sender)
			c.accept(answer, logLeakBoxJSON{"status": "success", "messageId": stored[0].MessageID})
		} else {
			require.Empty(t, stored)
			c.refuse(answer, logLeakJSONContract(402, logLeakBoxMarshal(t, directPaymentOffer{
				AmountSats: 10, PayeeLockingScriptHex: payee, Accepts: []string{HeaderBSVPayment}, Code: "ERR_PAYMENT_REQUIRED",
			})), nil)
			var offer directPaymentOffer
			require.NoError(t, json.Unmarshal(answer.body, &offer))
		}
		require.Equal(t, "no-store", answer.header.Get("Cache-Control"))
		return len(stored)
	})
}

func logLeakQueueQuote() logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		fix := newBRC121Fix(t, 10)
		rig := newQueueRig(t, capbox.Options{TollMaxBindings: 1}, func(s *Server) { s.paymentGate = fix.pg })
		_, owner, _ := newKeyWallet(t)
		pool, err := rig.store.CreatePool(owner)
		require.NoError(t, err)
		item := []byte(b64(c.s.Body) + " " + b64(c.s.Form))
		ids, err := rig.store.PublishItems(owner, pool.ID, [][]byte{item})
		require.NoError(t, err)
		require.Len(t, ids, 1)
		mode, toll := capbox.ModePaid, uint64(25)
		queue, _, err := rig.store.Create(owner, capbox.QueueOptions{Mode: &mode, TollSats: &toll, TollPoolID: &pool.ID})
		require.NoError(t, err)
		c.s.Path = queue.ID
		if !success {
			other, _, err := rig.store.Create(owner, capbox.QueueOptions{Mode: &mode})
			require.NoError(t, err)
			_, err = rig.store.Quote(other.ID, "fill binding cap")
			require.NoError(t, err)
		}
		answer := c.request(rig.srv, nil, http.MethodPost, "/q/"+queue.ID+"/quote", "", nil)
		detail, err := rig.store.PoolItems(owner, pool.ID)
		require.NoError(t, err)
		if success {
			quoteID := logLeakBoxResponseField(t, answer, "quote_id")
			require.NoError(t, capbox.CheckQuoteID(quoteID))
			c.s.Panic = quoteID
			c.accept(answer, logLeakBoxJSON{"status": "success", "quote_id": quoteID,
				"expires_at":    rig.clock.Now().Add(capbox.DefaultTollQuoteTTL).Unix(),
				"node_fee_sats": 10, "toll_sats": toll, "locking_script_hex": hex.EncodeToString(apiDerivedToll(t, owner, item))})
		} else {
			c.refuse(answer, logLeakCodedError(429, "ERR_RATE_LIMITED", "Too many toll quotes. Please retry later."),
				http.Header{"Retry-After": {"60"}})
			require.Equal(t, ids, detail.ItemIDs, "toll item IDs after refused quote")
		}
		require.Equal(t, "no-store", answer.header.Get("Cache-Control"))
		return 1 - detail.Items
	})
}

func logLeakQueueRelay() logLeakCountedProbe {
	return logLeakBoxProbe(true, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		now := time.Now()
		srv, _ := newRelayServer(t, relay.Options{
			PriceSats: 10, FreeNodePerHour: 1, Now: func() time.Time { return now },
		})
		// Exhaust the node-wide free budget before the signed request. Use a
		// different host so the paid request has its full host allowance.
		_, _, ok := srv.relayOrNil().Admit("fixture", "fixture", "https://seed.example/q/0123456789abcdef0123456789abcdef")
		require.True(t, ok)
		fix := newBRC121Fix(t, 10)
		srv.paymentGate = fix.pg
		_, owner, signer := newKeyWallet(t)
		c.s.Address = owner
		target := "https://" + c.s.Path + ".example/q/" + c.s.TxID[:32]
		c.s.TxID = c.s.TxID[:32]
		contentType := "text/plain; probe=" + c.s.Panic
		stub := newRelayStub(t, func(r *http.Request) (*http.Response, error) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, target, r.URL.String())
			require.Equal(t, contentType, r.Header.Get("Content-Type"))
			require.Equal(t, c.s.Form, r.Header.Get(queueSecretHeader))
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, c.s.Body, string(body))
			if !success {
				return nil, errors.New(c.s.Upstream)
			}
			return relayReply(201, http.Header{"Content-Type": {"text/plain"}}, "delivered")(r)
		})
		payload := logLeakBoxJSON{
			"to": target, "contentType": contentType, "body": b64(c.s.Body),
			"headers": map[string]string{queueSecretHeader: c.s.Form},
		}
		before := logLeakBoxCounter(relaysSent.Name())
		headers := make(http.Header)
		for name, value := range fix.payment(t, 10, brc121Pay{paymentVout: 137}) {
			headers.Set(name, value)
		}
		c.s.Referer = headers.Get(headerBRC121Nonce)
		for _, name := range []string{headerBRC121Beef, headerBRC121Sender, headerBRC121Time, headerBRC121Vout} {
			c.s.RegisterExact(name, headers.Get(name))
		}
		accepted := fix.pg.brc121Status()["accepted"].(uint64)
		answer := c.request(srv, signer, http.MethodPost, "/relay/q", logLeakBoxMarshal(t, payload), headers)
		require.Equal(t, accepted+1, fix.pg.brc121Status()["accepted"], "payment acceptance for HTTP %d %s", answer.code, answer.body)
		require.Equal(t, 1, stub.count(), "HTTP %d %s", answer.code, answer.body)
		if success {
			c.accept(answer, logLeakBoxJSON{"status": 201, "contentType": "text/plain", "body": b64("delivered"),
				"headers": map[string]string{}})
			require.Equal(t, "no-store", answer.header.Get("Cache-Control"))
		} else {
			c.refuse(answer, logLeakCodedError(502, "ERR_RELAY_UNREACHABLE", "The destination could not be reached."), nil)
		}
		return int(logLeakBoxCounter(relaysSent.Name()) - before)
	})
}
