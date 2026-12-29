package overlayctx

import "context"

type requiredAncillaryBEEFKey struct{}

// WithRequiredAncillaryBEEF makes an incomplete ancillary load fail hydration.
func WithRequiredAncillaryBEEF(ctx context.Context) context.Context {
	return context.WithValue(ctx, requiredAncillaryBEEFKey{}, true)
}

func RequiresAncillaryBEEF(ctx context.Context) bool {
	return ctx.Value(requiredAncillaryBEEFKey{}) == true
}
