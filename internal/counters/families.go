package counters

// The families wired into the node. Each is registered on the Default
// registry, and on every registry built by NewRegistry. Later bricks
// register their own (counters.go).
const (
	BroadcastsAccepted = "broadcasts_accepted"
	OverlaySubmits     = "overlay_submits_admitted"
	LookupsAnswered    = "lookups_answered"
	EnvelopesRelayed   = "envelopes_relayed"
	MessagesDelivered  = "messages_delivered"
	ContentBytesServed = "content_bytes_served"
	PaidRequests       = "paid_requests"
	// EnvelopesRelayedPrivate is the operator-only twin of EnvelopesRelayed:
	// envelopes sent to peers of a private peer class. Private-class traffic
	// is never counted into a public family.
	EnvelopesRelayedPrivate = "envelopes_relayed_private"
)

var standardSpecs = []Spec{
	{Name: BroadcastsAccepted, Public: true, Help: "transactions accepted by the broadcaster walk, not rejected"},
	{Name: OverlaySubmits, Public: true, Help: "overlay submits whose STEAK admitted at least one output, first time only"},
	{Name: LookupsAnswered, Public: true, Help: "overlay lookups answered (one family for the GET, mesh and BRC-24 paths)"},
	{Name: EnvelopesRelayed, Public: true, Help: "envelopes that reached at least one public-class peer (once per envelope)"},
	{Name: EnvelopesRelayedPrivate, Help: "envelopes that reached at least one private-class peer (operator only)"},
	{Name: MessagesDelivered, Public: true, Help: "messages stored for a recipient"},
	{Name: ContentBytesServed, Public: true, Help: "content bytes written on GET (HEAD counts nothing)"},
	{Name: PaidRequests, Help: "payments accepted for node services (operator only: count x price would show earnings)"},
}

// Default is the node's registry. The hot-path counters below belong to it.
var Default = NewRegistry()

var (
	Broadcasts     = Default.Counter(BroadcastsAccepted)
	Submits        = Default.Counter(OverlaySubmits)
	Lookups        = Default.Counter(LookupsAnswered)
	Relayed        = Default.Counter(EnvelopesRelayed)
	Delivered      = Default.Counter(MessagesDelivered)
	ContentBytes   = Default.Counter(ContentBytesServed)
	Paid           = Default.Counter(PaidRequests)
	RelayedPrivate = Default.Counter(EnvelopesRelayedPrivate)
)

// Register declares a family on the Default registry.
func Register(spec Spec) *Counter { return Default.Register(spec) }

// Earn records sats earned through a payment method on the Default registry.
func Earn(method string, sats uint64) { Default.Earn(method, sats) }
