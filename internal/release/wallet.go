package release

import sdk "github.com/bsv-blockchain/go-sdk/wallet"

const (
	WalletKeyID      = "1"
	WalletOriginator = "anvil-release"
)

var (
	WalletProtocol     = sdk.Protocol{SecurityLevel: sdk.SecurityLevelEveryAppAndCounterparty, Protocol: "anvil release signing"}
	WalletCounterparty = sdk.Counterparty{Type: sdk.CounterpartyTypeSelf}
)

// WalletParameters returns the fixed parameters for release signing operations.
func WalletParameters(privileged bool, reason string) sdk.EncryptionArgs {
	return sdk.EncryptionArgs{ProtocolID: WalletProtocol, KeyID: WalletKeyID, Counterparty: WalletCounterparty, Privileged: privileged, PrivilegedReason: reason}
}
