package releasechain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/klauspost/compress/zstd"
)

type Fetcher interface {
	FetchRawTx(context.Context, string) ([]byte, string, error)
}

type VerifiedBinary struct {
	Name, Path, SHA256 string
	Size               int64
	cleanup            func()
}

func (v *VerifiedBinary) Cleanup() {
	if v != nil && v.cleanup != nil {
		v.cleanup()
	}
}

func FetchManifest(ctx context.Context, fetcher Fetcher, txid string) (*Manifest, error) {
	if !txidPattern.MatchString(txid) {
		return nil, errors.New("manifest txid must be 64 lowercase hex characters")
	}
	raw, _, err := fetcher.FetchRawTx(ctx, txid)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest transaction: %w", err)
	}
	manifest, _, err := ParseManifestTransaction(raw, txid)
	return manifest, err
}

// ParseManifestTransaction binds raw bytes to txid, finds the single manifest
// B record, and returns both the validated manifest and its exact encoded
// bytes. Discovery uses the latter to distinguish a replay from a conflict.
func ParseManifestTransaction(raw []byte, txid string) (*Manifest, []byte, error) {
	if !txidPattern.MatchString(txid) {
		return nil, nil, errors.New("manifest txid must be 64 lowercase hex characters")
	}
	if err := bindRawTransaction(raw, txid); err != nil {
		return nil, nil, fmt.Errorf("manifest transaction: %w", err)
	}
	record, err := FindSingleB(raw, ManifestMediaType, ManifestEncoding)
	if err != nil {
		return nil, nil, fmt.Errorf("manifest transaction: %w", err)
	}
	manifest, err := DecodeManifest(record.Data)
	if err != nil {
		return nil, nil, err
	}
	want := "anvil-" + manifest.Tag + "-manifest.json"
	if string(record.Filename) != want {
		return nil, nil, fmt.Errorf("manifest filename is %s; want %s", BoundedQuote(string(record.Filename)), BoundedQuote(want))
	}
	return manifest, append([]byte(nil), record.Data...), nil
}

func VerifyBinaryParts(ctx context.Context, fetcher Fetcher, binary ManifestBinary, tempRoot string) (*VerifiedBinary, error) {
	dir, err := os.MkdirTemp(tempRoot, "anvil-chain-*")
	if err != nil {
		return nil, fmt.Errorf("create private temporary directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	fail := func(err error) (*VerifiedBinary, error) { cleanup(); return nil, err }
	compressedPath := filepath.Join(dir, "release.zst")
	compressed, err := os.OpenFile(compressedPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fail(err)
	}
	h := sha256.New()
	written := int64(0)
	for i, txid := range binary.Parts {
		if err := ctx.Err(); err != nil {
			_ = compressed.Close()
			return fail(err)
		}
		raw, _, fetchErr := fetcher.FetchRawTx(ctx, txid)
		if fetchErr != nil {
			_ = compressed.Close()
			return fail(fmt.Errorf("fetch part %d: %w", i+1, fetchErr))
		}
		if bindErr := bindRawTransaction(raw, txid); bindErr != nil {
			_ = compressed.Close()
			return fail(fmt.Errorf("part %d: %w", i+1, bindErr))
		}
		record, decodeErr := FindSingleB(raw, PartMediaType, PartEncoding)
		if decodeErr != nil {
			_ = compressed.Close()
			return fail(fmt.Errorf("part %d: %w", i+1, decodeErr))
		}
		wantName := fmt.Sprintf("%s.zst.%03d", binary.Name, i+1)
		if string(record.Filename) != wantName {
			_ = compressed.Close()
			return fail(fmt.Errorf("part %d filename is %s; want %s", i+1, BoundedQuote(string(record.Filename)), BoundedQuote(wantName)))
		}
		if len(record.Data) > MaxPartData {
			_ = compressed.Close()
			return fail(fmt.Errorf("part %d exceeds %d bytes", i+1, MaxPartData))
		}
		if written+int64(len(record.Data)) > binary.CompressedSize {
			_ = compressed.Close()
			return fail(errors.New("parts exceed declared compressed size"))
		}
		if _, err = io.MultiWriter(compressed, h).Write(record.Data); err != nil {
			_ = compressed.Close()
			return fail(err)
		}
		written += int64(len(record.Data))
	}
	if err := compressed.Close(); err != nil {
		return fail(err)
	}
	if written != binary.CompressedSize {
		return fail(fmt.Errorf("compressed size is %d; want %d", written, binary.CompressedSize))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != binary.CompressedSHA256 {
		return fail(fmt.Errorf("compressed SHA-256 mismatch: got %s want %s", BoundedQuote(got), BoundedQuote(binary.CompressedSHA256)))
	}

	in, err := os.Open(compressedPath)
	if err != nil {
		return fail(err)
	}
	decoder, err := zstd.NewReader(in, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(MaxBinarySize+1), zstd.WithDecoderMaxWindow(MaxBinarySize))
	if err != nil {
		_ = in.Close()
		return fail(fmt.Errorf("open zstd stream: %w", err))
	}
	outPath := filepath.Join(dir, binary.Name)
	out, err := os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		decoder.Close()
		_ = in.Close()
		return fail(err)
	}
	plainHash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, plainHash), io.LimitReader(decoder, binary.Size+1))
	decoder.Close()
	closeInErr := in.Close()
	closeOutErr := out.Close()
	if copyErr != nil {
		return fail(fmt.Errorf("decompress binary: %w", copyErr))
	}
	if closeInErr != nil || closeOutErr != nil {
		return fail(errors.New("close verified binary temporary file failed"))
	}
	if n != binary.Size {
		return fail(fmt.Errorf("decompressed size is %d; want %d", n, binary.Size))
	}
	if got := hex.EncodeToString(plainHash.Sum(nil)); got != binary.SHA256 {
		return fail(fmt.Errorf("binary SHA-256 mismatch: got %s want %s", BoundedQuote(got), BoundedQuote(binary.SHA256)))
	}
	return &VerifiedBinary{Name: binary.Name, Path: outPath, SHA256: binary.SHA256, Size: binary.Size, cleanup: cleanup}, nil
}

func bindRawTransaction(raw []byte, txid string) error {
	if chainhash.DoubleHashH(raw).String() != txid {
		return errors.New("fetched transaction bytes do not hash to the requested txid")
	}
	return nil
}
