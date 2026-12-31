package lookups

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestIdentityEventRevelationCopies(t *testing.T) {
	tx, _ := writerCertificate(t, identityHandleType, 51)
	checked, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Admit, verdict.Kind)
	cert := checked.Cert

	lockKey, _ := ec.PrivateKeyFromBytes([]byte{3})
	sw, err := wallet.NewCompletedProtoWallet(lockKey)
	require.NoError(t, err)
	pd := pushdrop.PushDrop{Wallet: sw}
	copyOutput := func(satoshis uint64, respell, subset bool) *transaction.Transaction {
		c := *cert
		if respell {
			const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
			alias := func(value wallet.StringBase64) wallet.StringBase64 {
				i := len(value) - 2
				j := strings.IndexByte(alphabet, value[i])
				require.GreaterOrEqual(t, j, 0)
				require.Zero(t, j%4)
				return value[:4] + "\r\n" + value[4:i] + wallet.StringBase64(alphabet[j+1:j+2]) + value[i+1:]
			}
			c.Type, c.SerialNumber = alias(c.Type), alias(c.SerialNumber)
		}
		if subset {
			c.Keyring = map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{"handle": cert.Keyring["handle"]}
		}
		body, err := json.Marshal(&c)
		require.NoError(t, err)
		lock, err := pd.Lock(t.Context(), [][]byte{body}, wallet.Protocol{
			SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "identity",
		}, "1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
		require.NoError(t, err)
		copyTx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: satoshis})
		_, verdict := topics.CheckIdentityOutput(t.Context(), copyTx, 0)
		want := topics.Verdict{Kind: topics.Admit}
		if respell {
			// Keep the signature and keyring fixed so only the identifier text differs.
			want = topics.Verdict{Kind: topics.Refused, Code: "cert_signature"}
		}
		require.Equal(t, want, verdict)
		return copyTx
	}

	twin := copyOutput(2, false, false)
	respelled := copyOutput(3, true, false)
	otherKeyring := copyOutput(4, false, true)
	for _, tt := range []struct {
		name         string
		first, later *transaction.Transaction
	}{
		{name: "original_first", first: tx, later: twin},
		{name: "copy_first", first: twin, later: tx},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newIdentityLookup(t)
			admit := func(tx *transaction.Transaction) *transaction.Outpoint {
				event, op := identityEventPayload(t, tx)
				beef, _ := writerBEEF(t, tx)
				require.NoError(t, s.writer.store.InsertOutputs(t.Context(), writerIdentityTopic, &op.Txid, []uint32{0}, nil, beef, nil))
				require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
				return op
			}
			first := admit(tt.first)
			initial := identityWriterRows(t, s.db)
			require.Contains(t, initial, identityItemPrefix+keySuffix(first))
			rid := initial[identityRIDPrefix+keySuffix(first)]
			require.Len(t, rid, 64)
			require.NoError(t, s.writer.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{first}, writerIdentityTopic, &chainhash.Hash{7}))
			require.Contains(t, identityWriterRows(t, s.db), identityGonePrefix+rid)
			later, alias, different := admit(tt.later), admit(respelled), admit(otherKeyring)
			rows := identityWriterRows(t, s.db)
			for _, op := range []*transaction.Outpoint{later, alias} {
				suffix := keySuffix(op)
				require.Equal(t, rid, rows[identityRIDPrefix+suffix])
				require.Equal(t, `{"code":"revelation_revoked"}`, rows[identityWithheldPrefix+suffix])
				require.NotContains(t, rows, identityItemPrefix+suffix)
			}
			suffix := keySuffix(different)
			require.NotEqual(t, rid, rows[identityRIDPrefix+suffix])
			require.Contains(t, rows, identityItemPrefix+suffix)
			require.NotContains(t, rows, identityWithheldPrefix+suffix)
		})
	}
}
