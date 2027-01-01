package health

const (
	IdentityEvidenceClosed   = "closed"
	IdentityEvidenceComplete = "complete"
	IdentityEvidenceFailed   = "failed"
)

type IdentitySweepCounts struct {
	Examined  int `json:"sweep_examined"`
	Removed   int `json:"sweep_removed"`
	Transient int `json:"sweep_transient"`
}

// IdentityEvidenceStatus reports boot outcomes and current durable evidence counts.
type IdentityEvidenceStatus struct {
	IdentitySweepCounts
	CleanupIDsCleaned        int64  `json:"cleanup_ids_cleaned"`
	CleanupSiblingsWithheld  int64  `json:"cleanup_siblings_withheld"`
	CleanupTransient         int64  `json:"cleanup_transient"`
	CleanupMissingRevocation int64  `json:"cleanup_missing_revocation"`
	State                    string `json:"state"`
	Disabled                 bool   `json:"-"`
	Paired                   int    `json:"paired"`
	Promoted                 int    `json:"promoted"`
	Repaired                 int    `json:"repaired"`
	Refused                  int    `json:"refused"`
	PendingResolved          int    `json:"pending_resolved"`
	Orphans                  int    `json:"orphans"`
	SiblingsWithheld         int    `json:"siblings_withheld"`
	Unkeyed                  int    `json:"unkeyed"`
	Unresolved               int    `json:"unresolved"`
	PermanentlyUnresolved    int    `json:"permanently_unresolved"`
	Pending                  int    `json:"pending"`
	CountsReadable           bool   `json:"counts_readable"`
	RIDMismatch              uint64 `json:"identity_rid_mismatch"`
	StrayRVO                 uint64 `json:"stray_rvo"`
}
