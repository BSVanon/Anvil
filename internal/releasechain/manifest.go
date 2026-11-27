package releasechain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BSVanon/Anvil/internal/release"
)

const (
	ManifestFormat       = "anvil-release-manifest"
	ManifestVersion      = 1
	MaxManifestData      = 64 << 10
	MaxChecksumsData     = 64 << 10
	MaxSignatureFileData = 4 << 10
	MaxBinarySize        = 256 << 20
	MaxPartsPerBinary    = 1024
)

var txidPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type Manifest struct {
	Format    string           `json:"format"`
	Version   int              `json:"version"`
	Tag       string           `json:"tag"`
	Checksums []byte           `json:"checksums"`
	Signature []byte           `json:"signature"`
	Binaries  []ManifestBinary `json:"binaries"`
}

type ManifestBinary struct {
	Name             string   `json:"name"`
	Size             int64    `json:"size"`
	SHA256           string   `json:"sha256"`
	Compression      string   `json:"compression"`
	CompressedSize   int64    `json:"compressed_size"`
	CompressedSHA256 string   `json:"compressed_sha256"`
	Parts            []string `json:"parts"`
}

type manifestWire struct {
	Format    *string       `json:"format"`
	Version   *int          `json:"version"`
	Tag       *string       `json:"tag"`
	Checksums *[]byte       `json:"checksums"`
	Signature *[]byte       `json:"signature"`
	Binaries  *[]binaryWire `json:"binaries"`
}
type binaryWire struct {
	Name             *string   `json:"name"`
	Size             *int64    `json:"size"`
	SHA256           *string   `json:"sha256"`
	Compression      *string   `json:"compression"`
	CompressedSize   *int64    `json:"compressed_size"`
	CompressedSHA256 *string   `json:"compressed_sha256"`
	Parts            *[]string `json:"parts"`
}

func EncodeManifest(m Manifest) ([]byte, error) {
	if err := ValidateManifest(&m); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxManifestData {
		return nil, errors.New("manifest exceeds 64 KiB")
	}
	return raw, nil
}

func DecodeManifest(raw []byte) (*Manifest, error) {
	if len(raw) > MaxManifestData {
		return nil, errors.New("manifest exceeds 64 KiB")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var w manifestWire
	if err := dec.Decode(&w); err != nil {
		return nil, fmt.Errorf("decode manifest: %s", BoundedQuote(err.Error()))
	}
	if err := requireEOF(dec); err != nil {
		return nil, err
	}
	if w.Format == nil || w.Version == nil || w.Tag == nil || w.Checksums == nil || w.Signature == nil || w.Binaries == nil {
		return nil, errors.New("manifest is missing a required field")
	}
	m := &Manifest{Format: *w.Format, Version: *w.Version, Tag: *w.Tag, Checksums: *w.Checksums, Signature: *w.Signature}
	for i, b := range *w.Binaries {
		if b.Name == nil || b.Size == nil || b.SHA256 == nil || b.Compression == nil || b.CompressedSize == nil || b.CompressedSHA256 == nil || b.Parts == nil {
			return nil, fmt.Errorf("binary %d is missing a required field", i+1)
		}
		m.Binaries = append(m.Binaries, ManifestBinary{*b.Name, *b.Size, *b.SHA256, *b.Compression, *b.CompressedSize, *b.CompressedSHA256, *b.Parts})
	}
	if err := ValidateManifest(m); err != nil {
		return nil, err
	}
	return m, nil
}

func requireEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("data follows manifest JSON value")
		}
		return fmt.Errorf("data follows manifest JSON value: %s", BoundedQuote(err.Error()))
	}
	return nil
}

func ValidateManifest(m *Manifest) error {
	if m == nil || m.Format != ManifestFormat || m.Version != ManifestVersion {
		return errors.New("unsupported release manifest format or version")
	}
	if err := release.ValidTag(m.Tag); err != nil {
		return err
	}
	if len(m.Checksums) > MaxChecksumsData {
		return errors.New("decoded checksums exceed 64 KiB")
	}
	if len(m.Signature) > MaxSignatureFileData {
		return errors.New("decoded signature exceeds 4 KiB")
	}
	checksums, err := ParseChecksums(m.Checksums)
	if err != nil {
		return err
	}
	names, parts := map[string]bool{}, map[string]bool{}
	for _, b := range m.Binaries {
		if filepath.Base(b.Name) != b.Name || b.Name == "." || b.Name == ".." {
			return fmt.Errorf("unsafe binary name %s", BoundedQuote(b.Name))
		}
		if b.Name == "" || names[b.Name] {
			return fmt.Errorf("duplicate or empty binary name %s", BoundedQuote(b.Name))
		}
		names[b.Name] = true
		want, ok := checksums[b.Name]
		if !ok {
			return fmt.Errorf("binary %s is not listed in checksums", BoundedQuote(b.Name))
		}
		if b.SHA256 != want {
			return fmt.Errorf("binary %s SHA-256 differs from checksums", BoundedQuote(b.Name))
		}
		if b.Compression != "zstd" {
			return fmt.Errorf("binary %s has unsupported compression %s", BoundedQuote(b.Name), BoundedQuote(b.Compression))
		}
		if b.Size < 1 || b.Size > MaxBinarySize || b.CompressedSize < 1 || b.CompressedSize > MaxBinarySize {
			return fmt.Errorf("binary %s size is outside 1..256 MiB", BoundedQuote(b.Name))
		}
		if !validSHA256(b.CompressedSHA256) {
			return fmt.Errorf("binary %s has invalid compressed SHA-256", BoundedQuote(b.Name))
		}
		if len(b.Parts) < 1 || len(b.Parts) > MaxPartsPerBinary {
			return fmt.Errorf("binary %s has invalid part count", BoundedQuote(b.Name))
		}
		for _, part := range b.Parts {
			if !txidPattern.MatchString(part) {
				return fmt.Errorf("invalid part txid %s", BoundedQuote(part))
			}
			if parts[part] {
				return fmt.Errorf("duplicate part txid %s", BoundedQuote(part))
			}
			parts[part] = true
		}
	}
	if len(m.Binaries) == 0 {
		return errors.New("manifest has no binaries")
	}
	return nil
}

func ParseChecksums(raw []byte) (map[string]string, error) {
	result := make(map[string]string)
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 || !validSHA256(fields[0]) {
			return nil, errors.New("invalid checksums.txt entry")
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == "" || result[name] != "" {
			return nil, fmt.Errorf("invalid or duplicate checksum name %s", BoundedQuote(name))
		}
		result[name] = strings.ToLower(fields[0])
	}
	if len(result) == 0 {
		return nil, errors.New("checksums.txt has no entries")
	}
	return result, nil
}

func validSHA256(value string) bool {
	if value != strings.ToLower(value) || len(value) != sha256.Size*2 {
		return false
	}
	b, err := hex.DecodeString(value)
	return err == nil && len(b) == sha256.Size
}
