package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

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
		case "/api/ext/v1/me":
			writeJSON(w, hostapi.Identity{PublicURL: "https://picode.test"})
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}, {ID: "w2", Path: dir, ExtensionOn: true}}})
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
	s := &server{data: data, token: "runs", landKey: []byte(strings.Repeat("a", 32))}
	s.rememberTrusted("w1", hostapi.Project{Trusted: true, Section: json.RawMessage(old)})
	if err := writeAtomic(filepath.Join(data, landKeyFile), s.landKey, 0o600); err != nil {
		t.Fatal(err)
	}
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
	if item["title"] != trustReviewTitle || item["workspaceId"] != "w1" {
		t.Fatalf("wrong Inbox item: %v", item)
	}
	for _, want := range []string{
		"https://picode.test/#/workspaces/w1/settings?section=scripts",
		`Land command changed from "old {branch}" to "new {branch}"`,
		`Check "test" changed from "old test" to "new test"`,
		`Removed check "gone"`, `Added check "lint"`, `Check "when" still runs "when" and its settings changed`,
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

}
