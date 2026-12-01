package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

func TestIdentityEnvStrictSyntaxAndAllowlist(t *testing.T) {
	wif, _ := testIdentityKey(t)
	valid := "ANVIL_IDENTITY_WIF=" + wif + "\n"
	tests := map[string][]byte{
		"LD_PRELOAD":     []byte(valid + "LD_PRELOAD=x\n"),
		"LD_AUDIT":       []byte(valid + "LD_AUDIT=x\n"),
		"PATH":           []byte(valid + "PATH=/tmp\n"),
		"duplicate WIF":  []byte(valid + valid),
		"quotes":         []byte("ANVIL_IDENTITY_WIF=\"hidden\"\n"),
		"export":         []byte("export ANVIL_IDENTITY_WIF=hidden\n"),
		"CR":             []byte(valid + "GOMEMLIMIT=1GiB\r\n"),
		"NUL":            append([]byte(valid+"GOMEMLIMIT=1"), 0, '\n'),
		"long":           []byte(valid + "GOMEMLIMIT=" + strings.Repeat("1", 4097) + "\n"),
		"bad GOMEMLIMIT": []byte(valid + "GOMEMLIMIT=lots\n"),
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			values, _, err := parseIdentityEnv(data, false)
			values.wipe()
			if err == nil {
				t.Fatal("malformed or non-allowlisted env was accepted")
			}
			if strings.Contains(err.Error(), "hidden") || strings.Contains(err.Error(), "/tmp") {
				t.Fatalf("error echoed value: %v", err)
			}
		})
	}
}

func TestIdentityExportRebuildsEnvAndWarnsForOmittedName(t *testing.T) {
	installIdentityTestSeams(t)
	root := t.TempDir()
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, root, "a", "standard", wif, false)
	envPath := filepath.Join(root, "node-a.env")
	if err := os.WriteFile(envPath, []byte("# old\nANVIL_IDENTITY_WIF="+wif+"\nEXTRA_SETTING=secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	identityConfigRoot = root
	bundle := filepath.Join(t.TempDir(), "out.identity")
	result, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.OmittedEnv) != 1 || result.OmittedEnv[0] != "EXTRA_SETTING" {
		t.Fatalf("omitted = %v", result.OmittedEnv)
	}
	var cliOutput bytes.Buffer
	if err := runIdentityCommand([]string{"export", "--out", filepath.Join(t.TempDir(), "cli.identity"), "--node", "a", "--passphrase-stdin"}, strings.NewReader(testIdentityPassphrase+"\n"), &cliOutput, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cliOutput.String(), "EXTRA_SETTING") || strings.Contains(cliOutput.String(), "secret-value") {
		t.Fatalf("unsafe omission warning: %s", cliOutput.String())
	}
	raw, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := openIdentityPayload(raw, []byte(testIdentityPassphrase))
	wipeBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer wipeIdentityPayload(payload)
	env := findIdentityFile(payload.Files, canonicalIdentityEnvPath("a")).Contents
	if !bytes.HasPrefix(env, []byte(identityEnvHeader)) || bytes.Contains(env, []byte("EXTRA_SETTING")) || bytes.Contains(env, []byte("secret-value")) {
		t.Fatalf("env was not rebuilt safely: %q", env)
	}
	if err := os.WriteFile(envPath, []byte("ANVIL_IDENTITY_WIF=\"hidden\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := exportIdentity(identityExportOptions{Out: filepath.Join(t.TempDir(), "malformed.identity"), Node: "a"}, []byte(testIdentityPassphrase)); err == nil || !strings.Contains(err.Error(), "old server") || strings.Contains(err.Error(), "hidden") {
		t.Fatalf("malformed export error = %v", err)
	}
}

func TestIdentityImportRejectsInjectedEnvBeforeBackup(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	baseBundle := filepath.Join(base, "base.identity")
	exportIdentityTestBundle(t, filepath.Join(base, "source"), baseBundle, "a")
	target := filepath.Join(base, "target")
	wif, _ := testIdentityKey(t)
	want := writeIdentityLayout(t, target, "a", "gateway", wif, true)
	identityConfigRoot = target
	mutations := map[string]func([]byte, []byte) []byte{
		"LD_PRELOAD": func(env, _ []byte) []byte { return append(env, []byte("LD_PRELOAD=x\n")...) },
		"LD_AUDIT":   func(env, _ []byte) []byte { return append(env, []byte("LD_AUDIT=x\n")...) },
		"PATH":       func(env, _ []byte) []byte { return append(env, []byte("PATH=/tmp\n")...) },
		"duplicate WIF": func(env, key []byte) []byte {
			return append(env, append([]byte("ANVIL_IDENTITY_WIF="), append(key, '\n')...)...)
		},
		"quotes": func(_, _ []byte) []byte { return []byte("ANVIL_IDENTITY_WIF=\"hidden\"\n") },
		"export": func(_, _ []byte) []byte { return []byte("export ANVIL_IDENTITY_WIF=hidden\n") },
		"CR":     func(env, _ []byte) []byte { return append(env, []byte("GOMEMLIMIT=1GiB\r\n")...) },
		"NUL":    func(env, _ []byte) []byte { return append(env, []byte("GOMEMLIMIT=1\x00\n")...) },
		"long": func(env, _ []byte) []byte {
			return append(env, []byte("GOMEMLIMIT="+strings.Repeat("1", 4097)+"\n")...)
		},
		"bad GOMEMLIMIT": func(env, _ []byte) []byte { return append(env, []byte("GOMEMLIMIT=lots\n")...) },
	}
	for name, mutate := range mutations {
		path := filepath.Join(base, strings.ReplaceAll(name, " ", "-")+".identity")
		raw, _ := os.ReadFile(baseBundle)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		rewriteIdentityBundle(t, path, func(p *identityPayload) {
			for i := range p.Files {
				if strings.HasSuffix(p.Files[i].Path, ".env") {
					p.Files[i].Contents = mutate(p.Files[i].Contents, p.IdentityWIF)
				}
			}
		})
		if _, err := importIdentity(identityImportOptions{Bundle: path, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard); err == nil {
			t.Fatalf("%s env accepted", name)
		}
		assertIdentityFilesEqual(t, target, want)
		if backups, _ := filepath.Glob(filepath.Join(target, "*.replaced-*")); len(backups) != 0 {
			t.Fatalf("%s validation created backups: %v", name, backups)
		}
	}
}

func TestIdentitySitesModeAndContentValidation(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	standardRoot := filepath.Join(base, "standard-source")
	standardWIF, _ := testIdentityKey(t)
	writeIdentityLayout(t, standardRoot, "a", "standard", standardWIF, true)
	identityConfigRoot = standardRoot
	standardBundle := filepath.Join(base, "standard-export.identity")
	if _, err := exportIdentity(identityExportOptions{Out: standardBundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	standardRaw, _ := os.ReadFile(standardBundle)
	standardPayload, err := openIdentityPayload(standardRaw, []byte(testIdentityPassphrase))
	wipeBytes(standardRaw)
	if err != nil {
		t.Fatal(err)
	}
	if findIdentityFile(standardPayload.Files, filepath.Join(identityCanonicalRoot, "gateway-sites.conf")).Path != "" {
		t.Fatal("standard export included shared sites file")
	}
	wipeIdentityPayload(standardPayload)
	invalidExportRoot := filepath.Join(base, "invalid-export")
	invalidWIF, _ := testIdentityKey(t)
	writeIdentityLayout(t, invalidExportRoot, "a", "gateway", invalidWIF, true)
	if err := os.WriteFile(filepath.Join(invalidExportRoot, "gateway-sites.conf"), []byte("invalid site line\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	identityConfigRoot = invalidExportRoot
	if _, err := exportIdentity(identityExportOptions{Out: filepath.Join(base, "invalid-sites.identity"), Node: "a"}, []byte(testIdentityPassphrase)); err == nil {
		t.Fatal("export accepted invalid sites file")
	}
	baseBundle := filepath.Join(base, "base.identity")
	exportIdentityTestBundle(t, filepath.Join(base, "source"), baseBundle, "a")
	tests := map[string]func(*identityPayload){
		"standard": func(p *identityPayload) {
			p.Mode = "standard"
			for i := range p.Files {
				if strings.HasSuffix(p.Files[i].Path, ".toml") {
					p.Files[i].Contents = bytes.Replace(p.Files[i].Contents, []byte(`mode = "gateway"`), []byte(`mode = "standard"`), 1)
				}
			}
		},
		"binary": func(p *identityPayload) {
			for i := range p.Files {
				if filepath.Base(p.Files[i].Path) == "gateway-sites.conf" {
					p.Files[i].Contents = []byte{'d', 'o', 'm', 'a', 'i', 'n', ' ', 0xff, '\n'}
				}
			}
		},
		"invalid line": func(p *identityPayload) {
			for i := range p.Files {
				if filepath.Base(p.Files[i].Path) == "gateway-sites.conf" {
					p.Files[i].Contents = []byte("run arbitrary\n")
				}
			}
		},
	}
	target := filepath.Join(base, "target")
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, target, "a", "gateway", wif, true)
	identityConfigRoot = target
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(base, name+".identity")
			raw, _ := os.ReadFile(baseBundle)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			rewriteIdentityBundle(t, path, mutate)
			if _, err := importIdentity(identityImportOptions{Bundle: path, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard); err == nil {
				t.Fatal("invalid sites payload accepted")
			} else if name == "standard" && !strings.Contains(err.Error(), "standard-mode") {
				t.Fatalf("standard sites error = %v", err)
			}
		})
	}
}

func TestValidateIdentitySitesAcceptsPinnedEntries(t *testing.T) {
	origin := strings.Repeat("a", 64) + "_0"
	owner := "02" + strings.Repeat("1", 64)
	for _, body := range []string{
		"domain site.example pin-seq 0\n",
		"origin " + origin + " pin-outpoint " + origin + "\n",
		"domain registered.example # registered-by " + owner + "\n",
	} {
		if err := validateIdentitySites([]byte(body)); err != nil {
			t.Fatalf("valid entry %q: %v", body, err)
		}
	}
	for _, body := range []string{
		"domain site.example pin-seq -1\n",
		"domain site.example pin-outpoint nope\n",
		"domain site.example pin-seq 0 trailing\n",
	} {
		if err := validateIdentitySites([]byte(body)); err == nil {
			t.Fatalf("invalid entry accepted: %q", body)
		}
	}
}

func TestIdentityImportUsesPolicyModes(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source := filepath.Join(base, "source")
	target := filepath.Join(base, "target")
	bundle := filepath.Join(base, "mode.identity")
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, source, "a", "gateway", wif, true)
	if err := os.Chmod(filepath.Join(source, "node-a.env"), 0o644); err != nil {
		t.Fatal(err)
	}
	identityConfigRoot = source
	if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	rewriteIdentityBundle(t, bundle, func(p *identityPayload) {
		for i := range p.Files {
			if strings.HasSuffix(p.Files[i].Path, ".toml") {
				p.Files[i].Mode = 0o000
			}
		}
	})
	old, _ := testIdentityKey(t)
	writeIdentityLayout(t, target, "a", "gateway", old, true)
	identityConfigRoot = target
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"node-a.env": 0o600, "node-a.toml": 0o644, "gateway-sites.conf": 0o640} {
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s mode = %v err=%v, want %v", name, info, err, want)
		}
	}
}

func TestIdentityConfigValidationAndSummaryHideValues(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source := filepath.Join(base, "source")
	target := filepath.Join(base, "target")
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, source, "a", "standard", wif, false)
	identityConfigRoot = source
	configPath := filepath.Join(source, "node-a.toml")
	invalid := []byte("[node]\nmode=\"standard\"\n[api]\nrate_limit=\"secret-rate\"\n")
	if err := os.WriteFile(configPath, invalid, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := exportIdentity(identityExportOptions{Out: filepath.Join(base, "bad.identity"), Node: "a"}, []byte(testIdentityPassphrase)); err == nil || strings.Contains(err.Error(), "secret-rate") {
		t.Fatalf("invalid export error = %v", err)
	}
	if err := os.WriteFile(configPath, []byte("[node]\nmode=\"standard\"\n[identity]\nwif=\"never-echo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := exportIdentity(identityExportOptions{Out: filepath.Join(base, "wif.identity"), Node: "a"}, []byte(testIdentityPassphrase)); err == nil || !strings.Contains(err.Error(), "remove it") || strings.Contains(err.Error(), "never-echo") {
		t.Fatalf("identity.wif export error = %v", err)
	}
	if err := os.WriteFile(configPath, []byte("[node]\nname=\"secret-source-name\"\nmode=\"standard\"\n[api]\nrate_limit=42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(base, "valid.identity")
	if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	old, _ := testIdentityKey(t)
	writeIdentityLayout(t, target, "a", "standard", old, false)
	identityConfigRoot = target
	for name, contents := range map[string][]byte{
		"invalid":      []byte("[node]\nmode=\"standard\"\n[api]\nrate_limit=\"import-secret\"\n"),
		"identity-wif": []byte("[node]\nmode=\"standard\"\n[identity]\nwif=\"import-wif-secret\"\n"),
	} {
		path := filepath.Join(base, name+".identity")
		raw, _ := os.ReadFile(bundle)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		rewriteIdentityBundle(t, path, func(p *identityPayload) {
			for i := range p.Files {
				if strings.HasSuffix(p.Files[i].Path, ".toml") {
					p.Files[i].Contents = contents
				}
			}
		})
		if _, err := importIdentity(identityImportOptions{Bundle: path, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard); err == nil || strings.Contains(err.Error(), "import-secret") || strings.Contains(err.Error(), "import-wif-secret") {
			t.Fatalf("%s import error = %v", name, err)
		}
		if backups, _ := filepath.Glob(filepath.Join(target, "*.replaced-*")); len(backups) != 0 {
			t.Fatalf("%s validation wrote backups", name)
		}
	}
	var output bytes.Buffer
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, &output); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	if !strings.Contains(text, "node.name") || !strings.Contains(text, "api.rate_limit") || strings.Contains(text, "secret-source-name") || strings.Contains(text, "rate_limit=42") {
		t.Fatalf("unsafe settings summary: %s", text)
	}
}

func TestIdentityBundleRefusesSymlinkWithoutOpening(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	real := filepath.Join(base, "real.identity")
	exportIdentityTestBundle(t, filepath.Join(base, "source"), real, "a")
	link := filepath.Join(base, "link.identity")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := importIdentity(identityImportOptions{Bundle: link, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard); err == nil {
		t.Fatal("symlinked bundle accepted")
	}
}

func TestIdentityPayloadRejectsUnknownAndTrailingJSON(t *testing.T) {
	wif, pub := testIdentityKey(t)
	payload := validIdentityTestPayload(wif, pub, "standard")
	plain, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	unknown := bytes.Replace(plain, []byte(`{"version":`), []byte(`{"unknown":true,"version":`), 1)
	for name, body := range map[string][]byte{"unknown": unknown, "trailing": append(append([]byte(nil), plain...), []byte(` {}`)...)} {
		raw := sealIdentityPlain(t, body)
		if opened, err := openIdentityPayload(raw, []byte(testIdentityPassphrase)); err == nil {
			wipeIdentityPayload(opened)
			t.Fatalf("%s JSON accepted", name)
		}
		wipeBytes(raw)
	}
}

func sealIdentityPlain(t *testing.T, plain []byte) []byte {
	t.Helper()
	h, err := newIdentityHeader()
	if err != nil {
		t.Fatal(err)
	}
	header := h.marshal()
	key := argon2.IDKey([]byte(testIdentityPassphrase), h.Salt[:], h.Time, h.MemoryKiB, h.Threads, uint32(h.KeySize))
	defer wipeBytes(key)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		t.Fatal(err)
	}
	return append(header, aead.Seal(nil, h.Nonce[:], plain, header)...)
}
