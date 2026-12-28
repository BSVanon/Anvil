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

const (
	maxDeclarationFiles    = 64
	maxNamedDirectoryFiles = 128
	maxDirectoryEntries    = 4096
)

var errTooManyDirectoryEntries = errors.New("too many directory entries")

const (
	refusalUnsafeDirectory    = "declaration directory cannot be read"
	refusalTooManyEntries     = "declaration directory contains too many entries"
	refusalTooManyFiles       = "declaration directory contains more than 64 entries"
	refusalUnsafeFile         = "declaration file cannot be read safely"
	refusalInvalid            = "declaration is invalid"
	refusalCapExceeded        = "declaration exceeds a limit"
	refusalUnsupportedVersion = "declaration version is not supported"
	refusalNameMismatch       = "file name does not equal manager plus .json"
	refusalReservedName       = "manager or service name is reserved"
	refusalDuplicateName      = "manager or service name is claimed by more than one file"
)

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
	Location    string
	Omitted     int
}

type loadCandidate struct {
	file        string
	fingerprint string
	declaration *Declaration
}

type loadHooks struct {
	afterFstat     func(string)
	read           func(io.Reader) ([]byte, error)
	directoryNames func(string, int) ([]string, int, error)
}

// LoadDir safely loads every independently valid declaration directly in dir.
func LoadDir(dir string, reserved []string) (loaded []Loaded, refused []Refused) {
	return loadDir(dir, reserved, loadHooks{})
}

// CheckDirAfterWrite validates the declaration directory as it would exist
// after candidateFile is written. An existing candidate is a replacement and
// therefore does not increase the loader's entry count.
func CheckDirAfterWrite(dir, candidateFile string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return fail(CodeUnsafeFile, "declaration directory cannot be read")
	}
	_, total, err := smallestDirectoryNames(dir, maxDeclarationFiles+1)
	if err != nil {
		if errors.Is(err, errTooManyDirectoryEntries) {
			return fail(CodeTooManyEntries, "declaration directory contains too many entries")
		}
		return fail(CodeUnsafeFile, "declaration directory cannot be read")
	}
	if _, err := os.Lstat(filepath.Join(dir, candidateFile)); errors.Is(err, os.ErrNotExist) {
		total++
	} else if err != nil {
		return fail(CodeUnsafeFile, "declaration directory cannot be read")
	}
	if total > maxDeclarationFiles {
		return fail(CodeTooManyFiles, "declaration directory contains more than 64 entries")
	}
	return nil
}

func loadDir(dir string, reserved []string, hooks loadHooks) (loaded []Loaded, refused []Refused) {
	scanNames := smallestDirectoryNames
	if hooks.directoryNames != nil {
		scanNames = hooks.directoryNames
	}
	names, total, err := scanNames(dir, maxNamedDirectoryFiles+1)
	if err != nil {
		if errors.Is(err, errTooManyDirectoryEntries) {
			return nil, []Refused{{Code: CodeTooManyEntries, Message: refusalTooManyEntries}}
		}
		return nil, []Refused{{Code: CodeUnsafeFile, Message: refusalUnsafeDirectory}}
	}
	lastNamed := min(total, maxNamedDirectoryFiles)
	for i := maxDeclarationFiles; i < lastNamed; i++ {
		refused = append(refused, Refused{
			File: names[i], Code: CodeTooManyFiles,
			Message: refusalTooManyFiles,
		})
	}
	if total > maxNamedDirectoryFiles {
		refused = append(refused, Refused{
			Code: CodeTooManyFiles, Message: refusalTooManyFiles,
			Omitted: total - maxNamedDirectoryFiles,
		})
	}
	if len(names) > maxDeclarationFiles {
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
			refused = append(refused, Refused{File: name, Code: CodeUnsafeFile, Message: refusalUnsafeFile})
			continue
		}
		stem, ok := declarationFileStem(name)
		if !ok {
			refused = append(refused, Refused{
				File: name, Fingerprint: fingerprint, Code: CodeBadName,
				Message: declarationNameLimitMessage(),
			})
			continue
		}
		declaration, code, location, parsed := parseDeclarationForLoad(data)
		if !parsed {
			refused = append(refused, Refused{
				File: name, Fingerprint: fingerprint, Code: code,
				Message: refusalMessage(code), Location: location,
			})
			continue
		}
		if stem != declaration.Manager {
			refused = append(refused, Refused{
				File: name, Fingerprint: fingerprint, Code: CodeNameMismatch,
				Message: refusalNameMismatch,
			})
			continue
		}
		if _, found := reservedSet[declaration.Manager]; found {
			refused = append(refused, Refused{File: name, Fingerprint: fingerprint, Code: CodeReservedName, Message: refusalReservedName})
			continue
		}
		if _, found := reservedSet[declaration.Service]; found {
			refused = append(refused, Refused{File: name, Fingerprint: fingerprint, Code: CodeReservedName, Message: refusalReservedName})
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
				Message: refusalDuplicateName,
			})
			continue
		}
		loaded = append(loaded, Loaded{File: candidate.file, Fingerprint: candidate.fingerprint, Decl: candidate.declaration})
	}
	sort.Slice(loaded, func(i, j int) bool { return loaded[i].File < loaded[j].File })
	sort.SliceStable(refused, func(i, j int) bool {
		if refused[i].File == "" {
			return false
		}
		if refused[j].File == "" {
			return true
		}
		return refused[i].File < refused[j].File
	})
	return loaded, refused
}

func parseDeclarationForLoad(data []byte) (*Declaration, Code, string, bool) {
	declaration, err := Parse(data)
	if err != nil {
		location := ""
		if typed, ok := err.(*Error); ok {
			location = typed.Location
		}
		return nil, errorCode(err), location, false
	}
	return declaration, "", "", true
}

func refusalMessage(code Code) string {
	switch code {
	case CodeBadName:
		return declarationNameLimitMessage()
	case CodeBadMode:
		return badModeMessage
	case CodeCapExceeded:
		return refusalCapExceeded
	case CodeUnsupportedVersion:
		return refusalUnsupportedVersion
	default:
		return refusalInvalid
	}
}

func smallestDirectoryNames(dir string, limit int) ([]string, int, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, 0, err
	}
	if !info.IsDir() {
		return nil, 0, errors.New("declaration path is not a directory")
	}
	directory, err := os.Open(dir)
	if err != nil {
		return nil, 0, err
	}
	defer directory.Close()
	return scanDirectoryNames(func(batch int) ([]string, error) {
		entries, readErr := directory.ReadDir(batch)
		names := make([]string, len(entries))
		for i := range entries {
			names[i] = entries[i].Name()
		}
		return names, readErr
	}, limit)
}

func scanDirectoryNames(read func(int) ([]string, error), limit int) ([]string, int, error) {
	selected := &maxNameHeap{}
	heap.Init(selected)
	total := 0
	for {
		batch := min(maxDeclarationFiles, maxDirectoryEntries+1-total)
		entries, readErr := read(batch)
		total += len(entries)
		if total > maxDirectoryEntries {
			return nil, total, errTooManyDirectoryEntries
		}
		for _, name := range entries {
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
			return nil, total, readErr
		}
	}
	names := append([]string(nil), (*selected)...)
	sort.Strings(names)
	return names, total, nil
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
	read := io.ReadAll
	if hooks.read != nil {
		read = hooks.read
	}
	data, err := read(io.LimitReader(file, maxFileBytes+1))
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
	return stem, IsManagerName(stem)
}
