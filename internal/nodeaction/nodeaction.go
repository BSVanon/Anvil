// Package nodeaction holds the one label every wallet action the node creates
// itself carries. It is a leaf package so the overlay and storage advertisers
// can use it without importing the wallet.
package nodeaction

// Label is carried by the earnings sweep, the withdrawal, the SHIP/SLAP
// advertisements, the storage advertisements, their renewals and their
// revocations. It is how the node tells its own actions from one an operator
// created through POST /wallet/create-action, which the node never aborts
// (wallet.AbortNodeUnsignedActions).
const Label = "anvil-node-action"

// AdvertLabel is carried, next to Label, by a new SHIP/SLAP advertisement
// issuance only. It lets a reader tell the node's advertisement mints from its
// other own actions. Revocations do not carry it.
const AdvertLabel = "anvil-node-advert"

// AutomaticAdvertLabel ties automatic mints and withdrawals to their retained
// wallet references. Manual actions use their own label and recovery path.
const AutomaticAdvertLabel = "anvil-node-advert-automatic"

// ManualAdvertLabel identifies operator-requested SHIP/SLAP withdrawals.
const ManualAdvertLabel = "SHIP/SLAP manual revocation"
