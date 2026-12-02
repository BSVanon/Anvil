// Package provenance carries overlay ingress and requester classifications
// through context without adding anything to the canonical overlay wire.
package provenance

import "context"

// Ingress identifies how an output entered this node.
type Ingress uint8

const (
	IngressPublic Ingress = iota + 1
	IngressMember
)

type ingressKey struct{}

// WithIngress returns a context carrying an explicit output ingress.
func WithIngress(ctx context.Context, ingress Ingress) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ingressKey{}, ingress)
}

// IngressFrom returns a valid explicit ingress marker, when present.
func IngressFrom(ctx context.Context) (Ingress, bool) {
	if ctx == nil {
		return 0, false
	}
	ingress, ok := ctx.Value(ingressKey{}).(Ingress)
	if !ok || ingress != IngressPublic && ingress != IngressMember {
		return 0, false
	}
	return ingress, true
}

// Requester identifies the trust floor of a storage read made for a remote
// requester. Reads without a marker are engine-internal and remain unchanged.
type Requester uint8

const (
	RequesterPublic Requester = iota + 1
	// RequesterMember is reserved for the authenticated route added by MD2.
	RequesterMember
)

type requesterKey struct{}

// WithRequester returns a context carrying a requester classification.
func WithRequester(ctx context.Context, requester Requester) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requesterKey{}, requester)
}

// RequesterFrom returns a valid requester marker, when present.
func RequesterFrom(ctx context.Context) (Requester, bool) {
	if ctx == nil {
		return 0, false
	}
	requester, ok := ctx.Value(requesterKey{}).(Requester)
	if !ok || requester != RequesterPublic && requester != RequesterMember {
		return 0, false
	}
	return requester, true
}

// IsPublicRequest reports whether storage is reading on behalf of a public
// GASP requester.
func IsPublicRequest(ctx context.Context) bool {
	requester, ok := RequesterFrom(ctx)
	return ok && requester == RequesterPublic
}
