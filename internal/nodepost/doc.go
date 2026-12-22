// Package nodepost journals the node wallet's own signed advertisement actions.
// Callers build and sign with noSend, then pass signed Atomic BEEF, the wallet
// reference, and all inputs to Submit. Submit returns a txid only after the
// record is durable. ErrPending and ErrDurability map to HTTP 503 with
// "pending, repeat the same request". ErrNotWritten means this submission
// made no journal write. Callers can report this as unavailable without
// claiming that a new entry is pending. ErrNoChange means there is no wallet
// change. On ErrNoChange the caller aborts its own never-posted wallet action.
// Check Pending before creating an action
// and serialize action creation and Submit for each key. Treat an unavailable
// journal as pending for every key.
//
// Run processes durable entries at startup and on subsequent blocks. Status
// and Doctor expose operator-only information. Offline recovery requires the
// same exclusive data directory lock held by the daemon.
package nodepost
