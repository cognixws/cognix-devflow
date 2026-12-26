package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func TestTrustReviewThroughTools(t *testing.T) {
	dir := repo(t)
	branch := "feat/review"
	git(t, dir, "switch", "-qc", branch)
	const old = `{"flow":1,"landCommand":"old {branch}","checks":{"test":{"run":"old test"},"gone":{"run":"old lint"},"when":{"run":"when"}}}`
	const updated = `{"flow":1,"landCommand":"new {branch}","checks":{"test":{"run":"new test"},"lint":{"run":"new lint"},"when":{"run":"when","when":["*.go"]}}}`
	write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + updated + `}}`})

	var mu sync.Mutex
	var items []map[string]string
	project := hostapi.Project{Found: true, Digest: "digest-a"}
	failOnce := false
	targetUntrusted := false
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/ext/v1/tool-caller/verify":
			verifyProof(w, r)
		case "/api/ext/v1/me":
			writeJSON(w, hostapi.Identity{PublicURL: "https://picode.test"})
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Name: "QA", Path: dir, ExtensionOn: true}, {ID: "w2", Path: dir, ExtensionOn: true}}})
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": []hostapi.WorkStream{{WorkspaceID: "w1", Branch: branch, AgentID: "a1"}}})
		case "/api/ext/v1/workspaces/w1/project", "/api/ext/v1/workspaces/w2/project":
			if targetUntrusted && r.URL.Query().Get("ref") == "main" {
				writeJSON(w, hostapi.Project{Found: true, Digest: "target"})
				return
			}
			writeJSON(w, project)
		case "/api/ext/v1/inbox":
			if failOnce {
				failOnce = false
				w.WriteHeader(503)
				return
			}
			var item map[string]string
			if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
				t.Error(err)
			}
			items = append(items, item)
			w.WriteHeader(201)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	data := t.TempDir()
	s := &server{data: data, token: "runs"}
	s.rememberTrusted("w1", hostapi.Project{Trusted: true, Section: json.RawMessage(old)})
	proc := httptest.NewServer(http.HandlerFunc(s.auth(s.start)))
	defer proc.Close()
	addr, _ := url.Parse(proc.URL)
	port, _ := strconv.Atoi(addr.Port())
	info, _ := json.Marshal(serveInfo{Port: port, Token: s.token})
	if err := writeAtomic(filepath.Join(data, "serve.json"), info, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"check", "close", "land"} {
		r := toolCall(t, data, dir, kind, nil)
		if !r.IsError || !strings.Contains(r.Content[0].Text, trustReviewTitle) || r.StructuredContent["run"] != nil {
			t.Fatalf("%s: %+v", kind, r)
		}
	}

	restarted := &server{data: data}
	if err := restarted.checkWorkspaceTrust("w1"); err == nil || !strings.Contains(err.Error(), trustReviewTitle) {
		t.Fatalf("restart: %v", err)
	}
	mu.Lock()
	snapshot := append([]map[string]string(nil), items...)
	mu.Unlock()
	if len(snapshot) != 1 {
		t.Fatalf("same workspace and digest: %v", snapshot)
	}
	item := snapshot[0]
	if item["type"] != "project-trust" || item["title"] != trustReviewTitle+" · QA" || item["workspaceId"] != "w1" {
		t.Fatalf("wrong Inbox item: %v", item)
	}
	const link = "[Open workspace Settings › Scripts](#/workspaces/w1/settings?section=scripts)"
	if !strings.HasPrefix(item["body"], link+"\n\n") || strings.Contains(item["body"], "https://picode.test") {
		t.Errorf("Inbox link must stay in the app: %s", item["body"])
	}
	for _, want := range []string{
		`Land command changed from "old {branch}" to "new {branch}"`,
		`Check "test" changed from "old test" to "new test"`,
		`Check "gone" changed from "old lint" to no command`, `Check "lint" changed from no command to "new lint"`, `Check "when" also has changes to its check settings`,
	} {
		if !strings.Contains(item["body"], want) {
			t.Errorf("Inbox body missing %q: %s", want, item["body"])
		}
	}

	if err := s.checkWorkspaceTrust("w2"); err == nil || !strings.Contains(err.Error(), trustReviewTitle) {
		t.Fatalf("second workspace: %v", err)
	}
	mu.Lock()
	project.Digest = "digest-b"
	failOnce = true
	mu.Unlock()
	if err := s.checkWorkspaceTrust("w1"); err == nil || !strings.Contains(err.Error(), "Could not file") {
		t.Fatalf("failure should be retryable: %v", err)
	}
	var attempts sync.WaitGroup
	for i := 0; i < 4; i++ {
		attempts.Add(1)
		go func() {
			defer attempts.Done()
			if err := s.checkWorkspaceTrust("w1"); err == nil || !strings.Contains(err.Error(), "See \""+trustReviewTitle) {
				t.Errorf("concurrent refusal: %v", err)
			}
		}()
	}
	attempts.Wait()
	mu.Lock()
	snapshot = append(snapshot[:0], items...)
	project = hostapi.Project{Found: true, Error: "invalid JSON"}
	mu.Unlock()
	if len(snapshot) != 3 || !strings.Contains(snapshot[1]["body"], "A comparison needs both") {
		t.Fatalf("changed digest or workspace was not independently recorded: %v", snapshot)
	}
	if err := s.checkWorkspaceTrust("w1"); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("invalid contract: %v", err)
	}
	mu.Lock()
	count := len(items)
	project = hostapi.Project{}
	mu.Unlock()
	if count != 3 {
		t.Fatalf("invalid JSON filed an Inbox review: %d", count)
	}
	if err := s.checkWorkspaceTrust("w1"); err != nil {
		t.Fatalf("missing workspace contract: %v", err)
	}
	mu.Lock()
	project = hostapi.Project{Found: true, Trusted: true, Section: json.RawMessage(updated)}
	mu.Unlock()
	if err := s.checkWorkspaceTrust("w1"); err != nil {
		t.Fatalf("trusted workspace contract: %v", err)
	}
	mu.Lock()
	targetUntrusted = true
	mu.Unlock()
	r := toolCall(t, data, dir, "land", nil)
	if !r.IsError || !strings.Contains(r.Content[0].Text, "on main is not trusted") || !strings.Contains(r.Content[0].Text, trustReviewTitle) {
		t.Fatalf("target contract refusal: %+v", r)
	}
	mu.Lock()
	snapshot = append(snapshot[:0], items...)
	mu.Unlock()
	if len(snapshot) != 4 || !strings.Contains(snapshot[3]["body"], `Land command changed from "new {branch}" to no command`) {
		t.Fatalf("target review should compare the target file: %v", snapshot)
	}

	const ref = `x](evil.example)[y_<tag>*~`
	// Exercise the actual Inbox payload, including escaping inside the refusal.
	if err := s.reportTrustRefusal(newTrustError("w1", ref, hostapi.Project{Digest: "untrusted-ref"})); err == nil || !strings.Contains(err.Error(), trustReviewTitle) {
		t.Fatalf("review for target ref: %v", err)
	}
	mu.Lock()
	snapshot = append(snapshot[:0], items...)
	mu.Unlock()
	want := "on " + `x\]\(evil\.example\)\[y\_\<tag\>\*\~` + " is not trusted"
	if len(snapshot) != 5 || !strings.Contains(snapshot[4]["body"], want) {
		t.Fatalf("unescaped Inbox ref: %v", snapshot)
	}

}

func TestTrustReviewCommandChanges(t *testing.T) {
	parse := func(version string) *contract.Contract {
		t.Helper()
		raw := `{
		  "flow":1, "modules":["handoff"],
		  "landCommand":"VERSION land {branch}", "full":"VERSION full",
		  "checks":{"unit":{"run":"VERSION unit","affected":"VERSION affected"}},
		  "generated":[{"run":"VERSION generate","files":["gen.go"]}],
		  "queue":{"list":"VERSION list","move":"VERSION move {ticket} {move}","drop":"VERSION drop {ticket}"},
		  "failure":{"layers":[{"name":"api","paths":["api/**"],"tests":["api/test.go"],
		    "boundary":"API keeps its failures","check":"VERSION boundary"}]}
		}`
		c, err := contract.Parse([]byte(strings.ReplaceAll(raw, "VERSION", version)))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	old, current := parse("old"), parse("new")
	body := describeTrustChanges(old, current)
	for label, command := range map[string]string{
		"Land command":                               "land {branch}",
		"Full check command":                         "full",
		`Check "unit"`:                               "unit",
		`Check "unit" affected command`:              "affected",
		`Check "failure-api"`:                        "boundary",
		"Generated files command (generated[0].run)": "generate",
		"Queue list command":                         "list",
		"Queue move command":                         "move {ticket} {move}",
		"Queue drop command":                         "drop {ticket}",
	} {
		want := fmt.Sprintf("%s changed from %q to %q.", label, "old "+command, "new "+command)
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in %s", want, body)
		}
	}
	removed := describeTrustChanges(old, &contract.Contract{})
	added := describeTrustChanges(&contract.Contract{}, current)
	for _, command := range []string{"land {branch}", "full", "unit", "affected", "boundary", "generate", "list", "move {ticket} {move}", "drop {ticket}"} {
		if !strings.Contains(removed, fmt.Sprintf("from %q to no command", "old "+command)) ||
			!strings.Contains(added, fmt.Sprintf("from no command to %q", "new "+command)) {
			t.Errorf("%q: missing addition or removal", command)
		}
	}
	if unchanged := describeTrustChanges(old, old); !strings.Contains(unchanged, "match the last trusted settings") {
		t.Errorf("unchanged: %s", unchanged)
	}
}

func TestTrustReviewRedactsCommandValues(t *testing.T) {
	for _, row := range []struct {
		name, before, after, display string
	}{
		{"token assignment", "GH_TOKEN=old-value git fetch", `GH_TOKEN='new value' git fetch`, "GH_TOKEN=[redacted] git fetch"},
		{"key assignment", "KEY=old-value check", `API_KEY="new value" check`, "API_KEY=[redacted] check"},
		{"bearer header", `curl -H 'Authorization: Bearer old-value'`, `curl -H 'authorization: bearer new-value'`, "bearer [redacted]"},
		{"password flag", "tool --password=old-value check", `tool --password "new value" check`, "--password [redacted] check"},
		{"credential URL", "git fetch https://old-user:old-value@host/repo", "git fetch https://new-user:new-value@host/repo", "https://[redacted]@host/repo"},
		{"escaped shell value", `TOKEN=old\ value tool`, `TOKEN='new'" value" tool`, "TOKEN=[redacted] tool"},
	} {
		t.Run(row.name, func(t *testing.T) {
			text := describeTrustChanges(&contract.Contract{Full: row.before}, &contract.Contract{Full: row.after})
			for _, secret := range []string{"old-value", "new-value", "old value", "new value", "old-user", "new-user", "old\\\\ value"} {
				if strings.Contains(text, secret) {
					t.Errorf("credential %q was exposed in %s", secret, text)
				}
			}
			if strings.Count(text, "[redacted]") != 2 || !strings.Contains(text, row.display) {
				t.Errorf("expected redacted old and new commands: %s", text)
			}
		})
	}
}

func TestTrustReviewBoundsInboxPayload(t *testing.T) {
	const total = 40
	old := &contract.Contract{}
	current := &contract.Contract{}
	for i := 0; i < total; i++ {
		// Angle brackets amplify JSON size. The clipped Unicode must stay valid.
		old.Generated = append(old.Generated, contract.Generated{Run: fmt.Sprintf("old-%02d %s", i, strings.Repeat("<界", 600))})
		current.Generated = append(current.Generated, contract.Generated{Run: fmt.Sprintf("new-%02d %s", i, strings.Repeat(">界", 600))})
	}
	body := describeTrustChanges(old, current)
	seen := strings.Count(body, "Generated files command")
	if seen == 0 || seen == total || !strings.Contains(body, fmt.Sprintf("+%d more changes", total-seen)) {
		t.Fatalf("expected exact overflow count, showed %d of %d", seen, total)
	}
	if !strings.Contains(body, "[truncated]") || len(body) > maxTrustChanges || !utf8.ValidString(body) {
		t.Fatalf("bounded body has %d bytes, valid UTF-8 %v", len(body), utf8.ValidString(body))
	}
	wire, err := json.Marshal(map[string]string{"workspaceId": "w1", "title": trustReviewTitle, "body": body})
	if err != nil || len(wire) >= 64<<10 {
		t.Fatalf("Inbox request has %d bytes, err %v", len(wire), err)
	}
}

func TestTrustSeverity(t *testing.T) {
	strict := strings.Replace(reviewSection, `"require":"PASS"`, `"require":"PASS","blockOn":["P0","P1","P2","P3"]`, 1)
	old, err := contract.Parse([]byte(reviewSection))
	if err != nil {
		t.Fatal(err)
	}
	next, err := contract.Parse([]byte(strict))
	if err != nil {
		t.Fatal(err)
	}
	if got := describeTrustChanges(old, next); !strings.Contains(got, "P3 findings will block Close") {
		t.Fatal(got)
	}
}

// Nothing else in the question says it, and with this change alone the text
// would call the settings the same.
func TestTheTrustQuestionNamesTheTimeLimitOfTheFullGate(t *testing.T) {
	with := func(full string, minutes int) *contract.Contract {
		return &contract.Contract{Full: full, FullTimeoutMin: minutes}
	}
	for _, tc := range []struct {
		name        string
		old, now    *contract.Contract
		says, never string
	}{
		{"longer", with("make ci", 0), with("make ci", 240), "Full check time limit changed from 45 to 240 minutes.", "match the last trusted"},
		{"back to the usual", with("make ci", 240), with("make ci", 0), "Full check time limit changed from 240 to 45 minutes.", "match the last trusted"},
		{"the same", with("make ci", 60), with("make ci", 60), "match the last trusted settings", "time limit"},
		{"45, said or not", with("make ci", 0), with("make ci", 45), "match the last trusted settings", "time limit"},
		{"new, and longer", with("", 0), with("make ci", 240), "Full check time limit is 240 minutes, not the usual 45.", "changed from 45"},
		{"new, the usual", with("", 0), with("make ci", 0), "Full check command changed", "time limit"},
		{"gone", with("make ci", 240), with("", 0), "Full check command changed", "time limit"},
		{"a new check, and longer", with("", 0), &contract.Contract{Checks: map[string]contract.Check{"slow": {Run: "make slow", TimeoutMin: 200}}}, `Check "slow" has a time limit of 200 minutes, not the usual 45.`, "Full check time"},
		{"a new check, the usual", with("", 0), &contract.Contract{Checks: map[string]contract.Check{"slow": {Run: "make slow"}}}, `Check "slow" changed`, "time limit"},
	} {
		got := describeTrustChanges(tc.old, tc.now)
		if !strings.Contains(got, tc.says) || strings.Contains(got, tc.never) {
			t.Errorf("%s: %s", tc.name, got)
		}
	}
}
