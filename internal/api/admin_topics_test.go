package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
)

func TestAdminTopicsReadsLiveReindexSuggestions(t *testing.T) {
	registry := health.New()
	boot := operations.State{Loaded: []operations.Entry{{File: "tm_alpha.json", Manager: "tm_alpha", Service: "ls_alpha", Fingerprint: "abc"}}}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		TopicDir: t.TempDir(), TopicBoot: boot, TopicHealth: registry, TopicsEnabled: true,
	}})
	t.Cleanup(srv.Close)
	if got := srv.adminTopics().Active[0].ReindexSuggested; got {
		t.Fatal("boot state unexpectedly suggested reindex")
	}
	registry.SuggestDeclaredReindex("tm_alpha")
	if got := srv.adminTopics().Active[0].ReindexSuggested; !got {
		t.Fatal("live reindex suggestion was not reported")
	}
}

func TestAdminTopicsRestartStateAndIdempotentPut(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "topics")
	empty := operations.State{Loaded: make([]operations.Entry, 0), Refused: make([]operations.Refusal, 0)}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicBoot: empty, TopicsEnabled: true}})
	t.Cleanup(srv.Close)
	declaration := adminNeutralDeclaration()
	first := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", declaration)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"restart_required":true`) {
		t.Fatalf("first PUT = %d %s", first.Code, first.Body.String())
	}
	var firstBody map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &firstBody); err != nil {
		t.Fatal(err)
	}
	second := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", declaration)
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), firstBody["fingerprint"].(string)) {
		t.Fatalf("idempotent PUT = %d %s", second.Code, second.Body.String())
	}
	boot := operations.List(dir, nil)
	restarted := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicBoot: boot, TopicsEnabled: true}})
	t.Cleanup(restarted.Close)
	get := tokenAdminRequest(restarted, http.MethodGet, "/admin/topics", "token", "")
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"active":[`) || !strings.Contains(get.Body.String(), `"refused":[]`) || !strings.Contains(get.Body.String(), `"restart_required":false`) {
		t.Fatalf("unchanged GET = %d %s", get.Code, get.Body.String())
	}
	changed := strings.Replace(declaration, `"documentation":"neutral"`, `"documentation":"edited"`, 1)
	if err := os.WriteFile(filepath.Join(dir, "tm_neutral.json"), []byte(changed), 0o640); err != nil {
		t.Fatal(err)
	}
	get = tokenAdminRequest(restarted, http.MethodGet, "/admin/topics", "token", "")
	if !strings.Contains(get.Body.String(), `"restart_required":true`) {
		t.Fatalf("edited GET = %d %s", get.Code, get.Body.String())
	}
}

func TestAdminTopicsPutDuplicateAndReplacesRefusedFile(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "topics")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicsEnabled: true}})
	defer srv.Close()
	declaration := adminNeutralDeclaration()
	first := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", declaration)
	if first.Code != http.StatusOK {
		t.Fatalf("first PUT = %d %s", first.Code, first.Body.String())
	}
	different := declaration + "\n"
	duplicate := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", different)
	if duplicate.Code != http.StatusBadRequest || !strings.Contains(duplicate.Body.String(), `"code":"duplicate_name"`) || !strings.Contains(duplicate.Body.String(), "remove it first") {
		t.Fatalf("different PUT = %d %s", duplicate.Code, duplicate.Body.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "tm_neutral.json"), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	replaced := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", declaration)
	if replaced.Code != http.StatusOK {
		t.Fatalf("replace refused PUT = %d %s", replaced.Code, replaced.Body.String())
	}
}

func TestAdminTopicsPutAccountsForDuplicateRefusedClaims(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, manager := range []string{"tm_alpha", "tm_beta"} {
		data := adminNamedDeclaration(manager, "ls_shared")
		if err := os.WriteFile(filepath.Join(dir, manager+".json"), []byte(data), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicsEnabled: true}})
	defer srv.Close()
	colliding := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_gamma", "token", adminNamedDeclaration("tm_gamma", "ls_shared"))
	if colliding.Code != http.StatusBadRequest || !strings.Contains(colliding.Body.String(), `"code":"duplicate_name"`) {
		t.Fatalf("colliding PUT = %d %s", colliding.Code, colliding.Body.String())
	}
	replacement := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_alpha", "token", adminNamedDeclaration("tm_alpha", "ls_alpha"))
	if replacement.Code != http.StatusOK {
		t.Fatalf("non-colliding replacement PUT = %d %s", replacement.Code, replacement.Body.String())
	}
}

func TestAdminTopicsPutRejectsDirectoryWideRefusal(t *testing.T) {
	topicPath := filepath.Join(t.TempDir(), "topics")
	if err := os.WriteFile(topicPath, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: topicPath, TopicsEnabled: true}})
	defer srv.Close()
	response := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", adminNeutralDeclaration())
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"unsafe_file"`) ||
		!strings.Contains(response.Body.String(), "declaration directory cannot be read") {
		t.Fatalf("directory-wide refusal PUT = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminTopicsPutReturnsGrammarLocation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicsEnabled: true}})
	defer srv.Close()
	response := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/tm_neutral", "token", adminInvalidNestedCaptureDeclaration())
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid"`) ||
		!strings.Contains(response.Body.String(), `"location":"admission.rules[0].captures[0].type"`) || strings.Contains(response.Body.String(), dir) {
		t.Fatalf("nested capture PUT = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminTopicsPutRejectsSixtyFifthDeclaration(t *testing.T) {
	for _, candidate := range []struct{ manager, service string }{
		{manager: "tm_zzzz", service: "ls_zzzz"},
		{manager: "tm_aaaa", service: "ls_aaaa"},
	} {
		t.Run(candidate.manager, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "topics")
			if err := os.Mkdir(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 64; i++ {
				suffix := string([]byte{byte('a' + i/26), byte('a' + i%26)})
				manager := "tm_middle_" + suffix
				data := adminNamedDeclaration(manager, "ls_middle_"+suffix)
				if err := os.WriteFile(filepath.Join(dir, manager+".json"), []byte(data), 0o640); err != nil {
					t.Fatal(err)
				}
			}
			srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicsEnabled: true}})
			defer srv.Close()
			response := tokenAdminRequest(srv, http.MethodPut, "/admin/topics/"+candidate.manager, "token", adminNamedDeclaration(candidate.manager, candidate.service))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"too_many_files"`) ||
				!strings.Contains(response.Body.String(), "declaration directory contains more than 64 entries") {
				t.Fatalf("65th PUT = %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestAdminTopicsUnchangedRefusalAndDisabledOverlayDoNotRequireRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	boot := operations.List(dir, nil)
	for _, enabled := range []bool{true, false} {
		srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicBoot: boot, TopicsEnabled: enabled}})
		response := tokenAdminRequest(srv, http.MethodGet, "/admin/topics", "token", "")
		srv.Close()
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"refused":[`) || !strings.Contains(response.Body.String(), `"restart_required":false`) {
			t.Fatalf("enabled=%t GET = %d %s", enabled, response.Code, response.Body.String())
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "new.json"), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	disabled := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicBoot: boot, TopicsEnabled: false}})
	defer disabled.Close()
	response := tokenAdminRequest(disabled, http.MethodGet, "/admin/topics", "token", "")
	if !strings.Contains(response.Body.String(), `"restart_required":false`) {
		t.Fatalf("disabled changed disk = %s", response.Body.String())
	}
}

func TestAdminTopicsShowsBootOnlyLookupRefusal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tm_neutral.json"), []byte(adminNeutralDeclaration()), 0o640); err != nil {
		t.Fatal(err)
	}
	disk := operations.List(dir, nil)
	boot := operations.State{Loaded: make([]operations.Entry, 0), Refused: []operations.Refusal{{File: "tm_neutral.json", Fingerprint: disk.Loaded[0].Fingerprint, Code: "lookup_init_failed", Message: "declared index cannot be opened"}}}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{TopicDir: dir, TopicBoot: boot, TopicsEnabled: true}})
	defer srv.Close()
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/topics", "token", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"boot_refused":[{"file":"tm_neutral.json"`) || !strings.Contains(response.Body.String(), `"code":"lookup_init_failed"`) {
		t.Fatalf("boot refusal GET = %d %s", response.Code, response.Body.String())
	}
}

func TestAdminTopicRoutesRejectNonOperatorWithoutPaths(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, _, nonOperatorWallet := newKeyWallet(t)
	dir := filepath.Join(t.TempDir(), "private", "topics")
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{TopicDir: dir, TopicsEnabled: true}})
	t.Cleanup(srv.Close)
	client := directAdminClient(nonOperatorWallet, srv)
	for _, test := range []struct{ method, path string }{
		{http.MethodGet, "/admin/topics"},
		{http.MethodPut, "/admin/topics/tm_neutral"},
		{http.MethodDelete, "/admin/topics/tm_neutral"},
	} {
		status, body := directAdminFetch(t, client, test.method, test.path, json.RawMessage(adminNeutralDeclaration()), map[string]string{"Content-Type": "application/json"})
		if status != http.StatusForbidden {
			t.Fatalf("%s %s = %d %s, want 403", test.method, test.path, status, body)
		}
		if strings.Contains(body, dir) || strings.Contains(body, filepath.Dir(dir)) {
			t.Fatalf("%s %s leaked path: %s", test.method, test.path, body)
		}
	}
}

func adminNeutralDeclaration() string {
	return `{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`
}

func adminNamedDeclaration(manager, service string) string {
	data := strings.ReplaceAll(adminNeutralDeclaration(), "tm_neutral", manager)
	return strings.ReplaceAll(data, "ls_neutral", service)
}

func adminInvalidNestedCaptureDeclaration() string {
	return strings.Replace(adminNeutralDeclaration(), `"captures":{}`, `"captures":{"bad":{"from":{"literal":"x"},"type":"bogus"}}`, 1)
}
