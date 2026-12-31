package lookups

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const (
	identityEvidencePrefix = "lk_identity:v2:"
	identityRIDPrefix      = identityEvidencePrefix + "rid:"
	identityRVOPrefix      = identityEvidencePrefix + "rvo:"
	identityGonePrefix     = identityEvidencePrefix + "rgone:"
	identityPendingPrefix  = identityEvidencePrefix + "rpend:"
)

func init() {
	storage.RegisterBatchAnnotator(topics.IdentityTopicName, identityEvidencePrefix, identityAdmissionEvidence)
	storage.RegisterSpendAnnotator(topics.IdentityTopicName, identityEvidencePrefix, identitySpendEvidence(time.Now))
}

func identityEvidenceSuffix(txid chainhash.Hash, vout uint32) string {
	return txid.String() + ":" + strconv.FormatUint(uint64(vout), 10)
}

func identityAdmissionEvidence(txid chainhash.Hash, vout uint32, lockingScript []byte) ([]storage.KV, error) {
	cert, err := topics.ParseIdentityLockingScript(lockingScript)
	if err != nil {
		return nil, err
	}
	digest, err := topics.IdentityRevelationID(cert)
	if err != nil {
		return nil, err
	}
	id := hex.EncodeToString(digest[:])
	suffix := identityEvidenceSuffix(txid, vout)
	return []storage.KV{
		{Key: []byte(identityRIDPrefix + suffix), Value: []byte(id)},
		{Key: []byte(identityRVOPrefix + id + ":" + suffix)},
	}, nil
}

func identitySpendEvidence(now func() time.Time) storage.SpendAnnotator {
	return func(r storage.Reader, op *transaction.Outpoint) ([]storage.KV, error) {
		suffix := identityEvidenceSuffix(op.Txid, op.Index)
		rid, err := r.Get([]byte(identityRIDPrefix + suffix))
		if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
			return nil, err
		}
		id := string(rid)
		if errors.Is(err, leveldb.ErrNotFound) || len(id) != 64 || strings.ContainsAny(id, "ABCDEF") {
			return []storage.KV{{Key: []byte(identityPendingPrefix + suffix)}}, nil
		}
		if _, err := hex.DecodeString(id); err != nil {
			return []storage.KV{{Key: []byte(identityPendingPrefix + suffix)}}, nil
		}
		key := []byte(identityGonePrefix + id)
		exists, err := r.Has(key)
		if err != nil || exists {
			return nil, err
		}
		body, err := json.Marshal(struct {
			At   int64  `json:"at"`
			Txid string `json:"txid"`
			Vout uint32 `json:"vout"`
		}{now().Unix(), op.Txid.String(), op.Index})
		if err != nil {
			return nil, err
		}
		return []storage.KV{{Key: key, Value: body}}, nil
	}
}
