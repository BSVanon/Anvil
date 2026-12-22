package sidecar

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// The presence marker records the envelope-bound topic names, so a restart
// with an unreadable state file still knows which topics to hold. A node
// with no envelope binding keeps the empty marker of earlier builds.
type stateMarker struct {
	EnvelopeTopics []*string `json:"envelope_topics"`
}

func markerPath(path string) string { return path + ".present" }

// readStateMarker returns the recorded topics, sorted. present is false when
// there is no marker; ok is false when a marker exists but cannot be read
// as a regular file holding a valid topic list. The marker holds no secret,
// so its mode and owner are not checked. Every writer gives it the owner of
// the state file (markerOwner), so a root-run command leaves it readable by
// the daemon user.
func readStateMarker(path string) (topics []string, present, ok bool) {
	data, stamp, err := readSidecarBytes(markerPath(path), false, false, maxStateFileBytes)
	if err == nil && stamp == (fileStamp{}) {
		return nil, false, true // readSidecarBytes found no file
	}
	if err != nil || !utf8.Valid(data) {
		return nil, true, false
	}
	if len(data) == 0 {
		return nil, true, true
	}
	var marker stateMarker
	if json.Unmarshal(data, &marker) != nil || marker.EnvelopeTopics == nil {
		return nil, true, false
	}
	for _, name := range marker.EnvelopeTopics {
		if name == nil || !validEnvelopeTopicName(*name) {
			return nil, true, false
		}
		topics = append(topics, *name)
	}
	slices.Sort(topics)
	return slices.Compact(topics), true, true
}

// writeStateMarker replaces the marker atomically. No topics is the empty
// marker.
func writeStateMarker(path string, topics []string) error {
	var data []byte
	if len(topics) != 0 {
		names := make([]*string, len(topics))
		for i := range topics {
			names[i] = &topics[i]
		}
		encoded, err := json.Marshal(stateMarker{EnvelopeTopics: names})
		if err != nil {
			return err
		}
		data = append(encoded, '\n')
	}
	uid, gid := markerOwner(path)
	if err := sitesfile.AtomicWriteFile(markerPath(path), data, 0600, uid, gid); err != nil {
		return err
	}
	// The replace keeps an existing marker's owner. Give it the state file's,
	// best effort, so a marker an earlier root-run write left root-owned is
	// readable by the daemon user again.
	if uid >= 0 || gid >= 0 {
		_ = os.Lchown(markerPath(path), uid, gid)
	}
	return nil
}

// markStateSaved creates the empty marker when none exists, owned like the
// state file.
func markStateSaved(path string) error {
	marker, err := os.OpenFile(markerPath(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if uid, gid := markerOwner(path); uid >= 0 || gid >= 0 {
		_ = marker.Chown(uid, gid) // best effort, as in sitesfile.AtomicWriteFile
	}
	return marker.Close()
}

// markerOwner is the owner a new marker is given: that of the state file, or
// of its directory before the state file exists. A command run as root then
// does not leave the daemon user a marker it cannot open, which would hold
// every data topic. An existing marker keeps its owner when replaced.
func markerOwner(path string) (uid, gid int) {
	for _, candidate := range []string{path, filepath.Dir(path)} {
		if info, err := os.Stat(candidate); err == nil {
			if stat, ok := info.Sys().(*syscall.Stat_t); ok {
				return int(stat.Uid), int(stat.Gid)
			}
		}
	}
	return -1, -1
}

// recordMarkerTopics makes the marker name topics. With keep set, used
// before the state rename, topics already recorded stay, so a crash on
// either side of the rename leaves a marker naming every bound topic.
func recordMarkerTopics(path string, topics []string, keep bool) error {
	recorded, present, ok := readStateMarker(path)
	next := topics
	if keep {
		if len(topics) == 0 {
			return nil
		}
		if ok {
			next = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(recorded), topics...))))
		}
	}
	switch {
	case present && ok && slices.Equal(recorded, next):
		return nil
	case !present && len(next) == 0:
		return markStateSaved(path)
	}
	return writeStateMarker(path, next)
}

// stateEnvelopeTopics returns the sorted envelope topics named anywhere in
// encoded state: its binding slot and every registry row.
func stateEnvelopeTopics(data []byte) []string {
	var envelope stateEnvelope
	var payload statePayload
	if json.Unmarshal(data, &envelope) != nil || json.Unmarshal(envelope.Payload, &payload) != nil {
		return nil
	}
	var names []string
	if len(payload.Bindings) > int(envelopeBinding) {
		names = append(names, payload.Bindings[envelopeBinding]...)
	}
	var rows []struct {
		EnvelopeTopics []string `json:"envelope_topics"`
	}
	if json.Unmarshal(payload.Registry, &rows) == nil {
		for _, row := range rows {
			names = append(names, row.EnvelopeTopics...)
		}
	}
	return sortedTopics(slices.DeleteFunc(names, func(name string) bool { return !validEnvelopeTopicName(name) }))
}

func sortedTopics(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	return slices.Compact(slices.Sorted(slices.Values(names)))
}

// Record valid snapshots saved by an earlier build or restored from backup,
// and repair a marker that no longer names the loaded state's topics.
func ensureStateMarker(path string, topics []string, check func() error) error {
	recorded, present, ok := readStateMarker(path)
	if present && ok && slices.Equal(recorded, topics) {
		return nil
	}
	if check == nil {
		return errLockRequired
	}
	if check() != nil || recordMarkerTopics(path, topics, false) != nil || fsutil.SyncDir(filepath.Dir(path)) != nil {
		return stateError(StateUnreadable)
	}
	return nil
}
