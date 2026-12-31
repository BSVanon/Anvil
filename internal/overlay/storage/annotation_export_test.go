package storage

import "io"

func (s *Storage) SetBatchAnnotatorErrorForTest(hook func() error) {
	s.batchAnnotatorHook = hook
}

func (s *Storage) SetTopicSequenceRandomForTest(reader io.Reader) {
	s.topicSequenceRandom = reader
}
