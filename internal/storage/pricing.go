package storage

import (
	"errors"
	"math"
	"math/big"
)

// Pricing units are the reference storage server's: a gigabyte is 10^9 bytes
// and a month is 30 days (43200 minutes).
const (
	bytesPerGB      = 1_000_000_000
	minutesPerMonth = 43200
)

// RatePricer prices a file at PerGBMonth satoshis per gigabyte per month,
// rounded up to a whole satoshi and never under Floor. A rate of 0 prices
// every file at 0: the operator's explicit subsidy, which skips the floor.
type RatePricer struct {
	PerGBMonth int64
	Floor      int64
}

// Price answers the satoshis for keeping sizeBytes for retentionMinutes. A
// price that does not fit in int64 is an error, never a wrapped value.
func (p RatePricer) Price(sizeBytes, retentionMinutes int64) (int64, error) {
	if sizeBytes < 0 || retentionMinutes < 0 || p.PerGBMonth < 0 || p.Floor < 0 {
		return 0, errors.New("storage price inputs must not be negative")
	}
	if p.PerGBMonth == 0 {
		return 0, nil
	}
	n := new(big.Int).Mul(big.NewInt(sizeBytes), big.NewInt(retentionMinutes))
	n.Mul(n, big.NewInt(p.PerGBMonth))
	d := big.NewInt(bytesPerGB * minutesPerMonth)
	q, rem := new(big.Int).QuoRem(n, d, new(big.Int))
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, errors.New("storage price exceeds the largest amount")
	}
	price := q.Int64()
	if price < p.Floor && sizeBytes > 0 {
		price = p.Floor
	}
	return price, nil
}

// The advert transaction a paid upload or renewal makes the node fund, sized
// as its renewal shape, which is the larger: the old advert input, the
// wallet's funding inputs, the PushDrop advert output and the change outputs
// the wallet may add. The estimate is an upper bound for the wallet's usual
// shapes so the floor covers the fee the node actually pays.
const (
	advertTxOverheadBytes  = 4 + 4 + 3 + 3 // version, lock time, input and output counts
	advertFundingInputs    = 4
	p2pkhInputBytes        = 148
	advertInputBytes       = 32 + 4 + 4 + 1 + 74 // outpoint, sequence, script length, signature push
	advertOutputFixedBytes = 8 + 3 +             // value and script length
		34 + 1 + // the locking key push and OP_CHECKSIG
		34 + 33 + 3 + // host key, content hash and the URL push prefix
		10 + 10 + // expiry and size VarInts
		74 + 3 // the field signature and the drops
	advertChangeOutputs = 32 // the wallet's desired change UTXO count
	p2pkhOutputBytes    = 34
	// advertFeeSatsPerKB is the toolbox wallet's default fee rate, the rate
	// the node wallet pays (defs.DefaultFeeModel).
	advertFeeSatsPerKB = 100
	// advertCDNSuffix is "/cdn/" and the longest base58 object ID.
	advertCDNSuffix = 5 + 22
)

// AdvertFeeFloor is the least a paid upload or renewal may cost: the mining
// fee of the advert transaction it makes the node fund, at the wallet's
// default fee rate, plus the advert's 1-satoshi output. Outsiders therefore
// cannot drain the node wallet through adverts.
func AdvertFeeFloor(publicURL string) int64 {
	size := int64(advertTxOverheadBytes + advertFundingInputs*p2pkhInputBytes + advertInputBytes +
		advertOutputFixedBytes + advertChangeOutputs*p2pkhOutputBytes + advertCDNSuffix)
	if len(publicURL) > math.MaxInt32 {
		return math.MaxInt64
	}
	size += int64(len(publicURL))
	fee := (size*advertFeeSatsPerKB + 999) / 1000
	return fee + 1
}
