package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/storage"
)

// `anvil identity import` refuses a bundle whose storage cap this disk cannot
// hold, before it writes anything.
func TestIdentityImportRefusesBundledCapOverDisk(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
	bundle := filepath.Join(base, "big.identity")
	exportIdentityTestBundle(t, source, bundle, "a")
	rewriteIdentityBundle(t, bundle, func(p *identityPayload) {
		for i := range p.Files {
			if p.Files[i].Path == canonicalIdentityConfigPath(p.Node) {
				p.Files[i].Contents = append(p.Files[i].Contents,
					[]byte("\n[storage]\nenabled = true\nmax_bytes = 562949953421312\n")...) // 512 TiB
			}
		}
	})
	targetWIF, _ := testIdentityKey(t)
	want := writeIdentityLayout(t, target, "a", "gateway", targetWIF, true)
	identityConfigRoot = target
	_, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput())
	if err == nil || !strings.Contains(err.Error(), "more than this disk can hold") {
		t.Fatalf("import = %v, want the cap refused", err)
	}
	assertIdentityFilesEqual(t, target, want)
}

// `anvil deploy --nodes ab` checks the caps together: two that fit this disk
// singly but not as a pair are refused.
func TestDeployBothNodesChecksCapsTogether(t *testing.T) {
	dir := t.TempDir()
	free, err := storage.DiskFree(dir)
	if err != nil {
		t.Skip("free disk space unavailable")
	}
	opts := func(capBytes int64) deployOptions {
		return deployOptions{
			nodes: "ab", mode: "standard", configDir: dir, dataBase: filepath.Join(dir, "data"), installDir: dir,
			nodeName: "node", publicURL: "https://node.invalid",
			setAssignments: []string{"storage.enabled=true", fmt.Sprintf("storage.max_bytes=%d", capBytes)},
		}
	}
	each := free / 10 * 6 // fits alone, not twice
	code, stderr := runDeployStep(t, func() { resolveDeployOptions(opts(each)) })
	if code != 1 || !strings.Contains(stderr, "2 nodes on one disk") {
		t.Fatalf("two 60%% caps: exit %d, stderr %q, want a refusal", code, stderr)
	}
	code, stderr = runDeployStep(t, func() { resolveDeployOptions(opts(free / 10 * 3)) })
	if code != -1 {
		t.Fatalf("two 30%% caps: exit %d, stderr %q, want ok", code, stderr)
	}
}
