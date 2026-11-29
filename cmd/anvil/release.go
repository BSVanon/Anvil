package main

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

var signatureFileWrite = func(f *os.File, contents []byte) (int, error) {
	return f.Write(contents)
}

var signatureFileLink = os.Link

func cmdRelease(args []string) {
	if err := runReleaseCommand(args, os.Stdout); err != nil {
		fatal(err.Error())
	}
}

func runReleaseCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: anvil release <keygen|sign|verify|verify-chain|publish|keys|wallet-key>")
	}
	switch args[0] {
	case "keygen":
		return releaseKeygen(args[1:], out)
	case "sign":
		return releaseSign(args[1:], out)
	case "verify":
		return releaseVerify(args[1:], out)
	case "verify-chain":
		return releaseVerifyChain(args[1:], out)
	case "publish":
		return releasePublish(args[1:], out)
	case "keys":
		return releaseKeys(args[1:], out)
	case "wallet-key":
		return releaseWalletKey(args[1:], out)
	default:
		return fmt.Errorf("unknown release command %q", args[0])
	}
}

func releaseKeygen(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("release keygen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	outPath := fs.String("out", "", "private key output file")
	if err := fs.Parse(args); err != nil {
		return errors.New("usage: anvil release keygen --out FILE")
	}
	if *outPath == "" || fs.NArg() != 0 {
		return errors.New("usage: anvil release keygen --out FILE")
	}

	key, err := ec.NewPrivateKey()
	if err != nil {
		return errors.New("generate release key failed")
	}
	f, err := os.OpenFile(*outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("refusing to overwrite %s", *outPath)
		}
		return fmt.Errorf("create private key file: %w", err)
	}
	written := false
	defer func() {
		_ = f.Close()
		if !written {
			_ = os.Remove(*outPath)
		}
	}()
	if _, err := io.WriteString(f, key.Wif()+"\n"); err != nil {
		return errors.New("write private key file failed")
	}
	if err := f.Close(); err != nil {
		return errors.New("close private key file failed")
	}
	written = true
	fmt.Fprintln(out, publicKeyHex(key.PubKey()))
	fmt.Fprintln(out, "Keep this private key offline and maintain a secure backup.")
	return nil
}

func releaseSign(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("release sign", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	keyPath := fs.String("key", "", "WIF private key file")
	wallet := fs.Bool("wallet", false, "sign with the release wallet")
	walletURL := fs.String("wallet-url", defaultWalletURL, "release wallet URL")
	tag := fs.String("tag", "", "release tag")
	outPath := fs.String("out", "", "signature output file")
	force := fs.Bool("force", false, "overwrite an existing signature")
	if err := fs.Parse(args); err != nil {
		return errors.New("usage: anvil release sign (--key FILE | --wallet [--wallet-url URL]) --tag vX.Y.Z [--out FILE] [--force] checksums.txt")
	}
	walletURLSet := false
	fs.Visit(func(option *flag.Flag) {
		walletURLSet = walletURLSet || option.Name == "wallet-url"
	})
	if (*keyPath == "" && !*wallet) || (*keyPath != "" && *wallet) || (*keyPath != "" && walletURLSet) || *tag == "" || fs.NArg() != 1 {
		return errors.New("usage: anvil release sign (--key FILE | --wallet [--wallet-url URL]) --tag vX.Y.Z [--out FILE] [--force] checksums.txt")
	}
	checksumsPath := fs.Arg(0)
	if *outPath == "" {
		*outPath = checksumsPath + ".sig"
	}
	if err := validReleaseCLITag(*tag); err != nil {
		return err
	}
	if *keyPath != "" && looksLikeWIF(*keyPath) {
		return errors.New("--key takes the path of a key file, not the key itself")
	}
	aliasInputs := []string{checksumsPath}
	if *keyPath != "" {
		aliasInputs = append(aliasInputs, *keyPath)
	}
	if err := refuseSignatureOutputAlias(*outPath, aliasInputs...); err != nil {
		return err
	}
	checksums, err := os.ReadFile(checksumsPath)
	if err != nil {
		return fmt.Errorf("read checksums file: %w", err)
	}
	if *wallet {
		return releaseSignWallet(*walletURL, *tag, checksums, *outPath, *force, out)
	}
	key, err := readReleasePrivateKey(*keyPath)
	if err != nil {
		return err
	}
	sig, err := anvilrelease.Sign(*tag, checksums, key)
	if err != nil {
		return errors.New("sign release failed")
	}
	if err := writeSignatureFile(*outPath, anvilrelease.FormatSigFile(sig), *force); err != nil {
		return err
	}
	fmt.Fprintln(out, publicKeyHex(key.PubKey()))
	return nil
}

func releaseVerify(args []string, out io.Writer) error {
	tag, keyHex, positional, err := parseVerifyArgs(args)
	if err != nil || tag == "" || len(positional) != 2 {
		return errors.New("usage: anvil release verify --tag vX.Y.Z checksums.txt checksums.txt.sig [--key PUBHEX ...]")
	}
	if err := validReleaseCLITag(tag); err != nil {
		return err
	}
	checksums, err := os.ReadFile(positional[0])
	if err != nil {
		return fmt.Errorf("read checksums file: %w", err)
	}
	sigFile, err := os.ReadFile(positional[1])
	if err != nil {
		return fmt.Errorf("read signature file: %w", err)
	}
	sig, err := anvilrelease.ParseSigFile(sigFile)
	if err != nil {
		return err
	}

	var signer *ec.PublicKey
	if len(keyHex) == 0 {
		signer, err = anvilrelease.Verify(tag, checksums, sig)
	} else {
		keys := make([]*ec.PublicKey, 0, len(keyHex))
		for _, encoded := range keyHex {
			key, parseErr := anvilrelease.ParsePublicKey(encoded)
			if parseErr != nil {
				return parseErr
			}
			keys = append(keys, key)
		}
		signer, err = anvilrelease.VerifyWithKeys(tag, checksums, sig, keys)
	}
	if err != nil {
		return releaseVerificationError(signer, err)
	}
	fmt.Fprintln(out, publicKeyHex(signer))
	return nil
}

func releaseKeys(args []string, out io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: anvil release keys")
	}
	keys, err := anvilrelease.TrustedKeys()
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		return anvilrelease.ErrNoTrustedKeys
	}
	for _, key := range keys {
		fmt.Fprintln(out, publicKeyHex(key))
	}
	return nil
}

func readReleasePrivateKey(path string) (*ec.PrivateKey, error) {
	if looksLikeWIF(path) {
		return nil, errors.New("--key takes the path of a key file, not the key itself")
	}
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return nil, fmt.Errorf("read private key file: %w", err)
	}
	key, err := ec.PrivateKeyFromWif(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, errors.New("private key file does not contain a valid WIF")
	}
	return key, nil
}

func validReleaseCLITag(tag string) error {
	if err := anvilrelease.ValidTag(tag); err != nil {
		if !strings.HasPrefix(tag, "v") && anvilrelease.ValidTag("v"+tag) == nil {
			return fmt.Errorf("invalid release tag %q; use v%s", tag, tag)
		}
		return err
	}
	return nil
}

func looksLikeWIF(value string) bool {
	if len(value) < 51 || len(value) > 52 || !strings.ContainsRune("5KL", rune(value[0])) {
		return false
	}
	const base58 = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	for _, char := range value {
		if !strings.ContainsRune(base58, char) {
			return false
		}
	}
	return true
}

func refuseSignatureOutputAlias(outPath string, inputPaths ...string) error {
	outAbs, err := filepath.Abs(filepath.Clean(outPath))
	if err != nil {
		return errors.New("resolve signature output path failed")
	}
	outInfo, outStatErr := os.Stat(outAbs)
	if outStatErr != nil && !errors.Is(outStatErr, os.ErrNotExist) {
		return errors.New("inspect signature output path failed")
	}
	for _, inputPath := range inputPaths {
		inputAbs, err := filepath.Abs(filepath.Clean(inputPath))
		if err != nil {
			return errors.New("resolve signature input path failed")
		}
		if outAbs == inputAbs {
			return errors.New("signature output must not be the private key or checksums file")
		}
		if outStatErr == nil {
			inputInfo, statErr := os.Stat(inputAbs)
			if statErr == nil && os.SameFile(outInfo, inputInfo) {
				return errors.New("signature output must not be the private key or checksums file")
			}
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return errors.New("inspect signature input path failed")
			}
		}
	}
	return nil
}

func writeSignatureFile(path string, contents []byte, force bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".anvil-signature-*")
	if err != nil {
		return fmt.Errorf("create signature file: %w", err)
	}
	tempPath := f.Name()
	defer os.Remove(tempPath)
	if err := f.Chmod(0644); err != nil {
		_ = f.Close()
		return errors.New("write signature file failed")
	}
	if _, err := signatureFileWrite(f, contents); err != nil {
		_ = f.Close()
		return errors.New("write signature file failed")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return errors.New("sync signature file failed")
	}
	if err := f.Close(); err != nil {
		return errors.New("close signature file failed")
	}
	if force {
		if err := os.Rename(tempPath, path); err != nil {
			return fmt.Errorf("install signature file: %w", err)
		}
		return nil
	}
	err = signatureFileLink(tempPath, path)
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("refusing to overwrite %s (use --force)", path)
	}
	// Filesystems without hard links (FAT and exFAT USB sticks): create the
	// target exclusively and write into it. A crash can leave an empty or
	// partial file, which verification rejects as malformed; nothing that is
	// already there is ever replaced.
	target, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("refusing to overwrite %s (use --force)", path)
		}
		return fmt.Errorf("install signature file: %w", err)
	}
	_, werr := signatureFileWrite(target, contents)
	if werr == nil {
		werr = target.Sync()
	}
	if cerr := target.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		if rerr := os.Remove(path); rerr != nil {
			return fmt.Errorf("write signature file failed; remove %s by hand: %w", path, rerr)
		}
		return errors.New("write signature file failed")
	}
	return nil
}

func parseVerifyArgs(args []string) (tag string, keys, positional []string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		value := func(name string) (string, bool) {
			if strings.HasPrefix(arg, name+"=") {
				return strings.TrimPrefix(arg, name+"="), true
			}
			if arg == name && i+1 < len(args) {
				i++
				return args[i], true
			}
			return "", false
		}
		if v, ok := value("--tag"); ok {
			tag = v
		} else if v, ok := value("--key"); ok {
			keys = append(keys, v)
		} else if strings.HasPrefix(arg, "-") {
			return "", nil, nil, fmt.Errorf("unknown option %s", arg)
		} else {
			positional = append(positional, arg)
		}
	}
	return tag, keys, positional, nil
}

func releaseVerificationError(signer *ec.PublicKey, err error) error {
	if signer == nil {
		return err
	}
	return fmt.Errorf("signer %s: %w", publicKeyHex(signer), err)
}

func publicKeyHex(key *ec.PublicKey) string {
	return hex.EncodeToString(key.Compressed())
}
