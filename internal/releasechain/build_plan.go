package releasechain

import (
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	feemodel "github.com/bsv-blockchain/go-sdk/transaction/fee_model"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

const DiscoveryMarkerSatoshis = 1

type PublishPlan struct {
	TransactionCount  int
	TotalBytes        int64
	FanoutFee         uint64
	PartFees          []uint64
	ManifestFee       uint64
	DiscoverySatoshis uint64
	Required          uint64
}

// PlanPrepared computes maximum signed sizes with one funding input. The
// publish build recomputes the fan-out for every matching funding output.
func PlanPrepared(base Manifest, prepared []PreparedBinary, partSize int, outputScript *script.Script, discoveryAddress string, rate uint64) (PublishPlan, error) {
	if outputScript == nil || rate == 0 {
		return PublishPlan{}, errors.New("invalid publish plan inputs")
	}
	discoveryLock, err := mainnetP2PKHLock(discoveryAddress)
	if err != nil {
		return PublishPlan{}, fmt.Errorf("invalid discovery address: %w", err)
	}
	model := &feemodel.SatoshisPerKilobyte{Satoshis: rate}
	base.Binaries = make([]ManifestBinary, len(prepared))
	plan := PublishPlan{TransactionCount: 2, DiscoverySatoshis: DiscoveryMarkerSatoshis}
	for bi, binary := range prepared {
		base.Binaries[bi] = binary.ManifestBinary
		for pi := range binary.Parts {
			offset := int64(pi * partSize)
			length := partSize
			if remain := binary.CompressedSize - offset; remain < int64(length) {
				length = int(remain)
			}
			name := fmt.Sprintf("%s.zst.%03d", binary.Name, pi+1)
			fee, size, metricErr := dataSpendMetrics(make([]byte, length), PartMediaType, PartEncoding, name, model)
			if metricErr != nil {
				return PublishPlan{}, metricErr
			}
			plan.PartFees = append(plan.PartFees, fee)
			plan.TotalBytes += int64(size)
			plan.TransactionCount++
			base.Binaries[bi].Parts[pi] = fmt.Sprintf("%064x", len(plan.PartFees))
		}
	}
	manifestData, err := EncodeManifest(base)
	if err != nil {
		return PublishPlan{}, err
	}
	var manifestSize int
	plan.ManifestFee, manifestSize, err = dataSpendMetricsWithMarker(manifestData, ManifestMediaType, ManifestEncoding, "anvil-"+base.Tag+"-manifest.json", discoveryLock, model)
	if err != nil {
		return PublishPlan{}, err
	}
	plan.TotalBytes += int64(manifestSize)
	fanout := transaction.NewTransaction()
	dummy := script.Script(make([]byte, maxP2PKHUnlockingScript))
	zero := chainhash.Hash{}
	fanout.AddInput(&transaction.TransactionInput{SourceTXID: &zero, UnlockingScript: &dummy})
	for _, fee := range plan.PartFees {
		fanout.AddOutput(&transaction.TransactionOutput{Satoshis: fee, LockingScript: outputScript})
	}
	fanout.AddOutput(&transaction.TransactionOutput{Satoshis: plan.ManifestFee + DiscoveryMarkerSatoshis, LockingScript: outputScript})
	plan.FanoutFee, err = model.ComputeFee(fanout)
	if err != nil {
		return PublishPlan{}, err
	}
	plan.TotalBytes += int64(len(fanout.Bytes()))
	plan.Required = sum(plan.PartFees) + plan.ManifestFee + plan.DiscoverySatoshis + plan.FanoutFee
	return plan, nil
}

func mainnetP2PKHLock(value string) (*script.Script, error) {
	address, err := addrcheck.ParseP2PKHAddress(value)
	if err != nil {
		return nil, err
	}
	// Deliberately mainnet: signed releases are published on mainnet, whatever
	// network the node runs.
	canonical, err := script.NewAddressFromPublicKeyHash(address.PublicKeyHash, chainnet.For(chainnet.Mainnet).MainnetAddresses())
	if err != nil || canonical.AddressString != value {
		return nil, errors.New("address is not canonical mainnet P2PKH")
	}
	return p2pkh.Lock(address)
}

func dataSpendMetrics(data []byte, media, encoding, name string, model transaction.FeeModel) (uint64, int, error) {
	return dataSpendMetricsWithMarker(data, media, encoding, name, nil, model)
}

func dataSpendMetricsWithMarker(data []byte, media, encoding, name string, marker *script.Script, model transaction.FeeModel) (uint64, int, error) {
	locking, err := EncodeB(BRecord{data, []byte(media), []byte(encoding), []byte(name)})
	if err != nil {
		return 0, 0, err
	}
	tx := transaction.NewTransaction()
	dummy := script.Script(make([]byte, maxP2PKHUnlockingScript))
	zero := chainhash.Hash{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &zero, UnlockingScript: &dummy})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	if marker != nil {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: DiscoveryMarkerSatoshis, LockingScript: marker})
	}
	fee, err := model.ComputeFee(tx)
	return fee, len(tx.Bytes()), err
}

func EstimateFunding(partFees []uint64, manifestFee uint64, outputScript *script.Script, rate uint64) (uint64, error) {
	if outputScript == nil || rate == 0 {
		return 0, errors.New("invalid funding estimate")
	}
	tx := transaction.NewTransaction()
	dummy := script.Script(make([]byte, maxP2PKHUnlockingScript))
	zero := chainhash.Hash{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &zero, UnlockingScript: &dummy})
	for _, fee := range append(append([]uint64(nil), partFees...), manifestFee) {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: fee, LockingScript: outputScript})
	}
	model := &feemodel.SatoshisPerKilobyte{Satoshis: rate}
	fanoutFee, err := model.ComputeFee(tx)
	if err != nil {
		return 0, err
	}
	if fanoutFee > ^uint64(0)-sum(partFees)-manifestFee {
		return 0, errors.New("fee total overflow")
	}
	return fanoutFee + sum(partFees) + manifestFee, nil
}

func sum(values []uint64) (total uint64) {
	for _, value := range values {
		total += value
	}
	return
}
