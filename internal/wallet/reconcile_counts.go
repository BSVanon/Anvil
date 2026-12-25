package wallet

// ReconcileCounts is one cycle's counts, or their running totals. It holds
// counts only: no txid, amount or address.
//
// The backfill's counts (reconcile_backfill.go): Relinquished and
// RelinquishWaiting are outputs of dead transactions released from funding,
// or left listed for a later cycle (reserved by an action in flight, or a
// release the toolbox did not apply); FailedUnproven, FailedLive and
// BackfillProven are failed transactions with no dead record that the
// evidence did not prove dead, that are mined, seen or spent by themselves,
// or that it proved dead. Malleated counts conflicts that are T's own
// malleated twin, left alone. Stranded counts the stranded outpoints first
// recorded this cycle; the snapshot's Stranded is their running gauge.
// BadProof counts stored proofs read since the last cycle that could not be
// used. BackfillErrors counts the backfill's rows left alone on a fault;
// Errors is the pending pass's. WaitingFailedParent counts the pending
// rows of WaitingParent whose unresolved parent the toolbox failed without
// a dead record. BackfillTerminalSkipped counts failed transactions skipped
// unloaded on a terminal mark that held, BackfillTerminalMarked those marked
// terminal, and BackfillTerminalDropped the marks found no longer holding
// (reconcile_terminal.go); a skipped row is still counted backfill_examined
// and failed_unproven, as its examination counted it.
type ReconcileCounts struct {
	Examined            int   `json:"examined"`
	Mined               int   `json:"mined"`
	FailedConflict      int   `json:"failed_conflict"`
	FailedAncestry      int   `json:"failed_ancestry"`
	WaitingShallow      int   `json:"waiting_shallow"`
	Seen                int   `json:"seen"`
	Unknown             int   `json:"unknown"`
	Errors              int   `json:"errors"`
	Relinquished        int   `json:"relinquished"`
	RelinquishWaiting   int   `json:"relinquish_waiting"`
	Backlog             int64 `json:"backlog"`
	Stranded            int   `json:"stranded"`
	Self                int   `json:"self"`
	WaitingParent       int   `json:"waiting_parent"`
	WaitingFailedParent int   `json:"waiting_failed_parent"`
	Contradictions      int   `json:"contradictions"`
	Malleated           int   `json:"malleated"`
	Swept               int   `json:"swept"` // re-posts walked and answered: accepted plus refused
	SweptAccepted       int   `json:"swept_accepted"`
	SweptRefused        int   `json:"swept_refused"`
	Young               int   `json:"young"`
	Terminal            int   `json:"terminal"`
	TooWide             int   `json:"too_wide"`     // rows wider than a whole cycle's lookup budget
	LookupShort         int   `json:"lookup_short"` // rows not wide, but over a budget below the minimum
	// ConflictMoved counts detected pin mismatches: a conflict's block was no
	// longer on the local chain at the conflict depth (reconcile_pin.go). One
	// record can be counted more than once in a cycle, for example by the fast
	// path and then by the backfill.
	ConflictMoved int `json:"conflict_moved"`
	// The reorg handling's (reconcile_reorg.go): completed rows whose block
	// left the chain examined again, orphaned blocks handed to the toolbox,
	// and catch-up steps refused for naming too many. Mined, FailedConflict,
	// FailedAncestry and the other outcomes include its rows.
	ReorgExamined int `json:"reorg_examined"`
	ReorgBlocks   int `json:"reorg_blocks"`
	ReorgRefused  int `json:"reorg_refused"`
	// HoldsDropped counts lookup holds not stored because the hold table
	// was full of live holds (reconcile_backoff.go): their lookups are asked
	// again next cycle.
	HoldsDropped     int   `json:"holds_dropped"`
	HandlerPanics    int   `json:"handler_panics"`
	BackfillExamined int   `json:"backfill_examined"`
	BackfillProven   int   `json:"backfill_proven"`
	BackfillErrors   int   `json:"backfill_errors"`
	FailedUnproven   int   `json:"failed_unproven"`
	FailedLive       int   `json:"failed_live"`
	BadProof         int   `json:"bad_proof"`
	Lookups          int   `json:"lookups"`
	ToolboxLines     int64 `json:"toolbox_lines"`

	BackfillTerminalSkipped int `json:"backfill_terminal_skipped"`
	BackfillTerminalMarked  int `json:"backfill_terminal_marked"`
	BackfillTerminalDropped int `json:"backfill_terminal_dropped"`
}

func (t *ReconcileCounts) add(c ReconcileCounts) {
	t.Examined += c.Examined
	t.Mined += c.Mined
	t.FailedConflict += c.FailedConflict
	t.FailedAncestry += c.FailedAncestry
	t.WaitingShallow += c.WaitingShallow
	t.Seen += c.Seen
	t.Unknown += c.Unknown
	t.Errors += c.Errors
	t.Relinquished += c.Relinquished
	t.RelinquishWaiting += c.RelinquishWaiting
	t.Stranded += c.Stranded
	t.Self += c.Self
	t.WaitingParent += c.WaitingParent
	t.WaitingFailedParent += c.WaitingFailedParent
	t.Contradictions += c.Contradictions
	t.Malleated += c.Malleated
	t.Swept += c.Swept
	t.SweptAccepted += c.SweptAccepted
	t.SweptRefused += c.SweptRefused
	t.Young += c.Young
	t.Terminal += c.Terminal
	t.TooWide += c.TooWide
	t.LookupShort += c.LookupShort
	t.ConflictMoved += c.ConflictMoved
	t.ReorgExamined += c.ReorgExamined
	t.ReorgBlocks += c.ReorgBlocks
	t.ReorgRefused += c.ReorgRefused
	t.HoldsDropped += c.HoldsDropped
	t.HandlerPanics += c.HandlerPanics
	t.BackfillExamined += c.BackfillExamined
	t.BackfillProven += c.BackfillProven
	t.BackfillErrors += c.BackfillErrors
	t.FailedUnproven += c.FailedUnproven
	t.FailedLive += c.FailedLive
	t.BadProof += c.BadProof
	t.Lookups += c.Lookups
	t.ToolboxLines += c.ToolboxLines
	t.BackfillTerminalSkipped += c.BackfillTerminalSkipped
	t.BackfillTerminalMarked += c.BackfillTerminalMarked
	t.BackfillTerminalDropped += c.BackfillTerminalDropped
	t.Backlog = c.Backlog
}
