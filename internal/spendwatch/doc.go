// Package spendwatch watches a bounded set of outpoints and reports
// candidate spends of them to the subsystems that asked (each an "owner").
//
// A spend is learned from three sources, cheapest first:
//
//  1. Observe: every transaction this node broadcasts or relays is checked
//     against the watched set, one map lookup per input.
//  2. Hint: a peer's claim that an outpoint was spent by a given txid.
//  3. A poll of one or more outside providers' spent-output endpoints for
//     each watched outpoint (see resolve, in providers.go), every
//     PollInterval with ±20% jitter.
//
// It never scans P2P blocks or the mempool for spends: finding a spend that
// way means reading every transaction the network carries, a cost that grows
// with the whole chain rather than with the few outpoints being watched.
//
// Observe and Hint report an unverified candidate: nothing here checks that
// the named transaction exists, is valid or spends the outpoint — the owner
// verifies it (OnSpent). Check and the poll loop (source 3) are different:
// neither ever reports spent=true or dispatches a spend unless a provider's
// claim passes script verification first (Config.Verifier; without one,
// every claimed spend fails closed).
//
// # Pacing
//
// Every lookup Check or the poll loop starts first waits on this package's
// own limiter, Config.RequestGap apart (default one second), bounded by the
// lookup's ctx. With Config.Providers set, the providers are then asked in
// their configured order without waiting; one whose gate refuses right now
// is skipped. If none gave a usable answer and at least one was skipped
// only for pacing (its gap, or a cool-down after a 429), the lookup waits,
// bounded by ctx, until one of those frees, and asks it. A provider's daily
// cap is never waited on. Pacing can delay an answer; it is never itself an
// answer.
//
// # Context
//
// A lookup whose ctx ends returns ctx's error, never "unspent", and nothing
// is cached. A claimed spend that fails to verify because ctx ended is a
// ctx error, not an unverifiable claim.
//
// # Second opinion
//
// A usable "unspent" gets one second opinion, from the next provider after
// it in the configured order (never wrapping around) that can name a spend
// (txsource.CanNameSpend), and only when that provider's gate allows it
// right now. It has its own deadline of at most three seconds, never past
// the lookup's ctx, and is skipped when the lookup's ctx has less time left
// than that. Only a verified spend overrides the first answer; anything
// else, the second opinion's deadline included, leaves it standing.
//
// # Remaining risk
//
// Verification proves a claimed spend; nothing can prove an absence. A
// provider that wrongly answers "unspent" (hostile, buggy or behind the
// chain) is believed, past the one second opinion above when one is taken,
// until a later check: up to five minutes from Check's cache, or the next
// poll. Likewise a genuine spend whose claim cannot be verified right now
// (its transactions not yet fetchable) is missed until a later poll or
// recheck. Either way a spend can be noticed late; none is ever invented.
package spendwatch
