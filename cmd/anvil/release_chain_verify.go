package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txsource"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type chainVerifyDeps struct {
	fetcher releasechain.Fetcher
	verify  releaseVerifier
}

func productionChainVerifyDeps() (chainVerifyDeps, error) {
	fetcher, err := txsource.NewProviders(txsource.DefaultOrder, txsource.URLOverrides{}, slog.Default())
	if err != nil {
		return chainVerifyDeps{}, err
	}
	return chainVerifyDeps{fetcher: fetcher, verify: anvilrelease.Verify}, nil
}

func releaseVerifyChain(args []string, out io.Writer) error {
	txid, outDir, err := parseVerifyChainArgs(args)
	if err != nil {
		return err
	}
	if !txsource.ValidTxid(txid) {
		return errors.New("manifest txid must be 64 lowercase hex characters")
	}
	if err := configureNetworkForCLI(""); err != nil {
		return fmt.Errorf("net settings: %w", err)
	}
	deps, err := productionChainVerifyDeps()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), binaryRequestLimit)
	defer cancel()
	return runVerifyChain(ctx, txid, outDir, out, deps)
}

func parseVerifyChainArgs(args []string) (txid, outDir string, err error) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--out":
			if outDir != "" || i+1 >= len(args) {
				return "", "", errors.New("usage: anvil release verify-chain <manifest-txid> [--out DIR]")
			}
			i++
			outDir = args[i]
		default:
			if txid != "" {
				return "", "", errors.New("usage: anvil release verify-chain <manifest-txid> [--out DIR]")
			}
			txid = args[i]
		}
	}
	if txid == "" {
		return "", "", errors.New("usage: anvil release verify-chain <manifest-txid> [--out DIR]")
	}
	return txid, outDir, nil
}

func fetchVerifiedManifest(ctx context.Context, txid string, deps chainVerifyDeps) (*releasechain.Manifest, *ec.PublicKey, error) {
	if deps.fetcher == nil || deps.verify == nil {
		return nil, nil, errors.New("chain verification dependencies are incomplete")
	}
	manifest, err := releasechain.FetchManifest(ctx, deps.fetcher, txid)
	if err != nil {
		return nil, nil, err
	}
	sig, err := anvilrelease.ParseSigFile(manifest.Signature)
	if err != nil {
		return nil, nil, err
	}
	signer, err := deps.verify(manifest.Tag, manifest.Checksums, sig)
	if err != nil {
		return nil, signer, signatureFailure(manifest.Tag, signer, err)
	}
	for _, binary := range manifest.Binaries {
		checksum, checksumErr := checksumForBinary(manifest.Checksums, binary.Name)
		if checksumErr != nil {
			return nil, signer, checksumErr
		}
		if checksum != binary.SHA256 {
			return nil, signer, fmt.Errorf("manifest checksum differs for %s", binary.Name)
		}
	}
	return manifest, signer, nil
}

func runVerifyChain(ctx context.Context, txid, outDir string, out io.Writer, deps chainVerifyDeps) error {
	manifest, signer, err := fetchVerifiedManifest(ctx, txid, deps)
	if err != nil {
		return err
	}
	verified := make([]*releasechain.VerifiedBinary, 0, len(manifest.Binaries))
	defer func() {
		for _, binary := range verified {
			binary.Cleanup()
		}
	}()
	for _, binary := range manifest.Binaries {
		item, verifyErr := releasechain.VerifyBinaryParts(ctx, deps.fetcher, binary, "")
		if verifyErr != nil {
			return fmt.Errorf("verify %s: %w", binary.Name, verifyErr)
		}
		verified = append(verified, item)
	}
	if outDir != "" {
		if err := os.MkdirAll(outDir, 0755); err != nil {
			return err
		}
		for _, binary := range verified {
			if filepath.Base(binary.Name) != binary.Name {
				return fmt.Errorf("unsafe binary name %q", binary.Name)
			}
			if err := copyVerifiedBinary(binary.Path, filepath.Join(outDir, binary.Name)); err != nil {
				return err
			}
		}
	}
	fmt.Fprintf(out, "tag: %s\nsigner: %s\n", manifest.Tag, publicKeyHex(signer))
	for _, binary := range verified {
		fmt.Fprintf(out, "%s  %d bytes  %s\n", binary.Name, binary.Size, binary.SHA256)
	}
	return nil
}

func copyVerifiedBinary(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".anvil-chain-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		return err
	}
	if err := tmp.Chmod(0755); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destination); err != nil {
		return err
	}
	keep = true
	return nil
}
