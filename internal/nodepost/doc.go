// Package nodepost journals the node wallet's own advertisement actions.
// An intent saves the wallet reference before signing. Submit checkpoints the
// signed Atomic BEEF and txid before any post. A settled entry keeps covering
// its names until local admission and tracker delivery finish. A mint is
// admitted and delivered at signing; a withdrawal only once it has settled as
// ours. A withdrawal of part of a journaled mint waits for that mint to
// finish, then is delivered only to the trackers that received it. A finished
// mint leaves a record of who took it (at most PublishedCap records), which
// RouteWithdrawal uses for later withdrawals of its outputs: the union, over a
// withdrawal's inputs, of each input's takers. A withdrawal of a v3.10.1 mint
// import's outputs, journaled or finished, also goes to the trackers the node
// publishes to now, because v3.10.1 did not keep the list of trackers that
// already took it. A v3.10.1 import that withdraws
// adverts publishes only once a proof shows its txid mined. A withdrawal lost
// to a competing spend stays journaled, covering its names.
//
// ErrPending and ErrDurability mean pending, repeat the same request.
// ErrNotWritten means this submission made no journal write. ErrNoChange
// means there is no wallet change. ErrTooLarge means a signed manual
// withdrawal does not fit the manual limit and nothing was written. A caller
// may abort only when it can prove the action has never been posted.
//
// Run processes durable entries at startup and on subsequent blocks.
// RetryDelivery handles local admission and remote delivery. Status and Doctor
// expose operator-only information. Offline recovery requires the same
// exclusive data directory lock held by the daemon.
package nodepost
