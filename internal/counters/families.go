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
	AdvertMints        = "advert_mints"
	OverlaySends       = "overlay_sends"
	GASPSyncRequests   = "gasp_sync_requests"
	RemoteRefusals     = "remote_refusals"
	MessagesForwarded  = "messages_forwarded"
	// MessagesForwardStale counts forwarded messages dropped as signed
	// longer ago than the acknowledgement window (operator only).
	MessagesForwardStale = "messages_forward_stale"
	// EnvelopesRelayedPrivate is the operator-only twin of EnvelopesRelayed:
	// envelopes sent to peers of a private peer class. Private-class traffic
	// is never counted into a public family.
	EnvelopesRelayedPrivate = "envelopes_relayed_private"
	// MessagesDeliveredPrivate is the operator-only twin of MessagesDelivered:
	// messages stored from a closed mesh or a private peer class. They never
	// count into the public family, so a later change of mode cannot expose
	// their total.
	MessagesDeliveredPrivate = "messages_delivered_private"
)

var standardSpecs = []Spec{
	{Name: BroadcastsAccepted, Public: true, Help: "transactions accepted by the broadcaster walk, not rejected"},
	{Name: OverlaySubmits, Public: true, Help: "overlay submits whose STEAK admitted at least one output, first time only"},
	{Name: LookupsAnswered, Public: true, Help: "overlay lookups answered (one family for the GET, mesh and BRC-24 paths)"},
	{Name: EnvelopesRelayed, Public: true, Help: "envelopes that reached at least one public-class peer (once per envelope)"},
	{Name: EnvelopesRelayedPrivate, Help: "envelopes that reached at least one private-class peer (operator only)"},
	{Name: MessagesDelivered, Public: true, Help: "messages stored for a recipient, not counting those that came through a closed mesh or private peer class"},
	{Name: MessagesDeliveredPrivate, Help: "messages stored for a recipient that came through a closed mesh or private peer class (operator only)"},
	{Name: ContentBytesServed, Public: true, Help: "content bytes written on GET (HEAD counts nothing)"},
	{Name: PaidRequests, Help: "payments accepted for node services (operator only: count x price would show earnings)"},
	{Name: AdvertMints, Help: "adverts minted for this node (operator only)"},
	{Name: OverlaySends, Help: "outbound overlay submits and propagations (operator only)"},
	{Name: GASPSyncRequests, Help: "outbound GASP sync requests (operator only)"},
	{Name: RemoteRefusals, Help: "remote 4xx and 5xx responses (operator only)"},
	{Name: MessagesForwarded, Help: "messages forwarded to remote nodes (operator only)"},
	{Name: MessagesForwardStale, Help: "forwarded messages dropped, neither stored nor relayed, for being signed longer ago than max(ttl_seconds, 3600) (operator only)"},
}

// Default is the node's registry. The hot-path counters below belong to it.
var Default = NewRegistry()

var (
	Broadcasts       = Default.Counter(BroadcastsAccepted)
	Submits          = Default.Counter(OverlaySubmits)
	Lookups          = Default.Counter(LookupsAnswered)
	Relayed          = Default.Counter(EnvelopesRelayed)
	Delivered        = Default.Counter(MessagesDelivered)
	DeliveredPrivate = Default.Counter(MessagesDeliveredPrivate)
	ContentBytes     = Default.Counter(ContentBytesServed)
	Paid             = Default.Counter(PaidRequests)
	RelayedPrivate   = Default.Counter(EnvelopesRelayedPrivate)
	Mints            = Default.Counter(AdvertMints)
	Outbound         = Default.Counter(OverlaySends)
	GASPRequests     = Default.Counter(GASPSyncRequests)
	Refusals         = Default.Counter(RemoteRefusals)
	Forwarded        = Default.Counter(MessagesForwarded)
	ForwardStale     = Default.Counter(MessagesForwardStale)
)

// Register declares a family on the Default registry.
func Register(spec Spec) *Counter { return Default.Register(spec) }

// Earn records sats earned through a payment method on the Default registry.
func Earn(method string, sats uint64) { Default.Earn(method, sats) }
