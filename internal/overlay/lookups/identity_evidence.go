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
	identityDirtyPrefix   = identityV2Prefix + "dirty:"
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

// pairedIdentityRID returns the confirmed id and the raw rid, if present.
func pairedIdentityRID(suffix string, get func(string) ([]byte, error)) (string, []byte, error) {
	id, rid, err := readPairedIdentityRID(suffix, get)
	if err == nil && id == "" && isIdentityHex(string(rid), 64) {
		identityRIDMismatch.Add(1)
	}
	return id, rid, err
}

// readPairedIdentityRID lets boot count a mismatch only after a repair commits.
func readPairedIdentityRID(suffix string, get func(string) ([]byte, error)) (string, []byte, error) {
	rid, err := get(identityRIDPrefix + suffix)
	id := string(rid)
	if err != nil || !isIdentityHex(id, 64) {
		return "", rid, err
	}
	pair, err := get(identityRVOKey(id, suffix))
	if err != nil {
		return "", rid, err
	}
	if pair == nil {
		return "", rid, nil
	}
	return id, rid, nil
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
		id, _, err := pairedIdentityRID(suffix, func(key string) ([]byte, error) {
			body, err := r.Get([]byte(key))
			if errors.Is(err, leveldb.ErrNotFound) {
				return nil, nil
			}
			if body == nil && err == nil {
				return []byte{}, nil
			}
			return body, err
		})
		if err != nil {
			return nil, err
		}
		if id == "" {
			return []storage.KV{{Key: []byte(identityPendingPrefix + suffix)}}, nil
		}
		key := []byte(identityGonePrefix + id)
		exists, err := r.Has(key)
		if err != nil || exists {
			return nil, err
		}
		body, err := identityRevelationTombstone(op, now().Unix())
		if err != nil {
			return nil, err
		}
		return []storage.KV{{Key: key, Value: body}}, nil
	}
}

func identityRevelationTombstone(op *transaction.Outpoint, at int64) ([]byte, error) {
	return json.Marshal(struct {
		At   int64  `json:"at"`
		Txid string `json:"txid"`
		Vout uint32 `json:"vout"`
	}{at, op.Txid.String(), op.Index})
}
