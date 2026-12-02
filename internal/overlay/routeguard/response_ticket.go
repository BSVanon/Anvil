package routeguard

import "context"

type responseTicketContextKey struct{}

// WithResponseTicket keeps the outer authenticated-route ticket reachable by
// a handler whose response will be buffered and signed after that handler returns.
func WithResponseTicket(ctx context.Context, ticket *Ticket) context.Context {
	return context.WithValue(ctx, responseTicketContextKey{}, ticket)
}

// ResponseTicket returns the outer ticket that remains live through signed flush.
func ResponseTicket(ctx context.Context) (*Ticket, bool) {
	ticket, ok := ctx.Value(responseTicketContextKey{}).(*Ticket)
	return ticket, ok && ticket != nil
}
