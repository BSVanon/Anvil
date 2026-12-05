package wallet

import "sync"

// potsLock is the one wallet-level lock over every change to the protected
// pots: gate insertions (direct, BRC-121, BRC-105 and its resume, relay) take
// it inside internalizeBasketOutput through the potLocker the API's wallet
// handle implements; the scanner takes it after its network fetches, builds the
// known set under it and inserts under it; Withdraw holds it from source
// selection to the signed send.
//
// Lock order: the scanner and the gates make no network call while this lock
// is held (the scanner fetches first; the toolbox's broadcast after an
// insertion is queued to its background broadcaster). Withdraw is the one
// holder whose send runs under it: its source is only committed by the signed
// send, so the lock covers it, bounded by the toolbox's broadcast timeout.
// Only the payment-script store's lock and the toolbox storage may be taken
// while it is held, never the reverse: the gate claims a script, releases the
// store, then inserts. Nothing else nests under it.
type potsLock struct{ mu sync.Mutex }

func newPotsLock() *potsLock { return &potsLock{} }

func (l *potsLock) Lock()   { l.mu.Lock() }
func (l *potsLock) Unlock() { l.mu.Unlock() }

// potLocker is implemented by a wallet handle that carries the pots lock, so
// an insertion made through it serializes with the scanner and Withdraw.
type potLocker interface {
	LockPots()
	UnlockPots()
}
