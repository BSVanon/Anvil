package releasechain

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/BSVanon/Anvil/internal/addrcheck"
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	feemodel "github.com/bsv-blockchain/go-sdk/transaction/fee_model"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

const maxP2PKHUnlockingScript = 108

type FundingOutpoint struct {
	Txid     string `json:"txid"`
	Vout     uint32 `json:"vout"`
	Satoshis uint64 `json:"satoshis"`
}
type SignedTransaction struct {
	Kind, Name, RawHex, EFHex, Txid string
	Fee                             uint64
}
type BuildResult struct {
	Transactions []SignedTransaction
	ManifestTxid string
	Funding      []FundingOutpoint
	TotalFee     uint64
	Change       uint64
}

type partSpec struct {
	binary, number int
	offset         int64
	length         int
	fee            uint64
}

func FundingAddress(key *ec.PrivateKey) (*script.Address, *script.Script, error) {
	if key == nil {
		return nil, nil, errors.New("funding key is nil")
	}
	// Deliberately mainnet: signed releases are published on mainnet, whatever
	// network the node runs.
	address, err := script.NewAddressFromPublicKey(key.PubKey(), chainnet.For(chainnet.Mainnet).MainnetAddresses())
	if err != nil {
		return nil, nil, err
	}
	lock, err := p2pkh.Lock(address)
	return address, lock, err
}

func BuildRelease(fundingTx *transaction.Transaction, key *ec.PrivateKey, changeAddress, discoveryAddress string, rate uint64, base Manifest, prepared []PreparedBinary, partSize int) (*BuildResult, error) {
	if fundingTx == nil || key == nil || rate == 0 {
		return nil, errors.New("build dependencies are incomplete")
	}
	address, fundingLock, err := FundingAddress(key)
	if err != nil {
		return nil, err
	}
	if changeAddress == "" {
		changeAddress = address.AddressString
	}
	change, err := addrcheck.ParseP2PKHAddress(changeAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid change address: %w", err)
	}
	changeLock, err := p2pkh.Lock(change)
	if err != nil {
		return nil, err
	}
	discoveryLock, err := mainnetP2PKHLock(discoveryAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid discovery address: %w", err)
	}
	unlock, err := p2pkh.Unlock(key, nil)
	if err != nil {
		return nil, err
	}
	model := &feemodel.SatoshisPerKilobyte{Satoshis: rate}

	base.Binaries = make([]ManifestBinary, len(prepared))
	var specs []partSpec
	var childFees uint64
	for bi, preparedBinary := range prepared {
		base.Binaries[bi] = preparedBinary.ManifestBinary
		for pi := range preparedBinary.Parts {
			offset := int64(pi * partSize)
			length := partSize
			if remain := preparedBinary.CompressedSize - offset; remain < int64(length) {
				length = int(remain)
			}
			fee, feeErr := dataSpendFee(make([]byte, length), PartMediaType, PartEncoding, fmt.Sprintf("%s.zst.%03d", preparedBinary.Name, pi+1), model)
			if feeErr != nil {
				return nil, feeErr
			}
			specs = append(specs, partSpec{bi, pi, offset, length, fee})
			childFees += fee
			base.Binaries[bi].Parts[pi] = fmt.Sprintf("%064x", len(specs))
		}
	}
	placeholder, err := EncodeManifest(base)
	if err != nil {
		return nil, err
	}
	manifestFee, _, err := dataSpendMetricsWithMarker(placeholder, ManifestMediaType, ManifestEncoding, "anvil-"+base.Tag+"-manifest.json", discoveryLock, model)
	if err != nil {
		return nil, err
	}
	childFees += manifestFee + DiscoveryMarkerSatoshis

	fanout := transaction.NewTransaction()
	var fundingTotal uint64
	result := &BuildResult{}
	for vout, output := range fundingTx.Outputs {
		if output.LockingScript == nil || !bytes.Equal(output.LockingScript.Bytes(), fundingLock.Bytes()) {
			continue
		}
		fanout.AddInputFromTx(fundingTx, uint32(vout), unlock)
		fundingTotal += output.Satoshis
		result.Funding = append(result.Funding, FundingOutpoint{fundingTx.TxID().String(), uint32(vout), output.Satoshis})
	}
	if len(result.Funding) == 0 {
		return nil, errors.New("funding transaction has no output for the funding address")
	}
	for _, spec := range specs {
		fanout.AddOutput(&transaction.TransactionOutput{Satoshis: spec.fee, LockingScript: fundingLock})
	}
	fanout.AddOutput(&transaction.TransactionOutput{Satoshis: manifestFee + DiscoveryMarkerSatoshis, LockingScript: fundingLock})
	feeNoChange, err := maximumFee(fanout, model)
	if err != nil {
		return nil, err
	}
	if fundingTotal < childFees+feeNoChange {
		return nil, fmt.Errorf("insufficient funds: shortfall %d satoshis", childFees+feeNoChange-fundingTotal)
	}
	fanoutFee := feeNoChange
	if fundingTotal > childFees+feeNoChange {
		fanout.AddOutput(&transaction.TransactionOutput{LockingScript: changeLock})
		feeWithChange, feeErr := maximumFee(fanout, model)
		if feeErr != nil {
			return nil, feeErr
		}
		if fundingTotal >= childFees+feeWithChange+1 {
			fanoutFee = feeWithChange
			result.Change = fundingTotal - childFees - fanoutFee
			fanout.Outputs[len(fanout.Outputs)-1].Satoshis = result.Change
		} else {
			fanout.Outputs = fanout.Outputs[:len(fanout.Outputs)-1]
			fanoutFee = fundingTotal - childFees
		}
	}
	if err := fanout.Sign(); err != nil {
		return nil, fmt.Errorf("sign fan-out: %w", err)
	}
	result.TotalFee = fanoutFee
	if err := appendSigned(result, "fanout", "fan-out", fanout, fanoutFee, rate); err != nil {
		return nil, err
	}

	for index, spec := range specs {
		preparedBinary := prepared[spec.binary]
		data, readErr := readPart(preparedBinary.CompressedPath, spec.offset, spec.length)
		if readErr != nil {
			return nil, readErr
		}
		name := fmt.Sprintf("%s.zst.%03d", preparedBinary.Name, spec.number+1)
		part, buildErr := buildDataSpend(fanout, uint32(index), key, data, PartMediaType, PartEncoding, name, nil)
		if buildErr != nil {
			return nil, buildErr
		}
		base.Binaries[spec.binary].Parts[spec.number] = part.TxID().String()
		result.TotalFee += spec.fee
		if err := appendSigned(result, "part", name, part, spec.fee, rate); err != nil {
			return nil, err
		}
	}
	manifestData, err := EncodeManifest(base)
	if err != nil {
		return nil, err
	}
	manifestName := "anvil-" + base.Tag + "-manifest.json"
	manifestTx, err := buildDataSpend(fanout, uint32(len(specs)), key, manifestData, ManifestMediaType, ManifestEncoding, manifestName, discoveryLock)
	if err != nil {
		return nil, err
	}
	result.TotalFee += manifestFee
	result.ManifestTxid = manifestTx.TxID().String()
	if err := appendSigned(result, "manifest", manifestName, manifestTx, manifestFee, rate); err != nil {
		return nil, err
	}
	return result, nil
}

func dataSpendFee(data []byte, media, encoding, name string, model transaction.FeeModel) (uint64, error) {
	locking, err := EncodeB(BRecord{data, []byte(media), []byte(encoding), []byte(name)})
	if err != nil {
		return 0, err
	}
	tx := transaction.NewTransaction()
	dummy := script.Script(make([]byte, maxP2PKHUnlockingScript))
	zero := chainhash.Hash{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &zero, UnlockingScript: &dummy})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	return model.ComputeFee(tx)
}

func maximumFee(tx *transaction.Transaction, model transaction.FeeModel) (uint64, error) {
	copy := tx.Clone()
	for _, input := range copy.Inputs {
		dummy := script.Script(make([]byte, maxP2PKHUnlockingScript))
		input.UnlockingScript, input.UnlockingScriptTemplate = &dummy, nil
	}
	return model.ComputeFee(copy)
}

func buildDataSpend(source *transaction.Transaction, vout uint32, key *ec.PrivateKey, data []byte, media, encoding, name string, discoveryLock *script.Script) (*transaction.Transaction, error) {
	locking, err := EncodeB(BRecord{data, []byte(media), []byte(encoding), []byte(name)})
	if err != nil {
		return nil, err
	}
	unlock, err := p2pkh.Unlock(key, nil)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(source, vout, unlock)
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	if discoveryLock != nil {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: DiscoveryMarkerSatoshis, LockingScript: discoveryLock})
	}
	if err := tx.Sign(); err != nil {
		return nil, err
	}
	return tx, nil
}

func appendSigned(result *BuildResult, kind, name string, tx *transaction.Transaction, fee, rate uint64) error {
	raw := tx.Bytes()
	required, err := (&feemodel.SatoshisPerKilobyte{Satoshis: rate}).ComputeFee(tx)
	if err != nil {
		return err
	}
	if fee < required {
		return fmt.Errorf("%s transaction fee %d does not meet %d sat/kB", BoundedQuote(name), fee, rate)
	}
	ef, err := tx.EF()
	if err != nil {
		return err
	}
	result.Transactions = append(result.Transactions, SignedTransaction{kind, name, hex.EncodeToString(raw), hex.EncodeToString(ef), tx.TxID().String(), fee})
	return nil
}

func readPart(path string, offset int64, length int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	b := make([]byte, length)
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, err
	}
	return b, nil
}
