package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type publishOptions struct {
	tag, dir, keyPath, fundingTxid, changeAddress, discoveryAddress, work, configPath string
	rate                                                                              uint64
	partSize                                                                          int
	partSizeSet                                                                       bool
}
type publishDeps struct {
	input        io.Reader
	verify       releaseVerifier
	policyClient *http.Client
	partSize     int
	fetcher      releasechain.Fetcher
	submit       submitRelease
	trustedKeys  func() ([]*ec.PublicKey, error)
	journalStore *journalStorage
}

const defaultPublishPartSize = releasechain.MaxPartData

func releasePublish(args []string, out io.Writer) error {
	opts, err := parsePublishOptions(args)
	if err != nil {
		return err
	}
	if err := configureNetworkForCLI(opts.configPath); err != nil {
		return fmt.Errorf("net settings: %w", err)
	}
	return runReleasePublish(context.Background(), opts, out, publishDeps{input: os.Stdin, verify: anvilrelease.Verify, policyClient: trustedHTTP(0)})
}

func parsePublishOptions(args []string) (publishOptions, error) {
	fs := flag.NewFlagSet("release publish", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts publishOptions
	fs.StringVar(&opts.tag, "tag", "", "release tag")
	fs.StringVar(&opts.dir, "dir", "dist", "signed release directory")
	fs.StringVar(&opts.keyPath, "funding-key", "", "funding WIF file")
	fs.StringVar(&opts.fundingTxid, "funding-tx", "", "funding transaction id")
	fs.Uint64Var(&opts.rate, "sat-per-kb", 0, "fee rate")
	fs.StringVar(&opts.changeAddress, "change-address", "", "change P2PKH address")
	fs.StringVar(&opts.discoveryAddress, "discovery-address", config.DefaultReleaseDiscoveryAddress, "release discovery P2PKH address")
	fs.StringVar(&opts.work, "work", "", "work directory")
	fs.StringVar(&opts.configPath, "config", "", "node TOML")
	fs.IntVar(&opts.partSize, "part-size", defaultPublishPartSize, "compressed bytes per part")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || opts.tag == "" || opts.keyPath == "" {
		return publishOptions{}, errors.New("usage: anvil release publish --tag vX.Y.Z --funding-key FILE [--dir DIR] [--funding-tx TXID] [--sat-per-kb N] [--part-size N] [--change-address ADDRESS] [--discovery-address ADDRESS] [--work DIR] [--config FILE]")
	}
	if err := validReleaseCLITag(opts.tag); err != nil {
		return publishOptions{}, err
	}
	if opts.rate == 0 && flagWasSet(fs, "sat-per-kb") {
		return publishOptions{}, errors.New("--sat-per-kb must be greater than zero")
	}
	opts.partSizeSet = flagWasSet(fs, "part-size")
	if opts.partSize < 1000 || opts.partSize > releasechain.MaxPartData {
		return publishOptions{}, fmt.Errorf("--part-size must be between 1000 and %d", releasechain.MaxPartData)
	}
	if opts.work == "" {
		opts.work = filepath.Join(opts.dir, "onchain-"+opts.tag)
	}
	return opts, nil
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func runReleasePublish(ctx context.Context, opts publishOptions, out io.Writer, deps publishDeps) error {
	if looksLikeWIF(opts.keyPath) {
		return errors.New("--funding-key takes the path of a key file, not the key itself")
	}
	key, err := readReleasePrivateKey(opts.keyPath)
	if err != nil {
		return err
	}
	trustedKeys := deps.trustedKeys
	if trustedKeys == nil {
		trustedKeys = anvilrelease.TrustedKeys
	}
	trusted, err := trustedKeys()
	if err != nil {
		return err
	}
	for _, releaseKey := range trusted {
		if bytes.Equal(releaseKey.Compressed(), key.PubKey().Compressed()) {
			return errors.New("this is a release signing key; fund publishing from a separate key")
		}
	}
	address, lock, err := releasechain.FundingAddress(key)
	if err != nil {
		return err
	}
	if opts.changeAddress == "" {
		opts.changeAddress = address.AddressString
	}
	partSize := opts.partSize
	if partSize == 0 {
		partSize = defaultPublishPartSize
	}
	if deps.partSize > 0 && !opts.partSizeSet {
		partSize = deps.partSize
	}
	if deps.partSize == 0 && (partSize < 1000 || partSize > releasechain.MaxPartData) {
		return fmt.Errorf("--part-size must be between 1000 and %d", releasechain.MaxPartData)
	}
	deps.partSize = partSize
	macKey := deriveJournalMACKey(key)
	defer wipeJournalBytes(macKey)
	store := deps.journalStore
	if store == nil {
		store = newJournalStorage()
	}
	if err := ensurePrivatePublishDirectory(opts.work, store.syncParent); err != nil {
		return err
	}
	journalPath := filepath.Join(opts.work, "publish-journal.json")
	sidecarDir := filepath.Join(opts.work, publishSidecarDirectory)
	journalInfo, journalStatErr := os.Lstat(journalPath)
	if journalStatErr == nil {
		if journalInfo.Mode()&os.ModeSymlink != 0 || !journalInfo.Mode().IsRegular() {
			return fmt.Errorf("publish journal %s is not a regular file", journalPath)
		}
		journal, loadErr := loadJournal(journalPath, macKey)
		if loadErr != nil {
			return loadErr
		}
		if opts.fundingTxid == "" {
			return errors.New("existing publish journal requires the original --funding-tx")
		}
		if journal.Tag != opts.tag || journal.FundingTxid != opts.fundingTxid || journal.FundingAddress != address.AddressString || journal.ChangeAddress != opts.changeAddress || journal.DiscoveryAddress != opts.discoveryAddress || journal.ReleaseDir != opts.dir || journal.ConfigPath != opts.configPath || (opts.rate != 0 && opts.rate != journal.Rate) || (opts.partSizeSet && partSize != journal.PartSize) {
			return errors.New("publish flags conflict with the existing journal")
		}
		if err := ensurePrivatePublishDirectory(sidecarDir, store.syncParent); err != nil {
			return err
		}
		verify := deps.verify
		if verify == nil {
			verify = anvilrelease.Verify
		}
		if err := releasechain.ValidatePublishJournal(journalGraph(journal, sidecarDir, lock, verify)); err != nil {
			return fmt.Errorf("validate publish journal: %w", err)
		}
		return confirmAndBroadcast(ctx, journalPath, sidecarDir, journal, macKey, store, out, deps, opts.configPath)
	} else if !errors.Is(journalStatErr, os.ErrNotExist) {
		return journalStatErr
	}

	checksums, sigFile, prepared, manifest, err := prepareSignedRelease(opts, deps)
	_ = checksums
	_ = sigFile
	if err != nil {
		return err
	}
	endpoints, err := publishBroadcasters(opts.configPath)
	if err != nil {
		return err
	}
	rate, source := choosePublishRate(ctx, opts.rate, endpoints, deps.policyClient)
	plan, err := releasechain.PlanPrepared(manifest, prepared, partSize, lock, opts.discoveryAddress, rate)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "fee rate: %d sat/kB (%s)\npart size: %d bytes\ntransactions: %d\nmaximum signed bytes: %d\nfan-out fee: %d sat\npart fees: %d sat\nmanifest fee: %d sat\ndiscovery marker: %d sat\nexact funding needed: %d sat\nfunding address: %s\ndiscovery address: %s\n", rate, source, partSize, plan.TransactionCount, plan.TotalBytes, plan.FanoutFee, sumU64(plan.PartFees), plan.ManifestFee, plan.DiscoverySatoshis, plan.Required, address.AddressString, opts.discoveryAddress)
	if opts.fundingTxid == "" {
		fmt.Fprintf(out, "next: anvil release publish --tag %s --dir %s --funding-key %s --funding-tx <txid> --part-size %d --discovery-address %s --work %s\n", opts.tag, opts.dir, opts.keyPath, partSize, opts.discoveryAddress, opts.work)
		return nil
	}
	if !txsource.ValidTxid(opts.fundingTxid) {
		return errors.New("--funding-tx must be 64 lowercase hex characters")
	}
	if deps.fetcher == nil {
		deps.fetcher, err = txsource.NewProviders(txsource.DefaultOrder, txsource.URLOverrides{}, nil)
		if err != nil {
			return err
		}
	}
	raw, _, err := deps.fetcher.FetchRawTx(ctx, opts.fundingTxid)
	if err != nil {
		return fmt.Errorf("fetch funding transaction: %w", err)
	}
	fundingTx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return fmt.Errorf("parse funding transaction: %w", err)
	}
	if fundingTx.TxID().String() != opts.fundingTxid {
		return errors.New("fetched funding transaction bytes do not hash to --funding-tx")
	}
	built, err := releasechain.BuildRelease(fundingTx, key, opts.changeAddress, opts.discoveryAddress, rate, manifest, prepared, partSize)
	if err != nil {
		return err
	}
	journal, err := journalFromBuild(opts.tag, rate, partSize, opts.fundingTxid, address.AddressString, opts.changeAddress, opts.discoveryAddress, opts.dir, opts.configPath, built)
	if err != nil {
		return err
	}
	if err := ensurePrivatePublishDirectory(sidecarDir, store.syncParent); err != nil {
		return err
	}
	if err := store.writeSidecars(sidecarDir, built); err != nil {
		return err
	}
	verify := deps.verify
	if verify == nil {
		verify = anvilrelease.Verify
	}
	if err := releasechain.ValidatePublishJournal(journalGraph(&journal, sidecarDir, lock, verify)); err != nil {
		return fmt.Errorf("validate built publish journal: %w", err)
	}
	if err := store.writeJournal(journalPath, &journal, macKey); err != nil {
		return err
	}
	fmt.Fprintf(out, "built %d transactions costing %d satoshis\nmanifest txid: %s\n", len(journal.Transactions), built.TotalFee+releasechain.DiscoveryMarkerSatoshis, built.ManifestTxid)
	return confirmAndBroadcast(ctx, journalPath, sidecarDir, &journal, macKey, store, out, deps, opts.configPath)
}

func prepareSignedRelease(opts publishOptions, deps publishDeps) ([]byte, []byte, []releasechain.PreparedBinary, releasechain.Manifest, error) {
	checksums, err := readCapped(filepath.Join(opts.dir, "checksums.txt"), releasechain.MaxChecksumsData)
	if err != nil {
		return nil, nil, nil, releasechain.Manifest{}, err
	}
	sigFile, err := readCapped(filepath.Join(opts.dir, "checksums.txt.sig"), releasechain.MaxSignatureFileData)
	if err != nil {
		return nil, nil, nil, releasechain.Manifest{}, err
	}
	sig, err := anvilrelease.ParseSigFile(sigFile)
	if err != nil {
		return nil, nil, nil, releasechain.Manifest{}, err
	}
	verify := deps.verify
	if verify == nil {
		verify = anvilrelease.Verify
	}
	if _, err := verify(opts.tag, checksums, sig); err != nil {
		return nil, nil, nil, releasechain.Manifest{}, signatureFailure(opts.tag, nil, err)
	}
	entries, err := releasechain.ParseChecksums(checksums)
	if err != nil {
		return nil, nil, nil, releasechain.Manifest{}, err
	}
	partSize := deps.partSize
	if partSize == 0 {
		partSize = releasechain.MaxPartData
	}
	var prepared []releasechain.PreparedBinary
	for _, name := range []string{"anvil-linux-amd64", "anvil-linux-arm64"} {
		want, ok := entries[name]
		if !ok {
			continue
		}
		path := filepath.Join(opts.dir, name)
		got, hashErr := fileSHA256(path)
		if hashErr != nil {
			return nil, nil, nil, releasechain.Manifest{}, hashErr
		}
		if got != want {
			return nil, nil, nil, releasechain.Manifest{}, fmt.Errorf("SHA-256 mismatch for %s", name)
		}
		item, prepErr := releasechain.PrepareBinary(path, opts.work, name, want, partSize)
		if prepErr != nil {
			return nil, nil, nil, releasechain.Manifest{}, prepErr
		}
		prepared = append(prepared, item)
	}
	if len(prepared) == 0 {
		return nil, nil, nil, releasechain.Manifest{}, errors.New("checksums contains no installable linux amd64 or arm64 binary")
	}
	manifest := releasechain.Manifest{Format: releasechain.ManifestFormat, Version: releasechain.ManifestVersion, Tag: opts.tag, Checksums: checksums, Signature: sigFile}
	return checksums, sigFile, prepared, manifest, nil
}

func readCapped(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", filepath.Base(path), limit)
	}
	return raw, nil
}
func sumU64(values []uint64) (n uint64) {
	for _, v := range values {
		n += v
	}
	return
}

func confirmAndBroadcast(ctx context.Context, path, sidecarDir string, journal *publishJournal, macKey []byte, store *journalStorage, out io.Writer, deps publishDeps, configPath string) error {
	fmt.Fprintf(out, "release %s manifest %s has %d pending transactions costing exactly %d satoshis\nType PUBLISH to broadcast: ", journal.Tag, journal.ManifestTxid, pendingCount(journal), journalFee(journal))
	answer := ""
	if deps.input == nil {
		deps.input = os.Stdin
	}
	_, _ = fmt.Fscan(bufio.NewReader(deps.input), &answer)
	if answer != "PUBLISH" {
		fmt.Fprintln(out, "not broadcasting; journal kept at", path)
		return nil
	}
	if deps.submit == nil {
		endpoints, err := publishBroadcasters(configPath)
		if err != nil {
			return err
		}
		client := txrelay.NewARCClientFromBroadcasters(endpoints)
		deps.submit = client.SubmitContext
	}
	deadline, cancel := context.WithTimeout(ctx, binaryRequestLimit)
	defer cancel()
	if err := broadcastJournal(deadline, path, sidecarDir, journal, macKey, store, deps.submit, time.Second); err != nil {
		return err
	}
	fmt.Fprintf(out, "published manifest: %s\nverify: anvil release verify-chain %s\n", journal.ManifestTxid, journal.ManifestTxid)
	return nil
}
func pendingCount(j *publishJournal) (n int) {
	for _, tx := range j.Transactions {
		if tx.State != "accepted" {
			n++
		}
	}
	return
}
func journalFee(j *publishJournal) (n uint64) {
	for _, tx := range j.Transactions {
		if tx.State != "accepted" {
			n += tx.Fee
			if tx.Kind == "manifest" {
				n += releasechain.DiscoveryMarkerSatoshis
			}
		}
	}
	return
}
