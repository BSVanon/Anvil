package wallet

import "sync"

// potsLock is the one wallet-level lock over every change to the protected
// pots: gate insertions (direct, BRC-121, BRC-105 and its resume, relay) take
// it inside internalizeBasketOutput through the potLocker the API's wallet
// handle implements; the scanner takes it after its network fetches, builds the
// known set under it and inserts under it; Withdraw holds it from source
// selection until CreateAction has returned, when the source is reserved in
// the wallet and known to the scanner (spent_outpoints.go).
//
// Lock order: no holder makes a network call while this lock is held. The
// scanner fetches first; the toolbox's broadcast after an insertion is queued
// to its background broadcaster; Withdraw signs, sends and aborts after it
// released the lock. The withdraw mutex keeps one withdrawal at a time: it is
// taken before this lock and held to the end of Withdraw, and nothing else
// takes it. Only the payment-script store's lock and the toolbox storage may
// be taken while this lock is held, never the reverse: the gate claims a
// script, releases the store, then inserts. Nothing else nests under it.
type potsLock struct {
	mu       sync.Mutex
	withdraw sync.Mutex // one withdrawal at a time; taken before mu, held to the end
}

func newPotsLock() *potsLock { return &potsLock{} }

func (l *potsLock) Lock()   { l.mu.Lock() }
func (l *potsLock) Unlock() { l.mu.Unlock() }

// LockWithdraw and UnlockWithdraw bracket a whole withdrawal (withdraw.go).
func (l *potsLock) LockWithdraw()   { l.withdraw.Lock() }
func (l *potsLock) UnlockWithdraw() { l.withdraw.Unlock() }

// potLocker is implemented by a wallet handle that carries the pots lock, so
// an insertion made through it serializes with the scanner and Withdraw.
type potLocker interface {
	LockPots()
	UnlockPots()
}
