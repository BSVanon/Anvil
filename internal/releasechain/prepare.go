package releasechain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

type PreparedBinary struct {
	ManifestBinary
	CompressedPath string `json:"-"`
}

func PrepareBinary(inputPath, workDir, name, signedSHA string, partSize int) (PreparedBinary, error) {
	if partSize <= 0 || partSize > MaxPartData {
		return PreparedBinary{}, fmt.Errorf("invalid part size %d", partSize)
	}
	input, err := os.Open(inputPath)
	if err != nil {
		return PreparedBinary{}, err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return PreparedBinary{}, err
	}
	if info.Size() < 1 || info.Size() > MaxBinarySize {
		return PreparedBinary{}, fmt.Errorf("binary %s size is outside 1..256 MiB", BoundedQuote(name))
	}
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return PreparedBinary{}, err
	}
	compressedPath := filepath.Join(workDir, name+".zst")
	if _, err := os.Stat(compressedPath); err == nil {
		return inspectPrepared(compressedPath, name, signedSHA, info.Size(), partSize)
	} else if !errors.Is(err, os.ErrNotExist) {
		return PreparedBinary{}, err
	}
	tmp, err := os.CreateTemp(workDir, "."+name+"-*.zst")
	if err != nil {
		return PreparedBinary{}, err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	encoder, err := zstd.NewWriter(tmp, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return PreparedBinary{}, err
	}
	if _, err := io.Copy(encoder, input); err != nil {
		encoder.Close()
		return PreparedBinary{}, err
	}
	if err := encoder.Close(); err != nil {
		return PreparedBinary{}, err
	}
	if err := tmp.Sync(); err != nil {
		return PreparedBinary{}, err
	}
	if err := tmp.Close(); err != nil {
		return PreparedBinary{}, err
	}
	if err := os.Rename(tmpPath, compressedPath); err != nil {
		return PreparedBinary{}, err
	}
	keep = true
	return inspectPrepared(compressedPath, name, signedSHA, info.Size(), partSize)
}

func inspectPrepared(compressedPath, name, signedSHA string, plainSize int64, partSize int) (PreparedBinary, error) {
	compressed, err := os.Open(compressedPath)
	if err != nil {
		return PreparedBinary{}, err
	}
	info, err := compressed.Stat()
	if err != nil {
		_ = compressed.Close()
		return PreparedBinary{}, err
	}
	if info.Size() < 1 || info.Size() > MaxBinarySize {
		_ = compressed.Close()
		return PreparedBinary{}, fmt.Errorf("compressed binary %s size is outside 1..256 MiB", BoundedQuote(name))
	}
	decoder, err := zstd.NewReader(compressed, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(MaxBinarySize+1), zstd.WithDecoderMaxWindow(MaxBinarySize))
	if err != nil {
		_ = compressed.Close()
		return PreparedBinary{}, fmt.Errorf("validate stored compressed binary: %w", err)
	}
	plainHash := sha256.New()
	n, decodeErr := io.Copy(plainHash, io.LimitReader(decoder, plainSize+1))
	decoder.Close()
	closeErr := compressed.Close()
	if decodeErr != nil {
		return PreparedBinary{}, fmt.Errorf("validate stored compressed binary: %w", decodeErr)
	}
	if closeErr != nil {
		return PreparedBinary{}, closeErr
	}
	if n != plainSize || hex.EncodeToString(plainHash.Sum(nil)) != signedSHA {
		return PreparedBinary{}, fmt.Errorf("stored compressed binary %s does not reproduce the signed binary", BoundedQuote(name))
	}
	compressed, err = os.Open(compressedPath)
	if err != nil {
		return PreparedBinary{}, err
	}
	h := sha256.New()
	compressedSize, err := io.Copy(h, compressed)
	_ = compressed.Close()
	if err != nil {
		return PreparedBinary{}, err
	}
	parts := int((compressedSize + int64(partSize) - 1) / int64(partSize))
	if parts < 1 || parts > MaxPartsPerBinary {
		minimum := (compressedSize + MaxPartsPerBinary - 1) / MaxPartsPerBinary
		return PreparedBinary{}, fmt.Errorf("part size %d gives binary %s %d parts; smallest size that fits is %d", partSize, BoundedQuote(name), parts, minimum)
	}
	return PreparedBinary{ManifestBinary: ManifestBinary{
		Name: name, Size: plainSize, SHA256: signedSHA, Compression: "zstd",
		CompressedSize: compressedSize, CompressedSHA256: hex.EncodeToString(h.Sum(nil)), Parts: make([]string, parts),
	}, CompressedPath: compressedPath}, nil
}
