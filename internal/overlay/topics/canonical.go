package topics

import (
	"log/slog"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// canonicalVersion is the adapter version stamp. Bumped if the adapter
// translation changes shape in a way consumers might care about. Distinct
// from Anvil's release version because it tracks adapter behaviour, not
// node behaviour.
const canonicalVersion = "1.0.0"

// UHRPCanonical returns the canonical engine.TopicManager for UHRP
// (tm_uhrp). The name comes from UHRPTopicName so changing the canonical
// identifier in uhrp.go automatically propagates to the engine
// registration. logger (may be nil) receives admission-skip diagnostics.
func UHRPCanonical(logger *slog.Logger) engine.TopicManager {
	return UHRPCanonicalWith(logger, true)
}

// UHRPCanonicalWith is UHRPCanonical with an explicit legacyAdmit: whether a
// current submission may admit a legacy OP_RETURN advert (the node's
// overlay.uhrp_legacy_admit key). UHRPCanonical admits, like the key's default.
func UHRPCanonicalWith(logger *slog.Logger, legacyAdmit bool) engine.TopicManager {
	manager := NewUHRPTopicManagerWith([]UHRPOption{WithUHRPLegacyAdmit(legacyAdmit)}, WithLogger(logger))
	return NewAdapter(UHRPTopicName, manager, &overlay.MetaData{
		Name:        UHRPTopicName,
		Description: "UHRP (BRC-26) content availability advertisements",
		Version:     canonicalVersion,
	})
}

// UMPCanonical returns the canonical engine.TopicManager for the User
// Management Protocol (tm_users). Hosted in Anvil today as a pragmatic
// transitional placement — see ump.go header for the upstream
// destination + port notes.
func UMPCanonical(logger *slog.Logger) engine.TopicManager {
	return NewAdapter(UMPTopicName, NewUMPTopicManager(WithLogger(logger)), &overlay.MetaData{
		Name:        UMPTopicName,
		Description: "UMP (User Management Protocol) account-descriptor tokens",
		Version:     canonicalVersion,
	})
}

// IdentityCanonical returns the canonical engine.TopicManager for the
// BRC-52 identity certificate publication topic (tm_identity). Same
// transitional placement note as UMPCanonical applies.
func IdentityCanonical(logger *slog.Logger) engine.TopicManager {
	return NewAdapter(IdentityTopicName, NewIdentityTopicManager(WithLogger(logger)), &overlay.MetaData{
		Name:        IdentityTopicName,
		Description: "BRC-52 verifiable identity certificate publication",
		Version:     canonicalVersion,
	})
}

// KVStoreCanonical returns the canonical engine.TopicManager for the
// BRC-35 key-value store publication topic (tm_kvstore). Same
// transitional placement note as UMPCanonical applies.
func KVStoreCanonical(logger *slog.Logger) engine.TopicManager {
	return NewAdapter(KVStoreTopicName, NewKVStoreTopicManager(WithLogger(logger)), &overlay.MetaData{
		Name:        KVStoreTopicName,
		Description: "BRC-35 canonical key-value record publication",
		Version:     canonicalVersion,
	})
}

// MessageBoxCanonical returns the canonical engine.TopicManager for the
// MessageBox host-advertisement publication topic (tm_messagebox). Same
// transitional placement note as UMPCanonical applies.
func MessageBoxCanonical(logger *slog.Logger) engine.TopicManager {
	return NewAdapter(MessageBoxTopicName, NewMessageBoxTopicManager(WithLogger(logger)), &overlay.MetaData{
		Name:        MessageBoxTopicName,
		Description: "BRC-33 MessageBox host-advertisement publication",
		Version:     canonicalVersion,
	})
}
