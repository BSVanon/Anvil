package federation

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
)

// ErrHostingURLNotAdvertisable refuses SHIP/SLAP tokens that canonical
// overlay admittance would never store.
var ErrHostingURLNotAdvertisable = errors.New("federation: node.public_url is not advertisable")

// HostingURLNotAdvertisableMessage is the operator remedy used at startup and
// by doctor when SHIP/SLAP advertisements cannot be admitted.
const HostingURLNotAdvertisableMessage = "node.public_url must be https://<host> with no path for SHIP/SLAP adverts; none will be minted"

// Advertiser is Anvil's canonical-primitive-based implementation of the
// upstream advertiser.Advertiser interface from
// bsv-blockchain/go-overlay-services/pkg/core/advertiser.
//
// Why not the canonical go-overlay-discovery-services WalletAdvertiser?
// That implementation pulls in go-wallet-toolbox + GORM (postgres/sqlite)
// + a separate HTTP storage service, designed for a multi-process
// operator topology. Anvil is a single binary with LevelDB; that
// architecture doesn't fit. So we implement the same canonical
// INTERFACE (`oa.Advertiser`) using only canonical PRIMITIVES:
//
//   - SHIP/SLAP PushDrop script construction: go-sdk/overlay/admin-token
//   - Transaction funding + signing: go-sdk/wallet.Interface (Anvil's NodeWallet)
//   - Tx propagation: handled by the engine's Submit pipeline
//     (engine.SyncAdvertisements calls Submit on each TaggedBEEF we
//     return; Submit handles broadcaster + topic admission)
//   - Advertisement storage: our own canonical-shaped SHIPStorage/SLAPStorage
//   - BEEF retrieval for revocation: Anvil's anvilstorage.Storage
//
// This uses the canonical interface with local primitives because
// WalletAdvertiser's runtime requirements do not fit Anvil's single-binary
// LevelDB topology.
type Advertiser struct {
	Wallet        wallet.Interface
	HostingURL    string
	SHIPStore     *SHIPStorage
	SLAPStore     *SLAPStorage
	AnvilStorage  *anvilstorage.Storage
	Automatic     AutomaticActions
	warnedOrphans sync.Map
}

// _ oa.Advertiser = (*Advertiser)(nil) is the compile-time pin that
// breaks the build if go-overlay-services adds a new Advertiser method
// or changes a signature.
var _ oa.Advertiser = (*Advertiser)(nil)

// NewAdvertiser constructs an Anvil federation advertiser.
func NewAdvertiser(w wallet.Interface, hostingURL string, shipStore *SHIPStorage, slapStore *SLAPStorage, anvilStore *anvilstorage.Storage) *Advertiser {
	return &Advertiser{
		Wallet:       w,
		HostingURL:   hostingURL,
		SHIPStore:    shipStore,
		SLAPStore:    slapStore,
		AnvilStorage: anvilStore,
	}
}

// CreateAdvertisements builds one transaction containing a SHIP or SLAP
// PushDrop output for each AdvertisementData entry, wraps in BEEF, and
// returns the TaggedBEEF. The engine's SyncAdvertisements path then
// Submit()s the TaggedBEEF, which feeds tm_ship/tm_slap topic managers
// (which Anvil also hosts) and propagates via the configured
// broadcaster.
//
// Topics in the returned TaggedBEEF are "tm_ship" / "tm_slap" matching
// the canonical engine's expected admission path.
func (a *Advertiser) CreateAdvertisements(adsData []*oa.AdvertisementData) (overlay.TaggedBEEF, error) {
	if a == nil || a.Wallet == nil {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: nil wallet")
	}
	if !utils.IsAdvertisableURI(a.HostingURL) {
		return overlay.TaggedBEEF{}, ErrHostingURLNotAdvertisable
	}
	if len(adsData) == 0 {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: no advertisement data")
	}
	ctx := context.Background()

	// Identity key for token field[1]. The canonical admission validator
	// (go-overlay-discovery-services IsTokenSignatureCorrectlyLinked) parses
	// this field as the identity and re-derives the expected locking key from
	// it, so it MUST be the same wallet identity pd.Lock derives the locking
	// key from below.
	idRes, err := a.Wallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: identity key: %w", err)
	}
	if idRes == nil || idRes.PublicKey == nil {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: wallet returned no identity key")
	}
	identityKeyBytes := idRes.PublicKey.Compressed()

	// Build SHIP/SLAP tokens with the CANONICAL WalletAdvertiser PushDrop
	// recipe (go-overlay-discovery-services advertiser.CreateAdvertisements):
	// Counterparty=Anyone + forSelf=true. This is NOT the same as go-sdk's
	// admin-token.Lock, which signs with Counterparty=Self + forSelf=false —
	// a recipe the canonical admittance path REJECTS ("Invalid token
	// signature linkage"), so those ads were never admitted, never stored,
	// and re-minted every cycle (the SHIP/SLAP duplicate flood). The admission
	// validator verifies via the anyone-wallet with Counterparty=Other(identity),
	// which only reciprocates the Anyone/forSelf=true derivation. See
	// admission_repro_test.go for the proof.
	pd := pushdrop.PushDrop{Wallet: a.Wallet}
	outputs := make([]wallet.CreateActionOutput, 0, len(adsData))
	topicSet := map[string]struct{}{}
	for i, ad := range adsData {
		if ad == nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: nil ad at index %d", i)
		}
		if ad.Protocol != overlay.ProtocolSHIP && ad.Protocol != overlay.ProtocolSLAP {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: unsupported protocol %q at index %d", ad.Protocol, i)
		}
		protocolID := wallet.Protocol{
			SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty,
			Protocol:      string(ad.Protocol.ID()),
		}
		if protocolID.Protocol == "" {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: invalid overlay protocol id %q at index %d", ad.Protocol, i)
		}
		lock, err := pd.Lock(
			ctx,
			[][]byte{
				[]byte(ad.Protocol),
				identityKeyBytes,
				[]byte(a.HostingURL),
				[]byte(ad.TopicOrServiceName),
			},
			protocolID,
			"1",
			wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone},
			true, // forSelf
			true, // includeSignature
			pushdrop.LockBefore,
		)
		if err != nil {
			return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: lock %s/%s: %w", ad.Protocol, ad.TopicOrServiceName, err)
		}
		outputs = append(outputs, wallet.CreateActionOutput{
			LockingScript:     lock.Bytes(),
			Satoshis:          1,
			OutputDescription: fmt.Sprintf("%s advertisement for %s", ad.Protocol, ad.TopicOrServiceName),
		})
		if ad.Protocol == overlay.ProtocolSHIP {
			topicSet["tm_ship"] = struct{}{}
		} else {
			topicSet["tm_slap"] = struct{}{}
		}
	}

	args := wallet.CreateActionArgs{
		Description: "SHIP/SLAP advertisement issuance",
		Labels:      []string{nodeaction.Label, nodeaction.AdvertLabel},
		Outputs:     outputs,
	}
	topics := make([]string, 0, len(topicSet))
	for t := range topicSet {
		topics = append(topics, t)
	}
	if a.Automatic != nil {
		names := make([]string, 0, len(adsData))
		for _, ad := range adsData {
			names = append(names, ad.TopicOrServiceName)
		}
		return a.Automatic.Mint(ctx, names, topics, args)
	}
	noSend := true
	args.Options = &wallet.CreateActionOptions{NoSend: &noSend}
	res, err := a.Wallet.CreateAction(ctx, args, "")
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: create action: %w", err)
	}
	if res == nil || len(res.Tx) == 0 {
		return overlay.TaggedBEEF{}, errors.New("federation: advertiser: create action returned no transaction")
	}

	beefBytes, err := encodeBEEF(res.Tx)
	if err != nil {
		return overlay.TaggedBEEF{}, fmt.Errorf("federation: advertiser: encode BEEF: %w", err)
	}

	return overlay.TaggedBEEF{Beef: beefBytes, Topics: topics}, nil
}

// FindAllAdvertisements returns the advertisements this node has
// published for the given protocol. A live advertiser filters by hosting URL
// and its identity key, so the revocation pass never tries to spend another
// node's advertisements.
func (a *Advertiser) FindAllAdvertisements(protocol overlay.Protocol) ([]*oa.Advertisement, error) {
	return a.findAdvertisements(protocol, false)
}

// FindLiveAdvertisements is the publication view of current records. An orphan
// whose overlay output is gone cannot satisfy a desired advertisement.
func (a *Advertiser) FindLiveAdvertisements(protocol overlay.Protocol) ([]*oa.Advertisement, error) {
	return a.findAdvertisements(protocol, true)
}

func (a *Advertiser) findAdvertisements(protocol overlay.Protocol, liveOnly bool) ([]*oa.Advertisement, error) {
	if a == nil {
		return nil, errors.New("federation: advertiser: nil receiver")
	}
	if a.HostingURL == "" {
		// Single-node operator with no public URL configured; we don't
		// have any of our own ads to find. Return empty slice (not nil)
		// to match canonical wire shape.
		return []*oa.Advertisement{}, nil
	}
	ctx := context.Background()
	domain := a.HostingURL

	switch protocol {
	case overlay.ProtocolSHIP:
		query := types.SHIPQuery{Domain: &domain}
		if a.Wallet != nil {
			identityKey, err := a.IdentityKeyHex(ctx)
			if err != nil {
				return nil, err
			}
			query.IdentityKey = &identityKey
		}
		hits, err := a.SHIPStore.FindRecord(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("federation: advertiser: query ls_ship: %w", err)
		}
		return a.hydrateAdvertisements(ctx, hits, protocol, "tm_ship", liveOnly), nil
	case overlay.ProtocolSLAP:
		query := types.SLAPQuery{Domain: &domain}
		if a.Wallet != nil {
			identityKey, err := a.IdentityKeyHex(ctx)
			if err != nil {
				return nil, err
			}
			query.IdentityKey = &identityKey
		}
		hits, err := a.SLAPStore.FindRecord(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("federation: advertiser: query ls_slap: %w", err)
		}
		return a.hydrateAdvertisements(ctx, hits, protocol, "tm_slap", liveOnly), nil
	default:
		return nil, fmt.Errorf("federation: advertiser: unsupported protocol %q", protocol)
	}
}

// ParseAdvertisement decodes a SHIP or SLAP locking script into the
// canonical Advertisement struct. Delegates to go-sdk's
// admin-token.Decode (the canonical PushDrop decoder for overlay admin
// tokens).
func (a *Advertiser) ParseAdvertisement(outputScript *script.Script) (*oa.Advertisement, error) {
	return ParseAdvertisement(outputScript)
}

// ParseAdvertisement decodes an overlay admin token without a publishing wallet.
func ParseAdvertisement(outputScript *script.Script) (*oa.Advertisement, error) {
	if outputScript == nil || len(*outputScript) == 0 {
		return nil, errors.New("federation: advertiser: empty script")
	}
	decoded := admintoken.Decode(outputScript)
	if decoded == nil {
		return nil, errors.New("federation: advertiser: not an overlay admin token")
	}
	return &oa.Advertisement{
		Protocol:       decoded.Protocol,
		IdentityKey:    decoded.IdentityKey,
		Domain:         decoded.Domain,
		TopicOrService: decoded.TopicOrService,
	}, nil
}
