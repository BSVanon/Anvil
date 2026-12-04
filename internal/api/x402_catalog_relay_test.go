package api

// The owner relay mounts its BRC-31 route the same way the queue owner routes
// are mounted: through a wrapped handler the scan cannot read.
func init() {
	unclassifiedAllowed["relay_owner.go|\"/relay/q\""] = "BRC-31 authenticated owner relay route; payment headers pass to the destination, the node takes no payment"
}
