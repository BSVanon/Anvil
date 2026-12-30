package overlayctx

import "context"

type bootAdmissionKey struct{}

// WithBootAdmission marks admission reconstructed from legacy stored outputs.
func WithBootAdmission(ctx context.Context) context.Context {
	return context.WithValue(ctx, bootAdmissionKey{}, true)
}

func IsBootAdmission(ctx context.Context) bool {
	return ctx.Value(bootAdmissionKey{}) == true
}
