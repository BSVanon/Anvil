package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type releaseTarget struct {
	tag             string
	binaryName      string
	binaryURL       string
	checksumsURL    string
	signatureURL    string
	manifestTxid    string
	chainVerifyDeps chainVerifyDeps
}

type verifiedRelease struct {
	tempPath          string
	size              int64
	sha256            string
	signer            *ec.PublicKey
	unsignedReason    error
	signatureWasValid bool
}

type releaseVerifier func(tag string, checksums, sig []byte) (*ec.PublicKey, error)

type upgradeArtifactDeps struct {
	client             *http.Client
	metadataClient     *http.Client
	binaryClient       *http.Client
	verify             releaseVerifier
	metadataTimeout    time.Duration
	binaryTimeout      time.Duration
	binaryStallTimeout time.Duration
}

func productionUpgradeArtifactDeps() upgradeArtifactDeps {
	return upgradeArtifactDeps{
		metadataClient: newUpgradeMetadataHTTPClient(),
		binaryClient:   newBinaryHTTPClient(),
		verify:         anvilrelease.Verify,
	}
}

func (deps upgradeArtifactDeps) metadataHTTPClient() *http.Client {
	if deps.metadataClient != nil {
		return deps.metadataClient
	}
	return deps.client
}

func (deps upgradeArtifactDeps) binaryHTTPClient() *http.Client {
	if deps.binaryClient != nil {
		return deps.binaryClient
	}
	return deps.client
}

func durationOr(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func resolveReleaseAt(version, binary, apiURL, downloadBase string, client *http.Client) (releaseTarget, error) {
	tag := version
	if version == "latest" {
		metadata, err := fetchLatestReleaseMetadata(client, apiURL)
		if err != nil {
			return releaseTarget{}, err
		}
		tag, err = requireLatestTag(metadata)
		if err != nil {
			return releaseTarget{}, err
		}
	} else if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if err := anvilrelease.ValidTag(tag); err != nil {
		return releaseTarget{}, err
	}
	return releaseTargetForTag(tag, binary, downloadBase), nil
}

// verifyReleaseThen is the mandatory pre-install gate. The callback cannot run
// until the manifest signature and then the binary checksum have succeeded, or
// until the operator has explicitly selected the unsigned override.
func verifyReleaseThen(target releaseTarget, tempDir string, allowUnsigned bool, deps upgradeArtifactDeps, install func(verifiedRelease) error) (verifiedRelease, error) {
	verified, err := downloadAndVerifyRelease(target, tempDir, allowUnsigned, deps)
	if err != nil {
		return verifiedRelease{}, err
	}
	defer func() { _ = os.Remove(verified.tempPath) }()
	if install != nil {
		if err := install(verified); err != nil {
			return verifiedRelease{}, err
		}
	}
	return verified, nil
}

func downloadAndVerifyRelease(target releaseTarget, tempDir string, allowUnsigned bool, deps upgradeArtifactDeps) (verifiedRelease, error) {
	if deps.metadataHTTPClient() == nil || deps.binaryHTTPClient() == nil || deps.verify == nil {
		return verifiedRelease{}, errors.New("upgrade verification dependencies are incomplete")
	}
	tmp, err := os.CreateTemp(tempDir, "anvil-upgrade-*")
	if err != nil {
		return verifiedRelease{}, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	size, err := downloadTo(
		deps.binaryHTTPClient(), target.binaryURL, tmp, binaryMaxBytes,
		durationOr(deps.binaryTimeout, binaryRequestLimit),
		durationOr(deps.binaryStallTimeout, binaryStallLimit),
	)
	if closeErr := tmp.Close(); err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		return verifiedRelease{}, fmt.Errorf("download %s binary failed: %w", target.tag, err)
	}
	if err := os.Chmod(tmpPath, 0755); err != nil {
		return verifiedRelease{}, fmt.Errorf("make downloaded binary executable: %w", err)
	}

	metadataTimeout := durationOr(deps.metadataTimeout, metadataRequestLimit)
	checksums, err := downloadBytes(deps.metadataHTTPClient(), target.checksumsURL, "checksums.txt", checksumsMaxBytes, metadataTimeout)
	if err != nil {
		return verifiedRelease{}, fmt.Errorf("download %s checksums.txt failed: %w", target.tag, err)
	}
	sigFile, sigDownloadErr := downloadBytes(deps.metadataHTTPClient(), target.signatureURL, "checksums.txt.sig", signatureMaxBytes, metadataTimeout)
	var signer *ec.PublicKey
	var signatureErr error
	if sigDownloadErr != nil {
		signatureErr = sigDownloadErr
	} else {
		sig, parseErr := anvilrelease.ParseSigFile(sigFile)
		if parseErr != nil {
			signatureErr = parseErr
		} else {
			signer, signatureErr = deps.verify(target.tag, checksums, sig)
		}
	}
	allowLegacyMissingSignature := allowUnsigned &&
		isHTTPStatus(sigDownloadErr, http.StatusNotFound) &&
		isLegacyUnsignedRelease(target.tag)
	if signatureErr != nil && !allowLegacyMissingSignature {
		return verifiedRelease{}, signatureFailure(target.tag, signer, signatureErr)
	}

	expected, err := checksumForBinary(checksums, target.binaryName)
	if err != nil {
		return verifiedRelease{}, fmt.Errorf("release %s: %w", target.tag, err)
	}
	actual, err := fileSHA256(tmpPath)
	if err != nil {
		return verifiedRelease{}, fmt.Errorf("compute checksum: %w", err)
	}
	if !strings.EqualFold(actual, expected) {
		return verifiedRelease{}, fmt.Errorf("release %s SHA256 mismatch: expected %s, got %s; the binary may have been tampered with", target.tag, expected, actual)
	}
	keep = true
	return verifiedRelease{
		tempPath:          tmpPath,
		size:              size,
		sha256:            actual,
		signer:            signer,
		unsignedReason:    signatureErr,
		signatureWasValid: signatureErr == nil,
	}, nil
}

func inspectReleaseSignature(target releaseTarget, deps upgradeArtifactDeps) (*ec.PublicKey, error) {
	metadataTimeout := durationOr(deps.metadataTimeout, metadataRequestLimit)
	checksums, err := downloadBytes(deps.metadataHTTPClient(), target.checksumsURL, "checksums.txt", checksumsMaxBytes, metadataTimeout)
	if err != nil {
		return nil, fmt.Errorf("download checksums.txt: %w", err)
	}
	sigFile, err := downloadBytes(deps.metadataHTTPClient(), target.signatureURL, "checksums.txt.sig", signatureMaxBytes, metadataTimeout)
	if err != nil {
		return nil, fmt.Errorf("download checksums.txt.sig: %w", err)
	}
	sig, err := anvilrelease.ParseSigFile(sigFile)
	if err != nil {
		return nil, err
	}
	signer, err := deps.verify(target.tag, checksums, sig)
	if err != nil {
		return signer, err
	}
	if _, err := checksumForBinary(checksums, target.binaryName); err != nil {
		return signer, err
	}
	return signer, nil
}

func printReleaseSignatureCheck(target releaseTarget) {
	signer, err := inspectReleaseSignature(target, productionUpgradeArtifactDeps())
	if err != nil {
		fmt.Printf("  signature: NOT trusted for %s (%v)\n", target.tag, releaseVerificationError(signer, err))
		return
	}
	fmt.Printf("  signature: trusted for %s (signer %s)\n", target.tag, publicKeyHex(signer))
}

func checksumForBinary(checksums []byte, binary string) (string, error) {
	for _, line := range strings.Split(string(checksums), "\n") {
		parts := strings.Fields(line)
		if len(parts) != 2 || strings.TrimPrefix(parts[1], "*") != binary {
			continue
		}
		decoded, err := hex.DecodeString(parts[0])
		if err != nil || len(decoded) != sha256.Size {
			return "", fmt.Errorf("invalid checksum for %s in checksums.txt", binary)
		}
		return strings.ToLower(parts[0]), nil
	}
	return "", fmt.Errorf("no checksum found for %s in checksums.txt", binary)
}

const firstSignedReleaseTag = "v3.7.0"

func isLegacyUnsignedRelease(tag string) bool {
	return !versionNewerOrEqual(strings.TrimPrefix(tag, "v"), strings.TrimPrefix(firstSignedReleaseTag, "v"))
}

func quotedUntrustedTag(tag string) string {
	const maxTagBytes = 64
	truncated := tag
	if len(truncated) > maxTagBytes {
		truncated = truncated[:maxTagBytes]
	}
	quoted := fmt.Sprintf("%q", truncated)
	if len(tag) > maxTagBytes {
		quoted += "..."
	}
	return quoted
}

func signatureFailure(tag string, signer *ec.PublicKey, err error) error {
	if signer != nil {
		return fmt.Errorf("release %s signature from signer %s failed: %w", tag, publicKeyHex(signer), err)
	}
	return fmt.Errorf("release %s signature verification failed: %w", tag, err)
}

type upgradeInstallState struct {
	destination     string
	backup          string
	backupAvailable bool
}

type preparedUpgradeBinary struct {
	state       upgradeInstallState
	commit      func() error
	cleanup     func()
	symlinkPath string
}

func prepareUpgradeBinary(source, installDir, symlinkPath string, automatic bool) (preparedUpgradeBinary, error) {
	destination := filepath.Join(installDir, "anvil")
	if err := os.MkdirAll(installDir, 0755); err != nil {
		return preparedUpgradeBinary{}, fmt.Errorf("create install dir: %w", err)
	}
	backup := destination + ".bak"
	backedUp := false
	if _, err := os.Stat(destination); err == nil {
		if err := copyFileE(destination, backup, 0755); err != nil {
			printUpgradeWarning(automatic, "could not backup old binary", err)
		} else {
			backedUp = true
		}
	}
	verified, err := os.Open(source)
	if err != nil {
		return preparedUpgradeBinary{}, fmt.Errorf("open verified binary: %w", err)
	}
	commit, cleanup, err := prepareAtomicReplaceReader(destination, verified, 0755, nil)
	closeErr := verified.Close()
	if err != nil {
		return preparedUpgradeBinary{}, fmt.Errorf("write staging binary failed: %w", err)
	}
	if closeErr != nil {
		cleanup()
		return preparedUpgradeBinary{}, fmt.Errorf("close verified binary: %w", closeErr)
	}
	return preparedUpgradeBinary{
		state:       upgradeInstallState{destination: destination, backup: backup, backupAvailable: backedUp},
		commit:      commit,
		cleanup:     cleanup,
		symlinkPath: symlinkPath,
	}, nil
}

func (prepared preparedUpgradeBinary) finishSymlink(automatic bool) {
	if prepared.symlinkPath != "" {
		if err := atomicReplaceSymlink(prepared.symlinkPath, prepared.state.destination); err != nil {
			printUpgradeWarning(automatic, "symlink create failed", err)
		}
	}
}

func installUpgradeBinary(source, installDir, symlinkPath string) (upgradeInstallState, error) {
	prepared, err := prepareUpgradeBinary(source, installDir, symlinkPath, false)
	if err != nil {
		return upgradeInstallState{}, err
	}
	defer prepared.cleanup()
	if err := prepared.commit(); err != nil {
		return upgradeInstallState{}, err
	}
	prepared.finishSymlink(false)
	return prepared.state, nil
}
