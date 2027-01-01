package health

const (
	IdentityIndexClosed      = "closed"
	IdentityIndexUnconverted = "unconverted"
	IdentityIndexConverting  = "converting"
	IdentityIndexVerifying   = "verifying"
	IdentityIndexRetrying    = "retrying"
	IdentityIndexDirty       = "dirty"
	IdentityIndexReady       = "ready"
)

// IdentityIndexStatus contains only aggregate operator diagnostics.
type IdentityIndexStatus struct {
	State, Outcome                                                    string
	Rules, Converted, Indexed, Rewritten, Cleared, ClearRefused       int
	Removed, Unreadable, Unpaired, Transient, Conflicts, WriteRefused int
	ReplayWithheld, RevokedWithheld, NotIdentity, Refused             int
	Gone, Revocations, Withheld, NextRetrySeconds                     int
	CountsReadable                                                    bool
}
