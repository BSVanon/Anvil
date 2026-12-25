package api

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// sealHookWallet runs onSeal once, when armed, as the gate seals a payment's
// derivation: after the offer-time and admission checks, before the record
// is saved. A test uses it to make the save fail.
type sealHookWallet struct {
	wallet.Interface
	armed  atomic.Bool
	onSeal func()
}

func (w *sealHookWallet) Encrypt(ctx context.Context, args wallet.EncryptArgs, originator string) (*wallet.EncryptResult, error) {
	if w.armed.Swap(false) {
		w.onSeal()
	}
	return w.Interface.Encrypt(ctx, args, originator)
}

// replaceRecoveryDirWithFile puts a file where the recovery directory was and
// restores the directory when the test ends.
func replaceRecoveryDirWithFile(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.Rename(dir, dir+".moved"))
	require.NoError(t, os.WriteFile(dir, []byte("not a directory"), 0o600))
	t.Cleanup(func() { _ = os.Remove(dir); _ = os.Rename(dir+".moved", dir) })
}

// Fix 2, item 1 (N1): a header payment on a step-2 row whose recovery record
// cannot be saved answers 503 ERR_PAYMENT_RECORDING with no Retry-After, as
// 4851987d did (those rows were not multipart there). A multipart payment
// keeps Retry-After. Nothing is inserted or served.
func TestStep2HeaderPaymentSaveFailureHasNoRetryAfter(t *testing.T) {
	for row, n := range newStep2Nodes(t) {
		hook := &sealHookWallet{Interface: n.node}
		n.srv.paymentGate.brc105.wallet = hook
		for _, transport := range []string{"header", "multipart"} {
			t.Run(step2PlainVectors[row]+"/"+transport, func(t *testing.T) {
				dir := n.srv.paymentGate.brc105.recovery.dir
				hook.onSeal = func() { replaceRecoveryDirWithFile(t, dir) }
				v := sdk411VectorOf(t, step2PlainVectors[row], transport)
				customer := payingClient(t, brc105BuiltValid)
				client := n.sdkClient(t, customer)
				quoteID := n.quote()
				offer := client.send(n.prepare(v.Steps[0], quoteID))
				require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
				payment, _ := sdk411Payment(t, customer, offer.header, n.nodeHex)
				inserted, effects := n.node.inserted.Load(), n.effects()
				hook.armed.Store(true)
				refused := client.send(n.prepare(v.Steps[1].withPayment(t, *v.Payment, payment), quoteID))
				require.False(t, hook.armed.Load(), "the payment reached its seal")
				require.Equal(t, http.StatusServiceUnavailable, refused.status, refused.body)
				require.Contains(t, refused.body, "ERR_PAYMENT_RECORDING")
				if transport == "header" {
					require.Empty(t, refused.header.Get("Retry-After"), "as on 4851987d")
				} else {
					require.NotEmpty(t, refused.header.Get("Retry-After"))
				}
				require.Equal(t, inserted, n.node.inserted.Load())
				require.Equal(t, effects, n.effects())
			})
		}
	}
}

// step2NoRecordingAnswer checks the answer a step-2 row gives when its store
// can record no payment: a 503 with no prefix and no transports,
// ERR_PAYMENT_RECORDING with Retry-After on /relay/q and /q/{id}, the
// side-car's own ERR_SIDECAR_PAYMENT_UNAVAILABLE on a side-car.
func step2NoRecordingAnswer(t *testing.T, row, name string, reply sdk411Reply) {
	t.Helper()
	require.Equal(t, http.StatusServiceUnavailable, reply.status, "%s %s", name, reply.body)
	require.Empty(t, reply.header.Get(headerBRC105Prefix), name)
	require.Empty(t, reply.header.Get(headerBRC105Transports), name)
	if strings.HasPrefix(row, "*") {
		require.Contains(t, reply.body, "ERR_SIDECAR_PAYMENT_UNAVAILABLE", name)
		return
	}
	require.Contains(t, reply.body, "ERR_PAYMENT_RECORDING", name)
	require.NotEmpty(t, reply.header.Get("Retry-After"), name)
}

// step2QuotedShapes is each row's plain vector and its header-only shapes.
func step2QuotedShapes(t *testing.T, row string) []string {
	t.Helper()
	shapes := []string{step2PlainVectors[row]}
	for id := range step2HeaderOnly {
		if sdk411VectorOf(t, id, "header").Row == row {
			shapes = append(shapes, id)
		}
	}
	return shapes
}

// Fix 2, item 2 (N2): on a full recovery store the shapes whose offer stays
// header-only (`{}` under a JSON type, the default body, an empty typed body)
// get the plain shape's refusal on every step-2 row: nothing is quoted.
func TestStep2KeptShapesNeverQuoteOnAFullStore(t *testing.T) {
	for row, n := range newStep2Nodes(t) {
		recovery := n.srv.paymentGate.brc105.recovery
		recovery.mu.Lock()
		recovery.count = brc105RecoveryCapacity
		recovery.mu.Unlock()
		for _, id := range step2QuotedShapes(t, row) {
			client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
			step2NoRecordingAnswer(t, row, id, client.send(n.prepare(sdk411VectorOf(t, id, "header").Steps[0], n.quote())))
		}
		require.Zero(t, n.node.inserted.Load(), row)
	}
}

// Fix 2, item 3 (N3): a recovery directory the node cannot write, or a file
// in its place, records no payment, so every step-2 row answers as on a full
// store, before any offer, for every shape (on 4851987d a side-car quoted
// here and then stranded the header payment with 503 ERR_PAYMENT_RECORDING).
func TestStep2UnwritableRecoveryNeverQuotes(t *testing.T) {
	for _, state := range []string{"read-only", "file"} {
		t.Run(state, func(t *testing.T) {
			for row, n := range newStep2Nodes(t) {
				dir := n.srv.paymentGate.brc105.recovery.dir
				if state == "read-only" {
					require.NoError(t, os.Chmod(dir, 0o500))
					t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				} else {
					replaceRecoveryDirWithFile(t, dir)
				}
				for _, id := range step2QuotedShapes(t, row) {
					client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
					step2NoRecordingAnswer(t, row, state+" "+id, client.send(n.prepare(sdk411VectorOf(t, id, "header").Steps[0], n.quote())))
				}
				require.Zero(t, n.node.inserted.Load(), row)
			}
		})
	}
}

// Fix 2, item 3: in the states that still quote, a payment past the offer
// settles and is served once: a normal store (header and multipart), and
// low disk with room for a header payment's record (header-only offer).
func TestStep2PaidRetrySettlesWhileRecordable(t *testing.T) {
	for _, state := range []string{"normal", "low-disk"} {
		t.Run(state, func(t *testing.T) {
			for row, n := range newStep2Nodes(t) {
				transports := []string{"header", "multipart"}
				if state == "low-disk" {
					setRecoveryDiskFree(n.srv.paymentGate.brc105.recovery, func(string) (int64, error) { return 1 << 20, nil })
					transports = transports[:1]
				}
				for _, transport := range transports {
					name := state + " " + step2PlainVectors[row] + "/" + transport
					v := sdk411VectorOf(t, step2PlainVectors[row], transport)
					customer := payingClient(t, brc105BuiltValid)
					client := n.sdkClient(t, customer)
					quoteID := n.quote()
					offer := client.send(n.prepare(v.Steps[0], quoteID))
					require.Equal(t, http.StatusPaymentRequired, offer.status, "%s %s", name, offer.body)
					if state == "low-disk" {
						require.Empty(t, offer.header.Get(headerBRC105Transports), name)
					} else {
						require.Equal(t, "header, multipart", offer.header.Get(headerBRC105Transports), name)
					}
					payment, _ := sdk411Payment(t, customer, offer.header, n.nodeHex)
					inserted, effects := n.node.inserted.Load(), n.effects()
					paid := client.send(n.prepare(v.Steps[1].withPayment(t, *v.Payment, payment), quoteID))
					require.Equal(t, http.StatusOK, paid.status, "%s %s", name, paid.body)
					require.Equal(t, inserted+1, n.node.inserted.Load(), name)
					require.Equal(t, effects+1, n.effects(), name)
				}
			}
		})
	}
}
