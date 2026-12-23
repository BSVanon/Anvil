package nodepost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const legacyEntryCap = publication.MaxEntries

type LegacyPayload struct {
	Beef        []byte   `json:"beef"`
	Topics      []string `json:"topics"`
	Names       []string `json:"names,omitempty"`
	Mint        bool     `json:"mint,omitempty"`
	LocalTopics []string `json:"local_topics,omitempty"`
	// Settled is the txid that settled a withdrawal's inputs: its own once a
	// proof shows it mined, or a competing spend's. Empty means unsettled.
	Settled string `json:"settled,omitempty"`
}

func (e Entry) validLegacy() bool {
	l := e.Legacy
	if l == nil || e.Stage != StageSettled || e.Intent != nil || e.AbortPending ||
		e.ReadbackFailed || e.Started != 0 || e.Replacement != nil || e.Original.TxID != "" ||
		e.Key != "legacy-"+e.Outcome || e.FirstSeen.IsZero() || !validTopics(l.Topics) ||
		len(l.LocalTopics) > 0 && !validTopics(l.LocalTopics) ||
		(len(l.Names) != 0 && !uniqueStrings(l.Names)) || l.Mint && len(l.Names) == 0 ||
		e.LocalAdmitted != (len(l.LocalTopics) == len(l.Topics)) ||
		l.Settled != "" && (l.Mint || len(l.Names) == 0 || !validTxID(l.Settled)) {
		return false
	}
	beef, _, id, err := transaction.ParseBeef(l.Beef)
	if err != nil || beef == nil || id == nil || id.String() != e.Outcome {
		return false
	}
	tx := beef.FindTransactionByHash(id)
	if tx == nil || !tx.TxID().Equal(*id) {
		return false
	}
	for _, topic := range l.LocalTopics {
		if !slices.Contains(l.Topics, topic) {
			return false
		}
	}
	urls := make(map[string]bool, len(e.Trackers))
	for _, t := range e.Trackers {
		if t.URL == "" || strings.TrimSpace(t.URL) != t.URL || urls[t.URL] || !validTopics(t.Topics) || t.Delivered && !e.LocalAdmitted {
			return false
		}
		urls[t.URL] = true
		for _, topic := range t.Topics {
			if !slices.Contains(l.Topics, topic) {
				return false
			}
		}
	}
	return true
}

// MigrateLegacyDelivery imports the v3.10.1 delivery ledger. The source file
// remains in place until a durable journal contains the imported transactions.
func (p *Poster) MigrateLegacyDelivery() error {
	return p.migrateLegacyDelivery(os.Remove)
}

func (p *Poster) migrateLegacyDelivery(remove func(string) error) error {
	p.workMu.Lock()
	defer p.workMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	path := filepath.Join(p.dir, publication.FileName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		p.legacyBlocked.Store(false)
		return nil
	}
	p.legacyBlocked.Store(true)
	if err != nil || !info.Mode().IsRegular() {
		return ErrDurability
	}
	lock, err := lockJournal(p.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	j, err := p.load()
	if err != nil {
		return err
	}
	old, err := publication.ReadLegacyDelivery(p.dir)
	if err != nil {
		return ErrDurability
	}
	seen := make(map[string]bool, len(j.Entries))
	for _, e := range j.Entries {
		seen[e.Outcome] = true
		seen[e.Original.TxID] = true
		if e.Replacement != nil {
			seen[e.Replacement.TxID] = true
		}
	}
	imported := make(map[string]int)
	for _, src := range old {
		if seen[src.TxID] {
			continue
		}
		i, exists := imported[src.TxID]
		if !exists {
			i = len(j.Entries)
			imported[src.TxID] = i
			j.Entries = append(j.Entries, Entry{
				Key: "legacy-" + src.TxID, Kind: LegacyDelivery, Stage: StageSettled,
				Outcome: src.TxID, Legacy: &LegacyPayload{Beef: src.Beef}, FirstSeen: src.FirstSeen.UTC(),
			})
		}
		if err := mergeLegacyDelivery(&j.Entries[i], src); err != nil {
			return err
		}
	}
	if len(imported) > 0 {
		for _, i := range imported {
			j.Entries[i].Legacy.readNames()
		}
		if !j.valid() || !journalFits(j) {
			return ErrDurability
		}
		if err := p.persist(j); err != nil {
			return err
		}
	}
	if err := remove(path); err != nil || syncDir(p.dir) != nil {
		return ErrDurability
	}
	p.legacyBlocked.Store(false)
	return nil
}

func mergeLegacyDelivery(dst *Entry, src publication.Entry) error {
	var topic string
	switch overlay.Protocol(src.Protocol) {
	case overlay.ProtocolSHIP:
		topic = "tm_ship"
	case overlay.ProtocolSLAP:
		topic = "tm_slap"
	default:
		return ErrInput
	}
	l := dst.Legacy
	if !slices.Contains(l.Topics, topic) {
		l.Topics = append(l.Topics, topic)
	}
	if src.LocalSubmitted && !slices.Contains(l.LocalTopics, topic) {
		l.LocalTopics = append(l.LocalTopics, topic)
	}
	dst.LocalAdmitted = len(l.LocalTopics) == len(l.Topics)
	if src.FirstSeen.Before(dst.FirstSeen) {
		dst.FirstSeen = src.FirstSeen.UTC()
	}
	for _, url := range src.RemainingTrackers {
		i := slices.IndexFunc(dst.Trackers, func(t Tracker) bool { return t.URL == url })
		if i < 0 {
			dst.Trackers = append(dst.Trackers, Tracker{URL: url, Topics: []string{topic}})
		} else if !slices.Contains(dst.Trackers[i].Topics, topic) {
			dst.Trackers[i].Topics = append(dst.Trackers[i].Topics, topic)
		}
	}
	return nil
}

// Legacy withdrawals have no advert outputs. Their supporting BEEF carries
// the scripts of the adverts they spend, including each input's own name.
func (l *LegacyPayload) readNames() {
	beef, _, id, err := transaction.ParseBeef(l.Beef)
	if err != nil || beef == nil || id == nil {
		return
	}
	tx := beef.FindTransactionByHash(id)
	if tx == nil {
		return
	}
	names := make(map[string][]string)
	add := func(out *transaction.TransactionOutput) {
		ad := admintoken.Decode(out.LockingScript)
		if ad == nil || strings.TrimSpace(ad.TopicOrService) != ad.TopicOrService || ad.TopicOrService == "" {
			return
		}
		var topic string
		switch ad.Protocol {
		case overlay.ProtocolSHIP:
			topic = "tm_ship"
		case overlay.ProtocolSLAP:
			topic = "tm_slap"
		default:
			return
		}
		names[topic] = append(names[topic], ad.TopicOrService)
	}
	for _, out := range tx.Outputs {
		add(out)
	}
	mint := len(names) > 0
	if !mint {
		for _, input := range tx.Inputs {
			if input.SourceTXID == nil {
				continue
			}
			parent := beef.FindTransactionByHash(input.SourceTXID)
			if parent != nil && uint64(input.SourceTxOutIndex) < uint64(len(parent.Outputs)) {
				add(parent.Outputs[input.SourceTxOutIndex])
			}
		}
	}
	var recovered []string
	for _, topic := range l.Topics {
		if len(names[topic]) == 0 {
			return
		}
		recovered = append(recovered, names[topic]...)
	}
	slices.Sort(recovered)
	l.Names, l.Mint = slices.Compact(recovered), mint
}

// settleLegacy records, durably and from chain evidence alone, when a
// withdrawal import settles: a proof at depth 1 or more for its own txid, or a
// competing spend of one of its inputs six deep. Until then its BEEF is
// re-posted once per block. The wallet's monitor keeps its chain state, so
// nothing here writes the wallet.
func (p *Poster) settleLegacy(ctx context.Context, j *journal, height uint32) error {
	for i := range j.Entries {
		e := &j.Entries[i]
		if !e.awaitsLegacySettlement() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		inputs, _ := e.Legacy.spends()
		own := Candidate{TxID: e.Outcome, Signed: e.Legacy.Beef, Funding: inputs}
		settled := ""
		if p.depth(ctx, p.fetchProof(ctx, e.Outcome)) > 0 {
			settled = e.Outcome
		} else {
			p.post(ctx, height, own)
			if p.deps.Spends != nil && len(inputs) != 0 {
				if evidence := p.competitor(ctx, []Candidate{own}); evidence.tx != nil {
					settled = evidence.tx.TxID().String()
				}
			}
		}
		if settled == "" {
			continue
		}
		e.Legacy.Settled = settled
		if settled == e.Outcome {
			// Delivery could not start before settlement; its window starts now.
			e.FirstSeen = time.Now().UTC()
			j.forgetSpent(inputs)
		} else {
			// Lost: nothing is delivered; the entry only keeps coverage.
			e.Trackers = nil
		}
		delete(p.lastPost, e.Outcome)
		if err := p.persist(*j); err != nil {
			return err
		}
	}
	return nil
}

// spends returns the subject's inputs and, among them, the advert outputs it
// withdraws: each input whose source output in the BEEF is a SHIP/SLAP token.
func (l *LegacyPayload) spends() (inputs, adverts []string) {
	beef, _, id, err := transaction.ParseBeef(l.Beef)
	if err != nil || beef == nil || id == nil {
		return nil, nil
	}
	tx := beef.FindTransactionByHash(id)
	if tx == nil {
		return nil, nil
	}
	for _, input := range tx.Inputs {
		if input.SourceTXID == nil {
			continue
		}
		coin := (transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}).String()
		inputs = append(inputs, coin)
		parent := beef.FindTransactionByHash(input.SourceTXID)
		if parent == nil || uint64(input.SourceTxOutIndex) >= uint64(len(parent.Outputs)) {
			continue
		}
		if ad := admintoken.Decode(parent.Outputs[input.SourceTxOutIndex].LockingScript); ad != nil &&
			(ad.Protocol == overlay.ProtocolSHIP || ad.Protocol == overlay.ProtocolSLAP) {
			adverts = append(adverts, coin)
		}
	}
	return inputs, adverts
}

func (e Entry) AdvertNames() []string {
	if e.Legacy != nil {
		return e.Legacy.Names
	}
	if e.Intent != nil {
		return e.Intent.Names
	}
	return nil
}

func (e Entry) AdvertMint() bool {
	return e.Kind == Mint || e.Kind == LegacyDelivery && e.Legacy.Mint
}

func (e Entry) LegacyNamesUnavailable() bool {
	return e.Kind == LegacyDelivery && len(e.Legacy.Names) == 0
}
