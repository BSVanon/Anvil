package api

// The web push device routes are BRC-31 authenticated owner routes, not paid
// routes; the catalog scan cannot classify their mount calls.
func init() {
	for _, path := range []string{"/registerDevice", "/unregisterDevice", "/devices"} {
		unclassifiedAllowed["push_owner.go|\""+path+"\""] = "BRC-31 authenticated device route, not payment"
	}
}
