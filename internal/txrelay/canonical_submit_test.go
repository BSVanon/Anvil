package txrelay

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func nonMinimalCompactSize(t *testing.T, raw, value []byte) []byte {
	t.Helper()
	if len(value) >= 0xfd {
		t.Fatal("fixture value no longer fits the intended CompactSize encoding")
	}
	needle := append([]byte{byte(len(value))}, value...)
	offset := bytes.Index(raw, needle)
	if offset < 0 {
		t.Fatal("fixture CompactSize field not found")
	}
	nonMinimal := append([]byte(nil), raw[:offset]...)
	nonMinimal = append(nonMinimal, 0xfd, byte(len(value)), 0)
	nonMinimal = append(nonMinimal, raw[offset+1:]...)
	return nonMinimal
}

func TestNonMinimalCompactSizeCanonicalizedOnceAcrossKinds(t *testing.T) {
	script5 := script.NewFromBytes([]byte{1, 2, 3, 4, 5})
	standardTx := &transaction.Transaction{
		Version: 1,
		Inputs: []*transaction.TransactionInput{{
			SourceTXID: &chainhash.Hash{}, SourceTxOutIndex: 0, SequenceNumber: 0xffffffff,
		}},
		Outputs: []*transaction.TransactionOutput{{Satoshis: 1000, LockingScript: script5}},
	}
	standard := standardTx.Bytes()
	nonMinimalStandard := nonMinimalCompactSize(t, standard, *script5)

	efTx := buildChildWithParent(t)
	ef, err := efTx.EF()
	if err != nil {
		t.Fatal(err)
	}
	nonMinimalEF := nonMinimalCompactSize(t, ef, *efTx.Outputs[0].LockingScript)
	if got := standardTx.TxID().String(); got != "1e26282136552fd7c17a052977eedb2683d2e284d6761c50f90b7f19725eda49" {
		t.Fatalf("standard fixture txid = %s", got)
	}
	if got := efTx.TxID().String(); got != "75c5efeae4c91d41ce4cc596b1bcb73d689533fd5d158ad2d69b2b8432eb3b45" {
		t.Fatalf("extended fixture txid = %s", got)
	}

	tests := []struct {
		name            string
		input, wire     []byte
		standard, value []byte
		txid            string
	}{
		{"standard", nonMinimalStandard, standard, standard, *script5, standardTx.TxID().String()},
		{"extended", nonMinimalEF, ef, efTx.Bytes(), *efTx.Outputs[0].LockingScript, efTx.TxID().String()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if bytes.Equal(test.input, test.wire) {
				t.Fatal("fixture is already minimally encoded")
			}
			if test.name == "standard" && chainhash.DoubleHashH(test.input).String() == test.txid {
				t.Fatal("non-minimal raw-byte txid unexpectedly equals canonical txid")
			}
			for _, kind := range []string{
				BroadcasterARC, BroadcasterBSVBroadcaster, BroadcasterWhatsOnChain,
				BroadcasterBitails, BroadcasterBananaBlocks,
			} {
				t.Run(kind, func(t *testing.T) {
					var submitted []byte
					client := fixClient(BroadcasterEndpoint{Kind: kind, URL: "https://canonical.invalid"}, func(request *http.Request) (*http.Response, error) {
						body, err := io.ReadAll(request.Body)
						if err != nil {
							t.Fatal(err)
						}
						if kind == BroadcasterARC || kind == BroadcasterBSVBroadcaster {
							submitted = body
						} else {
							var payload txIDServiceRequest
							if err := json.Unmarshal(body, &payload); err != nil {
								t.Fatal(err)
							}
							rawHex := payload.TxHex
							if rawHex == "" {
								rawHex = payload.Raw
							}
							if rawHex == "" {
								rawHex = payload.RawTx
							}
							submitted, err = hex.DecodeString(rawHex)
							if err != nil {
								t.Fatal(err)
							}
						}
						switch kind {
						case BroadcasterARC:
							return fixResponse(http.StatusOK, `{"txid":"`+test.txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
						case BroadcasterBSVBroadcaster:
							return fixResponse(http.StatusAccepted, `{"txid":"`+test.txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
						case BroadcasterBitails:
							return fixResponse(http.StatusCreated, `{"txid":"`+test.txid+`"}`), nil
						case BroadcasterBananaBlocks:
							return fixResponse(http.StatusOK, `{"txid":"`+test.txid+`","accepted":true,"txStatus":"SEEN_ON_NETWORK"}`), nil
						default:
							return fixResponse(http.StatusOK, `"`+test.txid+`"`), nil
						}
					})
					response, err := client.Submit(test.input)
					if err != nil || response.TxID != test.txid {
						t.Fatalf("response=%+v error=%v", response, err)
					}
					want := test.standard
					if kind == BroadcasterARC || kind == BroadcasterBSVBroadcaster {
						want = test.wire
					}
					if !bytes.Equal(submitted, want) {
						t.Fatalf("submitted %d bytes, want %d canonical bytes", len(submitted), len(want))
					}
				})
			}
		})
	}
}
