package storage

import (
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// TopicOutputCheck tests page and graph candidates in one read view.
type TopicOutputCheck = func(*transaction.Outpoint) (bool, error)

// OpenOutputFilter opens a topic's read view. A nil check means the topic is
// unavailable. The release function is valid even when the check is nil.
type OpenOutputFilter func(context.Context) (TopicOutputCheck, func(), error)

// SetIdentityOutputFilter binds the store to the identity service for this boot.
func (s *Storage) SetIdentityOutputFilter(open OpenOutputFilter) {
	s.identityOutputFilter.Store(&open)
}

// OpenTopicOutputFilter applies the same policy to score scans, primary
// listings and terminal GASP checks, even without a topic manager.
func (s *Storage) OpenTopicOutputFilter(ctx context.Context, topic string) (TopicOutputCheck, func(), error) {
	if topic != topics.IdentityTopicName {
		return allowTopicOutput, func() {}, nil
	}
	if open := s.identityOutputFilter.Load(); open != nil {
		return (*open)(ctx)
	}
	return nil, func() {}, nil
}

func allowTopicOutput(*transaction.Outpoint) (bool, error) { return true, nil }

type scoreAfterKey struct{}

// WithScoreAfter adds the outpoint part of a score cursor when a public GASP
// page cuts through a group of outputs with the same score.
func WithScoreAfter(ctx context.Context, after *transaction.Outpoint) context.Context {
	return context.WithValue(ctx, scoreAfterKey{}, after)
}
