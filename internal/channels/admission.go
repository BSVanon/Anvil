package channels

import (
	"context"
	"errors"
	"fmt"
)

const (
	defaultMaxPendingPerPayer = 4
	defaultMaxPending         = 1000
	defaultMaxChannels        = 10000
	defaultOpenExpirySeconds  = 3600
	defaultMaxBEEFBytes       = 1 << 20
	defaultStaleTipMinutes    = 90
	defaultTerminalKeepBlocks = 144
)

func (c Config) withAdmissionDefaults() Config {
	if c.MinOutputSatoshis == 0 {
		c.MinOutputSatoshis = 1
	}
	if c.MaxPendingPerPayer == 0 {
		c.MaxPendingPerPayer = defaultMaxPendingPerPayer
	}
	if c.MaxPending == 0 {
		c.MaxPending = defaultMaxPending
	}
	if c.MaxChannels == 0 {
		c.MaxChannels = defaultMaxChannels
	}
	if c.OpenExpirySeconds == 0 {
		c.OpenExpirySeconds = defaultOpenExpirySeconds
	}
	if c.MaxBEEFBytes == 0 {
		c.MaxBEEFBytes = defaultMaxBEEFBytes
	}
	if c.TerminalKeepBlocks == 0 {
		c.TerminalKeepBlocks = defaultTerminalKeepBlocks
	}
	if c.StaleTipMinutes == 0 {
		c.StaleTipMinutes = defaultStaleTipMinutes
	}
	return c
}

func (s *Service) MaxBEEFBytes() int { return s.config.MaxBEEFBytes }

// Authorize checks the caller against the channel's metadata; it never reads
// the record's file (CH2 nit).
func (s *Service) Authorize(channelID, payerIdentity string) error {
	record, ok := s.store.admissionEntry(channelID)
	if !ok || record.PayerIdentityKey != payerIdentity {
		return coded(CodeUnknownChannel, errors.New("channel not found"))
	}
	return nil
}

// pruneExpired deletes expired pending channels before an admission. Candidates
// come from the metadata snapshot, so a non-candidate, such as an active record
// with its retained BEEFs, is never copied; a candidate's metadata is read again
// under its channel lock, and it is deleted only if it is still expired.
func (s *Service) pruneExpired(ctx context.Context) error {
	tip, err := s.chain.CurrentHeight(ctx)
	if err != nil {
		return fmt.Errorf("read header tip for channel expiry: %w", err)
	}
	now := s.now().Unix()
	for _, record := range s.store.admissionSnapshot() {
		if !s.expired(record, tip, now) {
			continue
		}
		if s.beforePruneLock != nil {
			if current, exists := s.store.Get(record.ChannelID); exists {
				s.beforePruneLock(current)
			}
		}
		lock := s.channelLock(record.ChannelID)
		lock.Lock()
		current, exists := s.store.admissionEntry(record.ChannelID)
		// A write-uncertain record is never pruned (CH2-P1): disk may hold a
		// later state than memory, and only a restart reconciles them.
		if exists && !s.store.IsUnavailable(record.ChannelID) && s.expired(current, tip, now) {
			if err := s.store.Delete(current.ChannelID); err != nil {
				lock.Unlock()
				return fmt.Errorf("delete expired channel %s: %w", current.ChannelID, err)
			}
		}
		lock.Unlock()
	}
	s.retireTerminal(tip)
	return nil
}

// expired reports whether a pending channel may be pruned: an unfunded open
// past the wall-clock expiry, or an unconfirmed deposit past its refund lock.
// A deposit that has ever confirmed is never pruned (CH2-P2): its refund
// signature protects real funds. A record with an accepted update is never
// pruned either (CH2-P6): CH2's close owns it.
func (s *Service) expired(record admissionRecord, tip uint32, now int64) bool {
	if record.LastSequence != 0 {
		return false
	}
	return (record.State == StateOpened && now-record.OpenedAt >= s.config.OpenExpirySeconds) ||
		(record.State == StateAwaitingConfirmation && !record.Confirmed && tip >= record.RefundLockTime)
}

func (s *Service) checkOpenAdmission(payerIdentity string) error {
	// Every stored record in any state counts, and so does every write-uncertain
	// id that holds no record (K3); terminal records retire after
	// channels.terminal_keep_blocks.
	pending, pendingForPayer, total := 0, 0, s.store.poisonedOrphans()
	for _, record := range s.store.admissionSnapshot() {
		total++
		if record.State == StateOpened || record.State == StateAwaitingConfirmation {
			pending++
			if record.PayerIdentityKey == payerIdentity {
				pendingForPayer++
			}
		}
	}
	if pendingForPayer >= s.config.MaxPendingPerPayer || pending >= s.config.MaxPending || total >= s.config.MaxChannels {
		return coded(CodeTooMany, errors.New("channel admission limit reached"))
	}
	return nil
}

func (s *Service) checkBEEFSize(beef []byte) error {
	if len(beef) > s.config.MaxBEEFBytes {
		return coded(CodeTooLarge, errors.New("BEEF exceeds channel limit"))
	}
	return nil
}
