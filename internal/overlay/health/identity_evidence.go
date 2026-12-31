package health

const (
	IdentityEvidenceClosed   = "closed"
	IdentityEvidenceComplete = "complete"
	IdentityEvidenceFailed   = "failed"
)

// IdentityEvidenceStatus reports boot outcomes and current durable evidence counts.
type IdentityEvidenceStatus struct {
	State                 string `json:"state"`
	Disabled              bool   `json:"-"`
	Paired                int    `json:"paired"`
	Promoted              int    `json:"promoted"`
	Repaired              int    `json:"repaired"`
	Refused               int    `json:"refused"`
	PendingResolved       int    `json:"pending_resolved"`
	Orphans               int    `json:"orphans"`
	SiblingsWithheld      int    `json:"siblings_withheld"`
	Unkeyed               int    `json:"unkeyed"`
	Unresolved            int    `json:"unresolved"`
	PermanentlyUnresolved int    `json:"permanently_unresolved"`
	Pending               int    `json:"pending"`
	CountsReadable        bool   `json:"counts_readable"`
	RIDMismatch           uint64 `json:"identity_rid_mismatch"`
}
