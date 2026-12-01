package declared

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

const maxDeclarationFiles = 64

// Loaded is one declaration accepted from a directory.
type Loaded struct {
	File        string
	Fingerprint string
	Decl        *Declaration
}

// Refused is one directory entry that could not be loaded.
type Refused struct {
	File        string
	Fingerprint string
	Code        Code
	Message     string
}

type loadCandidate struct {
	file        string
	fingerprint string
	declaration *Declaration
}

type loadHooks struct {
	afterFstat func(string)
}

// LoadDir safely loads every independently valid declaration directly in dir.
func LoadDir(dir string, reserved []string) (loaded []Loaded, refused []Refused) {
	return loadDir(dir, reserved, loadHooks{})
}

func loadDir(dir string, reserved []string, hooks loadHooks) (loaded []Loaded, refused []Refused) {
	names, err := smallestDirectoryNames(dir, maxDeclarationFiles+1)
	if err != nil {
		return nil, []Refused{{Code: CodeUnsafeFile, Message: "cannot read declaration directory"}}
	}
	if len(names) > maxDeclarationFiles {
		refused = append(refused, Refused{
			File: names[maxDeclarationFiles], Code: CodeTooManyFiles,
			Message: "declaration directory contains more than 64 entries; later lexical names were not inspected",
		})
		names = names[:maxDeclarationFiles]
	}
	reservedSet := make(map[string]struct{}, len(reserved))
	for _, name := range reserved {
		reservedSet[name] = struct{}{}
	}
	candidates := make([]loadCandidate, 0, len(names))
	for _, name := range names {
		data, fingerprint, readErr := readDeclarationFile(dir, name, hooks)
		if readErr != nil {
			refused = append(refused, Refused{File: name, Code: CodeUnsafeFile, Message: readErr.Error()})
			continue
		}
		stem, ok := declarationFileStem(name)
		if !ok {
			refused = append(refused, Refused{
				File: name, Fingerprint: fingerprint, Code: CodeBadName,
				Message: "file name must be a BRC-87 manager name plus .json",
			})
			continue
		}
		declaration, parseErr := Parse(data)
		if parseErr != nil {
			refused = append(refused, Refused{
				File: name, Fingerprint: fingerprint, Code: errorCode(parseErr), Message: messageOf(parseErr),
			})
			continue
		}
		if stem != declaration.Manager {
			refused = append(refused, Refused{
				File: name, Fingerprint: fingerprint, Code: CodeNameMismatch,
				Message: "file name does not equal manager plus .json",
			})
			continue
		}
		if _, found := reservedSet[declaration.Manager]; found {
			refused = append(refused, Refused{File: name, Fingerprint: fingerprint, Code: CodeReservedName, Message: "manager name is reserved"})
			continue
		}
		if _, found := reservedSet[declaration.Service]; found {
			refused = append(refused, Refused{File: name, Fingerprint: fingerprint, Code: CodeReservedName, Message: "service name is reserved"})
			continue
		}
		candidates = append(candidates, loadCandidate{file: name, fingerprint: fingerprint, declaration: declaration})
	}

	managerCount := make(map[string]int)
	serviceCount := make(map[string]int)
	for _, candidate := range candidates {
		managerCount[candidate.declaration.Manager]++
		serviceCount[candidate.declaration.Service]++
	}
	for _, candidate := range candidates {
		if managerCount[candidate.declaration.Manager] > 1 || serviceCount[candidate.declaration.Service] > 1 {
			refused = append(refused, Refused{
				File: candidate.file, Fingerprint: candidate.fingerprint, Code: CodeDuplicateName,
				Message: "manager or service name is claimed by more than one file",
			})
			continue
		}
		loaded = append(loaded, Loaded{File: candidate.file, Fingerprint: candidate.fingerprint, Decl: candidate.declaration})
	}
	sort.Slice(loaded, func(i, j int) bool { return loaded[i].File < loaded[j].File })
	sort.Slice(refused, func(i, j int) bool { return refused[i].File < refused[j].File })
	return loaded, refused
}

func smallestDirectoryNames(dir string, limit int) ([]string, error) {
	directory, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	selected := &maxNameHeap{}
	heap.Init(selected)
	for {
		entries, readErr := directory.ReadDir(maxDeclarationFiles)
		for _, entry := range entries {
			name := entry.Name()
			if selected.Len() < limit {
				heap.Push(selected, name)
			} else if name < (*selected)[0] {
				(*selected)[0] = name
				heap.Fix(selected, 0)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	names := append([]string(nil), (*selected)...)
	sort.Strings(names)
	return names, nil
}

type maxNameHeap []string

func (h maxNameHeap) Len() int           { return len(h) }
func (h maxNameHeap) Less(i, j int) bool { return h[i] > h[j] }
func (h maxNameHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *maxNameHeap) Push(value any)    { *h = append(*h, value.(string)) }
func (h *maxNameHeap) Pop() any {
	old := *h
	value := old[len(old)-1]
	*h = old[:len(old)-1]
	return value
}

func readDeclarationFile(dir, name string, hooks loadHooks) ([]byte, string, error) {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, "", fail(CodeUnsafeFile, "cannot inspect file")
	}
	if !info.Mode().IsRegular() {
		return nil, "", fail(CodeUnsafeFile, "entry is not a regular file")
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", fail(CodeUnsafeFile, "cannot safely open file")
	}
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		_ = unix.Close(fd)
		return nil, "", fail(CodeUnsafeFile, "cannot safely open file")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return nil, "", fail(CodeUnsafeFile, "opened entry is not a regular file")
	}
	if opened.Size() > maxFileBytes {
		return nil, "", fail(CodeUnsafeFile, "file exceeds 64 KiB")
	}
	if hooks.afterFstat != nil {
		hooks.afterFstat(path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, "", fail(CodeUnsafeFile, "cannot read file")
	}
	if len(data) > maxFileBytes {
		return nil, "", fail(CodeUnsafeFile, "file exceeds 64 KiB")
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

func declarationFileStem(name string) (string, bool) {
	if filepath.Ext(name) != ".json" || strings.Count(name, ".") != 1 {
		return "", false
	}
	stem := strings.TrimSuffix(name, ".json")
	return stem, managerNameRE.MatchString(stem) && len(stem) <= 50
}
