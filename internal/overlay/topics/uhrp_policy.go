package topics

import (
	"context"
	"sync/atomic"

	anvilov "github.com/BSVanon/Anvil/internal/overlay"
)

// UHRPNoticeHeader is the response header a submit route sets when a
// tm_uhrp submission carried a legacy advert. The STEAK stays canonical;
// this header is how an app still emitting the legacy form learns of it.
const UHRPNoticeHeader = "X-Overlay-Notice"

// UHRPLegacyRefusedNotice is the fixed value of UHRPNoticeHeader for a
// legacy UHRP advert this node refused (overlay.uhrp_legacy_admit = false).
const UHRPLegacyRefusedNotice = "uhrp_legacy_refused"

// UHRPLegacyDeprecatedNotice is the fixed value of UHRPNoticeHeader for a
// legacy UHRP advert this node admitted from a current submission: BRC-26
// defines only the signed PushDrop advert, and v4 refuses the legacy form.
const UHRPLegacyDeprecatedNotice = "uhrp_legacy_deprecated"

type currentSubmissionKey struct{}
type uhrpNoticeKey struct{}

// legacySubmits counts current submits that admitted a legacy advert since
// the process started (the overlay.uhrp_legacy doctor row).
var legacySubmits atomic.Int64

// UHRPLegacySubmits is the number of current (not GASP or journal) submits
// answered since start that admitted a legacy UHRP advert.
func UHRPLegacySubmits() int { return int(legacySubmits.Load()) }

// CountUHRPLegacySubmit records one answered current submit that admitted a
// legacy advert (a submit route calls it when it sends the deprecation
// notice).
func CountUHRPLegacySubmit() { legacySubmits.Add(1) }

// WithCurrentSubmission marks ctx as a submission that is new to this node
// (a public submit, as opposed to a historical one delivered by GASP sync or
// a federation journal). Only these are subject to the legacy UHRP policy.
func WithCurrentSubmission(ctx context.Context) context.Context {
	return context.WithValue(ctx, currentSubmissionKey{}, true)
}

func isCurrentSubmission(ctx context.Context) bool {
	v, _ := ctx.Value(currentSubmissionKey{}).(bool)
	return v
}

// UHRPNotice collects what a submit did with legacy UHRP adverts.
type UHRPNotice struct{ refused, admitted atomic.Bool }

// Refused reports whether a legacy UHRP advert was refused under this notice.
func (n *UHRPNotice) Refused() bool { return n != nil && n.refused.Load() }

// Admitted reports whether a legacy UHRP advert was admitted from a current
// submission under this notice.
func (n *UHRPNotice) Admitted() bool { return n != nil && n.admitted.Load() }

// Value is the X-Overlay-Notice value for what happened, or "" for neither.
// Refusal wins if both were noted.
func (n *UHRPNotice) Value() string {
	switch {
	case n.Refused():
		return UHRPLegacyRefusedNotice
	case n.Admitted():
		return UHRPLegacyDeprecatedNotice
	}
	return ""
}

// WithUHRPNotice returns ctx carrying a fresh notice collector.
func WithUHRPNotice(ctx context.Context) (context.Context, *UHRPNotice) {
	n := &UHRPNotice{}
	return context.WithValue(ctx, uhrpNoticeKey{}, n), n
}

func noteLegacyRefused(ctx context.Context) {
	if n, _ := ctx.Value(uhrpNoticeKey{}).(*UHRPNotice); n != nil {
		n.refused.Store(true)
	}
}

func noteLegacyAdmitted(ctx context.Context) {
	if n, _ := ctx.Value(uhrpNoticeKey{}).(*UHRPNotice); n != nil {
		n.admitted.Store(true)
	}
}

// WithUHRPLegacyAdmit sets whether this manager admits legacy OP_RETURN
// adverts from current submissions. Without it a manager admits (the node's
// default, overlay.uhrp_legacy_admit = true); false refuses. Historical
// submissions are never refused.
func WithUHRPLegacyAdmit(admit bool) UHRPOption {
	return func(u *UHRPTopicManager) { u.legacyRefuse = !admit }
}

// UHRPOption configures a UHRPTopicManager beyond the shared TopicOptions.
type UHRPOption func(*UHRPTopicManager)

// AdmitContext is Admit with the submission context, so the legacy policy
// can tell a current submission from a historical one. The adapter prefers
// it when the inner manager provides it.
func (u *UHRPTopicManager) AdmitContext(ctx context.Context, txData []byte, previousUTXOs []anvilov.AdmittedOutput) (*anvilov.AdmittanceInstructions, error) {
	return u.admit(ctx, txData, previousUTXOs)
}
