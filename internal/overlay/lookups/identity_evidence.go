package lookups

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const (
	identityPrefix        = "lk_identity:"
	identityV2Prefix      = identityPrefix + "v2:"
	identityRIDPrefix     = identityV2Prefix + "rid:"
	identityRVOPrefix     = identityV2Prefix + "rvo:"
	identityGonePrefix    = identityV2Prefix + "rgone:"
	identityPendingPrefix = identityV2Prefix + "rpend:"
)

var identityRIDMismatch atomic.Uint64 // identity_rid_mismatch

func init() {
	storage.RegisterBatchAnnotator(topics.IdentityTopicName, identityPrefix, identityAdmissionEvidence)
	storage.RegisterSpendAnnotator(topics.IdentityTopicName, identityPrefix, identitySpendEvidence(time.Now))
}

func identityEvidenceSuffix(txid chainhash.Hash, vout uint32) string {
	return txid.String() + ":" + strconv.FormatUint(uint64(vout), 10)
}

func identityRevelationIDFromScript(lockingScript []byte) (string, error) {
	cert, err := topics.ParseIdentityLockingScript(lockingScript)
	if err != nil {
		return "", err
	}
	digest, err := topics.IdentityRevelationID(cert)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(digest[:]), nil
}

func identityRVOKey(id, suffix string) string {
	return identityRVOPrefix + id + ":" + suffix
}

func identityAdmissionEvidence(txid chainhash.Hash, vout uint32, lockingScript []byte) ([]storage.KV, error) {
	id, err := identityRevelationIDFromScript(lockingScript)
	if err != nil {
		return nil, err
	}
	suffix := identityEvidenceSuffix(txid, vout)
	return []storage.KV{
		{Key: []byte(identityRIDPrefix + suffix), Value: []byte(id)},
		{Key: []byte(identityRVOKey(id, suffix))},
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
		var paired bool
		if err == nil && isIdentityHex(id, 64) {
			paired, err = r.Has([]byte(identityRVOKey(id, suffix)))
			if err != nil {
				return nil, err
			}
			if !paired {
				identityRIDMismatch.Add(1)
			}
		}
		if !paired {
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
