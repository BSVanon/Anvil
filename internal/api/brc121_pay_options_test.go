package api

import ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

// brc121Pay says how to build one payment; the zero value is the reference
// client's payment.
type brc121Pay struct {
	paymentVout int           // put the paid output after this many fixture outputs
	payTo       *ec.PublicKey // pay this key instead of the derived one
	inputs      int           // inputs to spend, 1 when 0
	wrongSig    bool          // sign with a key the spent outputs do not name
	plain       bool          // send a V2 BEEF, not an Atomic BEEF
	unrelated   bool          // add a transaction outside the payment's ancestry
	extra       []paidOut     // additional outputs, such as an owner toll
}
