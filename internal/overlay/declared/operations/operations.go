// Package operations is the shared, restart-applied declaration file surface
// used by the operator CLI and admin API.
package operations

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"golang.org/x/sys/unix"
)

type Entry struct {
	File                   string        `json:"file"`
	Manager                string        `json:"manager"`
	Service                string        `json:"service"`
	Fingerprint            string        `json:"fingerprint"`
	Mode                   declared.Mode `json:"mode,omitempty"`
	ShipAdvertisable       bool          `json:"ship_advertisable"`
	ReindexSuggested       bool          `json:"reindex_suggested,omitempty"`
	IndexCompletionPending int           `json:"index_completion_pending,omitempty"`
}

func EntryFromLoaded(item declared.Loaded) Entry {
	return Entry{
		File: item.File, Manager: item.Decl.Manager, Service: item.Decl.Service,
		Fingerprint: item.Fingerprint, Mode: item.Decl.Mode,
		ShipAdvertisable: publication.AdvertisableName(overlay.ProtocolSHIP, item.Decl.Manager),
	}
}

type Refusal struct {
	File        string `json:"file,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Code        string `json:"code"`
	Message     string `json:"message"`
	Location    string `json:"location,omitempty"`
}

type State struct {
	Loaded  []Entry   `json:"loaded"`
	Refused []Refusal `json:"refused"`
}

type RefusalError struct {
	Code     string
	Message  string
	Location string `json:"location,omitempty"`
}

func (e *RefusalError) Error() string { return e.Code + ": " + e.Message }

func List(dir string, reserved []string) State {
	state := State{Loaded: make([]Entry, 0), Refused: make([]Refusal, 0)}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return state
	}
	loaded, refused := declared.LoadDir(dir, reserved)
	state.Loaded = make([]Entry, 0, len(loaded))
	state.Refused = make([]Refusal, 0, len(refused))
	for _, item := range loaded {
		state.Loaded = append(state.Loaded, EntryFromLoaded(item))
	}
	for _, item := range refused {
		state.Refused = append(state.Refused, Refusal{File: item.File, Fingerprint: item.Fingerprint, Code: string(item.Code), Message: item.Message, Location: item.Location})
	}
	return state
}

func Check(data []byte, dir string, reserved []string) (*declared.Declaration, string, error) {
	declaration, err := declared.Parse(data)
	if err != nil {
		return nil, "", refusal(err)
	}
	sum := sha256.Sum256(data)
	fingerprint := hex.EncodeToString(sum[:])
	candidateFile := declaration.Manager + ".json"
	if err := declared.CheckDirAfterWrite(dir, candidateFile); err != nil {
		return nil, "", refusal(err)
	}
	state := List(dir, reserved)
	for _, item := range state.Refused {
		if item.File == "" && item.Code != string(declared.CodeTooManyFiles) {
			return nil, "", &RefusalError{Code: item.Code, Message: item.Message}
		}
	}
	for _, entry := range state.Loaded {
		if entry.Manager == declaration.Manager || entry.Service == declaration.Service {
			if entry.Manager == declaration.Manager && entry.Service == declaration.Service && entry.Fingerprint == fingerprint {
				return declaration, fingerprint, nil
			}
			return nil, "", &RefusalError{Code: string(declared.CodeDuplicateName), Message: "manager or service name is already installed; remove it first"}
		}
	}
	for _, entry := range state.Refused {
		if entry.File == "" || entry.File == candidateFile || entry.Fingerprint == "" {
			continue
		}
		claimed := parseRefusedDeclaration(dir, entry)
		if claimed != nil && (claimed.Manager == declaration.Manager || claimed.Service == declaration.Service) {
			return nil, "", &RefusalError{Code: string(declared.CodeDuplicateName), Message: "manager or service name is already installed; remove it first"}
		}
	}
	for _, name := range reserved {
		if declaration.Manager == name || declaration.Service == name {
			return nil, "", &RefusalError{Code: string(declared.CodeReservedName), Message: "manager or service name is reserved"}
		}
	}
	return declaration, fingerprint, nil
}

func parseRefusedDeclaration(dir string, entry Refusal) *declared.Declaration {
	path := filepath.Join(dir, entry.File)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	file := os.NewFile(uintptr(fd), entry.File)
	if file == nil {
		_ = unix.Close(fd)
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, 64<<10+1))
	if err != nil || len(data) > 64<<10 {
		return nil
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != entry.Fingerprint {
		return nil
	}
	declaration, err := declared.Parse(data)
	if err != nil {
		return nil
	}
	return declaration
}

// RefusedNames returns the validated names claimed by a refused file whose
// fingerprint still matches the refusal snapshot.
func RefusedNames(dir string, entry Refusal) (manager, service string, ok bool) {
	declaration := parseRefusedDeclaration(dir, entry)
	if declaration == nil {
		return "", "", false
	}
	return declaration.Manager, declaration.Service, true
}

func Add(data []byte, dir string, reserved []string) (*declared.Declaration, string, error) {
	declaration, fingerprint, err := Check(data, dir, reserved)
	if err != nil {
		return nil, "", err
	}
	if err := writeOwnedDeclaration(dir, filepath.Join(dir, declaration.Manager+".json"), data); err != nil {
		return nil, "", fmt.Errorf("write declaration: %w", err)
	}
	return declaration, fingerprint, nil
}

func Remove(manager, dir string) error {
	if declared.NameExceedsFileLimit(manager) {
		return refusal(declared.InvalidNameError())
	}
	if !IsManagerName(manager) {
		return &RefusalError{Code: string(declared.CodeBadName), Message: "manager name is invalid"}
	}
	return removeWithAdvertRetention(manager, dir)
}

func IsManagerName(manager string) bool {
	return declared.IsManagerName(manager)
}

func refusal(err error) error {
	var typed *declared.Error
	if errors.As(err, &typed) {
		return &RefusalError{Code: string(typed.Code), Message: typed.Message, Location: typed.Location}
	}
	return &RefusalError{Code: string(declared.CodeInvalid), Message: "declaration is invalid"}
}
