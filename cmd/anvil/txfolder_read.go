package main

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/BSVanon/Anvil/internal/txsource"
)

type txFolderInput struct {
	path string
	file *os.File
}

var afterTxFolderInputStats = func() error { return nil }

// readTxFolderInputs checks every input and the complete batch before it
// reads a body. Each body is still read through a cap in case it grows.
func readTxFolderInputs(paths []string, maxBytes int64) ([]txsource.PutItem, []txsource.PutResult, error) {
	if len(paths) > txsource.BatchMaxItems {
		return nil, nil, txsource.ErrBatchTooLarge
	}
	inputs := make([]txFolderInput, 0, len(paths))
	defer func() {
		for _, input := range inputs {
			_ = input.file.Close()
		}
	}()
	var total int64
	for _, path := range paths {
		file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, nil, fmt.Errorf("open %q: %w", path, err)
		}
		inputs = append(inputs, txFolderInput{path: path, file: file})
		info, err := file.Stat()
		if err != nil {
			return nil, nil, fmt.Errorf("stat open input %q: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("read %q: not a regular file", path)
		}
		if info.Size() > maxBytes {
			return nil, []txsource.PutResult{{Status: txsource.StatusTooLarge}}, nil
		}
		if info.Size() > txsource.BatchMaxBytes-total {
			return nil, nil, txsource.ErrBatchTooLarge
		}
		total += info.Size()
	}
	if err := afterTxFolderInputStats(); err != nil {
		return nil, nil, err
	}

	items := make([]txsource.PutItem, 0, len(inputs))
	var readTotal int64
	for _, input := range inputs {
		limit := maxBytes
		if remaining := int64(txsource.BatchMaxBytes) - readTotal; remaining < limit {
			limit = remaining
		}
		raw, err := readTxFolderInputFile(input, limit)
		if err != nil {
			return nil, nil, err
		}
		if int64(len(raw)) > maxBytes {
			return nil, []txsource.PutResult{{Status: txsource.StatusTooLarge}}, nil
		}
		if int64(len(raw)) > int64(txsource.BatchMaxBytes)-readTotal {
			return nil, nil, txsource.ErrBatchTooLarge
		}
		readTotal += int64(len(raw))
		items = append(items, txsource.PutItem{TxID: txsource.TxID(raw), Raw: raw})
	}
	return items, nil, nil
}

func readTxFolderInputFile(input txFolderInput, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(input.file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", input.path, err)
	}
	return raw, nil
}
