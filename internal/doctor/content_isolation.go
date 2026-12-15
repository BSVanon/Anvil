package doctor

import (
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
)

const contentIsolationTestOutpoint = "0000000000000000000000000000000000000000000000000000000000000000_0"

var (
	ErrContentIsolationRedirect         = errors.New("isolated content host redirected")
	ErrContentIsolationAccessControlled = errors.New("isolated content identity is priced or gated")
)

const (
	ContentIsolationStateConfirmed        = "confirmed"
	ContentIsolationStateRedirect         = "redirect"
	ContentIsolationStateAccessControlled = "access_controlled"
	ContentIsolationStateIdentityMismatch = "identity_mismatch"
	ContentIsolationStateUnreachable      = "unreachable"
)

// ContentIsolationResult checks that the configured wildcard reaches this
// node, including TLS termination, by comparing its public identity document.
func ContentIsolationResult(ctx context.Context, inputs Inputs) Result {
	if inputs.ContentIsolatedHost == "" {
		return skippedResult("content.isolated_host", CodeNotApplicable)
	}
	fields := map[string]any{"host": inputs.ContentIsolatedHost}
	if inputs.IsolationProbe == nil || inputs.NodeIdentity == "" {
		return Result{ID: "content.isolated_host", Status: StatusWarn, Code: CodeUnavailable, Fields: fields}
	}
	label, err := content.EncodeLabel(contentIsolationTestOutpoint)
	if err != nil {
		return Result{ID: "content.isolated_host", Status: StatusWarn, Code: CodeUnavailable, Fields: fields}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	identity, err := inputs.IsolationProbe(probeCtx, "https://"+label+"."+inputs.ContentIsolatedHost+"/.well-known/identity")
	if err != nil || identity != inputs.NodeIdentity {
		code := CodeUnavailable
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			code = CodeTimeout
		}
		state := ContentIsolationStateUnreachable
		switch {
		case errors.Is(err, ErrContentIsolationRedirect):
			state = ContentIsolationStateRedirect
		case errors.Is(err, ErrContentIsolationAccessControlled):
			state = ContentIsolationStateAccessControlled
		case err == nil && identity != inputs.NodeIdentity:
			state = ContentIsolationStateIdentityMismatch
		}
		fields["state"] = state
		return Result{ID: "content.isolated_host", Status: StatusWarn, Code: code, Fields: fields}
	}
	fields["state"] = ContentIsolationStateConfirmed
	return Result{ID: "content.isolated_host", Status: StatusOK, Fields: fields}
}
