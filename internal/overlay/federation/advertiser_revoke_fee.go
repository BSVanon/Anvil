package federation

import (
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	feemodel "github.com/bsv-blockchain/go-sdk/transaction/fee_model"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
)

// EstimateAdvertisementRevokeFee uses the wallet's default fee rate and sizes
// the PushDrop inputs plus one P2PKH funding input and change output. The
// wallet may choose different funding inputs or change when building the spend.
func EstimateAdvertisementRevokeFee(count int) (uint64, error) {
	tx := transaction.NewTransaction()
	pushDropScript := make(script.Script, (&pushdrop.Unlocker{}).EstimateLength())
	for i := 0; i < count; i++ {
		tx.AddInput(&transaction.TransactionInput{UnlockingScript: &pushDropScript})
	}
	funding := make(script.Script, 108)
	tx.AddInput(&transaction.TransactionInput{UnlockingScript: &funding})
	change := make(script.Script, 25)
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &change})
	rate := uint64(defs.DefaultFeeModel().Value) // #nosec G115 -- the default is a fixed positive rate.
	return (&feemodel.SatoshisPerKilobyte{Satoshis: rate}).ComputeFee(tx)
}
