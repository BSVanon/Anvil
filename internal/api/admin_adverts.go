package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync"

	"github.com/BSVanon/Anvil/internal/identitybundle"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

const maxAdvertRevokeBody = (identitybundle.MaxBundleSize+2)/3*4 + maxAdminJSONBody

const (
	advertInvalid      = "ERR_ADVERT_INVALID"
	advertNotFound     = "ERR_ADVERT_NOT_FOUND"
	advertNothing      = "ERR_ADVERT_NOTHING_TO_REVOKE"
	advertUnavailable  = "ERR_ADVERT_UNAVAILABLE"
	advertRevokeFailed = "ERR_ADVERT_REVOKE_FAILED"
	advertTooLarge     = "ERR_ADVERT_REVOKE_TOO_LARGE"
	advertLostCode     = "ERR_ADVERT_WITHDRAWAL_LOST"
	advertBundleFailed = "ERR_ADVERT_BUNDLE_INVALID"
	advertLoopbackOnly = "ERR_ADVERT_BUNDLE_LOOPBACK_ONLY"
)

// AdminAdvertisements connects the operator API to the local BRC-88 stores,
// node wallet and the publication submit boundary.
type AdminAdvertisements struct {
	Advertiser    *federation.Advertiser
	Submit        func(context.Context, overlay.TaggedBEEF) error
	Deliver       func(context.Context, overlay.TaggedBEEF, string) error
	Posting       AdvertPosting
	Poster        *nodepost.Poster
	RetryDelivery func(context.Context, string) error
	ActionState   func(context.Context, []byte, *chainhash.Hash) AdvertActionState
	SignedAction  func(context.Context, []byte) ([]byte, *chainhash.Hash)
	Trackers      map[string][]string // keyed by topic
	DataDir       string
	mu            sync.Mutex
}

func (a *AdminAdvertisements) available() bool {
	return a != nil && a.Advertiser != nil && a.Advertiser.Wallet != nil &&
		a.Advertiser.SHIPStore != nil && a.Advertiser.SLAPStore != nil &&
		a.Advertiser.AnvilStorage != nil
}

// AdvertRevokeSelection is shared with the operator CLI.
type AdvertRevokeSelection struct {
	Stale     bool     `json:"stale,omitempty"`
	All       bool     `json:"all,omitempty"`
	Outpoints []string `json:"outpoints,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"`
}

type AdvertRevokeResult struct {
	Status      string                          `json:"status,omitempty"`
	TxID        string                          `json:"txid,omitempty"`
	Revoked     []transaction.Outpoint          `json:"revoked,omitempty"`
	Selection   []federation.OwnedAdvertisement `json:"selection,omitempty"`
	FeeSatoshis uint64                          `json:"fee_satoshis"`
}

func writeAdvertError(w http.ResponseWriter, status int, code string) {
	writeCodedError(w, status, code, code)
}

func (s *Server) handleAdminAdverts(w http.ResponseWriter, r *http.Request) {
	ops := s.admin.cfg.Advertisements
	if !ops.available() {
		writeAdvertError(w, http.StatusServiceUnavailable, advertUnavailable)
		return
	}
	rows, err := ops.Advertiser.OwnedAdvertisements(r.Context(), "")
	if err != nil {
		writeAdvertError(w, http.StatusServiceUnavailable, advertUnavailable)
		return
	}
	if ops.Poster != nil {
		ops.mu.Lock()
		j, journalErr := ops.readAdvertJournal()
		ops.mu.Unlock()
		if journalErr != nil {
			writeJSON(w, http.StatusServiceUnavailable, AdvertList{Adverts: rows, Journal: "blocked"})
			return
		}
		withdrawals := j.withdrawals()
		if len(withdrawals) > 0 {
			writeJSON(w, http.StatusOK, AdvertList{Adverts: rows, Withdrawals: withdrawals})
			return
		}
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) handleAdminAdvertRevoke(w http.ResponseWriter, r *http.Request) {
	var selection AdvertRevokeSelection
	r.Body = http.MaxBytesReader(w, r.Body, maxAdvertRevokeBody)
	body, err := io.ReadAll(r.Body)
	defer clear(body)
	if !s.directAdvertCaller(r) && advertHasBundleFields(body) {
		writeAdvertError(w, http.StatusForbidden, advertLoopbackOnly)
		return
	}
	if err != nil {
		writeAdvertError(w, http.StatusBadRequest, advertInvalid)
		return
	}
	fields, err := advertRevokeFields(body)
	if err != nil {
		writeAdvertError(w, http.StatusBadRequest, advertInvalid)
		return
	}
	defer clearAdvertFields(fields)
	bundle, hasBundle := fields["identity_bundle"]
	passphrase, hasPassphrase := fields["passphrase"]
	retired := hasBundle || hasPassphrase
	if retired {
		if !hasBundle || !hasPassphrase {
			writeAdvertError(w, http.StatusBadRequest, advertInvalid)
			return
		}
	}
	for name, raw := range fields {
		var target any
		switch name {
		case "stale":
			target = &selection.Stale
		case "all":
			target = &selection.All
		case "outpoints":
			target = &selection.Outpoints
		case "dry_run":
			switch string(raw) {
			case "true":
				selection.DryRun = true
			case "false":
			default:
				writeAdvertError(w, http.StatusBadRequest, advertInvalid)
				return
			}
			continue
		case "identity_bundle", "passphrase":
			continue
		default:
			writeAdvertError(w, http.StatusBadRequest, advertInvalid)
			return
		}
		if json.Unmarshal(raw, target) != nil {
			writeAdvertError(w, http.StatusBadRequest, advertInvalid)
			return
		}
	}
	outpoints, valid := selection.ParseOutpoints(retired)
	if !valid {
		writeAdvertError(w, http.StatusBadRequest, advertInvalid)
		return
	}
	ops := s.admin.cfg.Advertisements
	if !ops.available() || ops.Poster == nil || ops.Submit == nil || ops.DataDir == "" {
		writeAdvertError(w, http.StatusServiceUnavailable, advertUnavailable)
		return
	}
	ops.mu.Lock()
	defer ops.mu.Unlock()
	if hook := s.admin.beforeAdvertLock; hook != nil {
		hook()
	}
	defer ops.Advertiser.LockAdvertisementActions()()
	if !s.operatorAuthorized(r) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	identity := ""
	var signer *wallet.ProtoWallet
	if retired {
		var raw []byte
		var phrase string
		defer func() { clear(raw) }()
		if json.Unmarshal(bundle, &raw) != nil || json.Unmarshal(passphrase, &phrase) != nil {
			writeAdvertError(w, http.StatusUnprocessableEntity, advertBundleFailed)
			return
		}
		pass := []byte(phrase)
		key, err := func() (*ec.PrivateKey, error) {
			defer clear(pass)
			return identitybundle.OpenKey(raw, pass)
		}()
		clear(raw)
		clear(passphrase)
		clear(body)
		if err != nil {
			writeAdvertError(w, http.StatusUnprocessableEntity, advertBundleFailed)
			return
		}
		defer identitybundle.WipePrivateKey(key)
		identity = hex.EncodeToString(key.PubKey().Compressed())
		own, err := ops.Advertiser.Wallet.GetPublicKey(r.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		if err != nil || own == nil || own.PublicKey == nil {
			writeAdvertError(w, http.StatusServiceUnavailable, advertUnavailable)
			return
		}
		if identity == hex.EncodeToString(own.PublicKey.Compressed()) {
			writeAdvertError(w, http.StatusBadRequest, advertInvalid)
			return
		}
		signer, err = wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: key})
		if err != nil {
			writeAdvertError(w, http.StatusUnprocessableEntity, advertBundleFailed)
			return
		}
	}
	s.revokeAdvert(w, r, ops, identity, signer, selection, outpoints)
}

func (s AdvertRevokeSelection) ParseOutpoints(retired bool) (map[transaction.Outpoint]struct{}, bool) {
	named := len(s.Outpoints) > 0
	if s.Stale && retired || s.All && !retired || s.Stale && s.All || named == (s.Stale || s.All) {
		return nil, false
	}
	outpoints := make(map[transaction.Outpoint]struct{}, len(s.Outpoints))
	for _, raw := range s.Outpoints {
		if len(raw) < 66 || raw[64] != '.' {
			return nil, false
		}
		outpoint, err := transaction.OutpointFromString(raw)
		if err != nil {
			return nil, false
		}
		outpoints[*outpoint] = struct{}{}
	}
	return outpoints, true
}

func (s *Server) revokeAdvert(w http.ResponseWriter, r *http.Request, a *AdminAdvertisements, identity string, signer *wallet.ProtoWallet, selection AdvertRevokeSelection, named map[transaction.Outpoint]struct{}) {
	ctx := r.Context()
	key := advertSelectionKey(identity, selection, named)
	var j *advertJournal
	if !selection.DryRun {
		if a.Posting == nil {
			writeAdvertPending(w, false)
			return
		}
		var err error
		j, err = a.readAdvertJournal()
		if err != nil {
			writeAdvertPending(w, true)
			return
		}
		if i := j.find(key, false); i >= 0 {
			spendCtx, cancel := advertSpendContext(ctx)
			defer cancel()
			id, err := j.resumeShared(spendCtx, i)
			if id != "" || err != nil {
				j.respond(w, i, id, err)
				return
			}
		}
		if i := j.find(key, true); i >= 0 && len(named) > 0 {
			j.respond(w, i, j.entries[i].TxID.String(), nil)
			return
		}
	}
	if selection.Stale && a.Advertiser.HostingURL == "" {
		writeAdvertError(w, http.StatusConflict, advertNothing)
		return
	}
	rows, err := a.Advertiser.OwnedAdvertisements(ctx, identity)
	if err != nil {
		writeAdvertError(w, http.StatusServiceUnavailable, advertUnavailable)
		return
	}
	found := 0
	var selected []federation.OwnedAdvertisement
	var ads []*oa.Advertisement
	var outpoints []transaction.Outpoint
	for _, row := range rows {
		_, explicit := named[row.Outpoint]
		if explicit {
			found++
		}
		stale := row.State == federation.AdvertisementStaleDomain || row.State == federation.AdvertisementSurplus
		if row.Advertisement != nil && (explicit || selection.All || (selection.Stale && stale)) {
			selected = append(selected, row)
			ads = append(ads, row.Advertisement)
			outpoints = append(outpoints, row.Outpoint)
		}
	}
	if found != len(named) {
		writeAdvertError(w, http.StatusNotFound, advertNotFound)
		return
	}
	if len(ads) == 0 {
		if j != nil {
			if i := j.find(key, true); i >= 0 {
				j.respond(w, i, j.entries[i].TxID.String(), nil)
				return
			}
		}
		writeAdvertError(w, http.StatusConflict, advertNothing)
		return
	}
	if selection.DryRun {
		fee, err := federation.EstimateAdvertisementRevokeFee(len(ads))
		if err != nil {
			writeAdvertError(w, http.StatusUnprocessableEntity, advertRevokeFailed)
			return
		}
		writeJSON(w, http.StatusOK, AdvertRevokeResult{Selection: selected, FeeSatoshis: fee})
		return
	}
	if !s.operatorAuthorized(r) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if ctx.Err() != nil {
		writeAdvertError(w, http.StatusUnprocessableEntity, advertRevokeFailed)
		return
	}
	spendCtx, cancel := advertSpendContext(ctx)
	defer cancel()
	postKey := advertPostKey(outpoints)
	for i, rev := range j.entries {
		if advertPostKey(rev.Outpoints) == postKey && rev.State == advertDone {
			j.respond(w, i, rev.TxID.String(), nil)
			return
		}
		if rev.State != advertDone && slices.ContainsFunc(outpoints, func(outpoint transaction.Outpoint) bool {
			return slices.Contains(rev.Outpoints, outpoint)
		}) {
			writeAdvertError(w, http.StatusConflict, advertNothing)
			return
		}
	}
	if a.ActionState == nil || a.Posting.Pending(postKey) {
		writeAdvertPending(w, false)
		return
	}
	record := advertRevocation{Selection: key, Outpoints: outpoints, State: advertReserved}
	id, i, err := j.prepareShared(spendCtx, record, selected, func(keep func([]byte, []string) error) (overlay.TaggedBEEF, chainhash.Hash, error) {
		return a.Advertiser.BuildReservedRevocation(spendCtx, ads, signer, keep)
	})
	j.respond(w, i, id, err)
}
