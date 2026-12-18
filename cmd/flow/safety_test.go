package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func TestWaitUsesOnlyTheAttestedRunAndRequester(t *testing.T) {
	host := httptest.NewServer(http.HandlerFunc(verifyProof))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	s := &server{token: "token", runs: map[string]*Run{
		"mine":    {ID: "mine", Agent: "a", Workspace: "w", State: "done"},
		"other":   {ID: "other", Agent: "b", Workspace: "w", State: "running"},
		"foreign": {ID: "foreign", Agent: "a", Workspace: "other", State: "done"},
		"board":   {ID: "board", Workspace: "w", State: "done", person: true},
		"legacy":  {ID: "legacy", Workspace: "w", State: "done"},
	}}
	claims := startReq{Agent: "a", Workspace: "w", WorkDir: t.TempDir(), RequestID: "req", Kind: "wait"}
	request := func(proof string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/runs", strings.NewReader(`{"kind":"wait","agent":"b","workspace":"other","run":"other"}`))
		r.Header.Set(proofHeader, proof)
		r.Header.Set("X-Flow-Token", s.token)
		w := httptest.NewRecorder()
		s.auth(s.start)(w, r)
		return w
	}
	for _, id := range []string{"mine", "other", "foreign", "board", "legacy", "unknown", "../mine", "mine?wait=1"} {
		proof := issueProof(claims, map[string]any{"run": id})
		w := request(proof)
		if id == "mine" {
			var run Run
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &run) != nil || run.ID != "mine" {
				t.Errorf("valid request: %d %s", w.Code, w.Body)
			}
		} else if w.Code != 404 || w.Body.String() != "not found\n" {
			t.Errorf("%q must be indistinguishable from an unknown run: %d %s", id, w.Code, w.Body)
		}
		if w := request(proof); w.Code != 403 {
			t.Errorf("replay admitted: %d", w.Code)
		}
	}
	wrong := claims
	wrong.Kind = "close"
	for _, p := range []string{"", issueProof(wrong, nil), issueProof(claims, nil), issueProof(claims, map[string]any{"run": "mine", "agent": "a"})} {
		if w := request(p); w.Code != 403 {
			t.Errorf("invalid proof admitted: %d", w.Code)
		}
	}
}

func TestCloseMainGuidance(t *testing.T) {
	dir := filepath.Join(repo(t), "registered folder")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if code, out := flow(t, dir, "close"); code != 1 || !strings.Contains(out, "switch to a branch in your registered folder "+dir) {
		t.Fatalf("close: %d %s", code, out)
	}
}

func TestNamedLandRefusalListsEveryActiveAgentAndCreator(t *testing.T) {
	streams := []hostapi.WorkStream{
		{WorkspaceID: "w", Branch: "topic", AgentID: "a", AgentName: "Builder", Creator: "parent"},
		{WorkspaceID: "w", Branch: "topic", AgentID: "b", AgentName: "Reviewer"},
		{WorkspaceID: "w", Branch: "topic", AgentID: "archived", Archived: true},
		{WorkspaceID: "other", Branch: "topic", AgentID: "elsewhere"},
	}
	_, err := landOwner(activeBranchStreams(streams, "w", "topic"), "parent", false)
	if err == nil || !strings.Contains(err.Error(), "Builder (a) created by parent") || !strings.Contains(err.Error(), "Reviewer (b) created by the person") || strings.Contains(err.Error(), "archived") || strings.Contains(err.Error(), "elsewhere") {
		t.Fatalf("wrong refusal: %v", err)
	}
	if _, err := landOwner(nil, "parent", false); err == nil || !strings.Contains(err.Error(), "no active agent") {
		t.Fatalf("unowned: %v", err)
	}
}

func TestOnlyCleanAttemptsCanRecordPasses(t *testing.T) {
	for _, tc := range []struct{ name, command string }{
		{"tracked", "echo dirty >> change"},
		{"index", "echo dirty >> change && git add change"},
		{"untracked", "touch extra"},
		{"retry", "if test ! -f runs.log; then touch runs.log; echo dirty >> change; exit 1; fi; git restore change"},
		{"junit", "if test ! -f runs.log; then touch runs.log; git restore report.xml; exit 1; fi; git restore report.xml"},
		{"head", "git -c user.name=t -c user.email=t@e commit --allow-empty -qm advance"},
		{"branch", "git switch -qc replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo(t)
			check := map[string]string{"run": tc.command}
			if tc.name == "junit" {
				check["junit"] = "report.xml"
			}
			section, _ := json.Marshal(map[string]any{"flow": 1, "checks": map[string]any{"unit": check}, "landCommand": "echo landed {branch} >> runs.log"})
			write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + string(section) + `}}`, "report.xml": "tracked"})
			git(t, dir, "add", ".picode.json", "report.xml")
			git(t, dir, "commit", "-qm", "contract")
			git(t, dir, "switch", "-qc", "feat/test")
			write(t, dir, map[string]string{"change": "committed"})
			git(t, dir, "add", "change")
			git(t, dir, "commit", "-qm", "change")
			if code, out := flow(t, dir, "check", "--json"); code != 0 || (tc.name == "retry" || tc.name == "junit") && !strings.Contains(out, `"retried":true`) {
				t.Fatalf("check: %d %s", code, out)
			}
			stamps := filepath.Join(dir, ".git", "picode-devflow", "green.jsonl")
			if b, err := os.ReadFile(stamps); len(b) != 0 || err != nil && !os.IsNotExist(err) {
				t.Errorf("unsafe stamp: %s %v", b, err)
			}
			if tc.name != "tracked" {
				return
			}
			git(t, dir, "restore", "change")
			if code, out := flow(t, dir, "close"); code == 0 || !strings.Contains(out, "checkout changed") {
				t.Errorf("Close accepted a dirty pass: %d %s", code, out)
			}
			git(t, dir, "restore", "change")
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, hostapi.Project{Found: true, Trusted: true, Section: section})
			}))
			defer host.Close()
			t.Setenv("PICODE_URL", host.URL)
			t.Setenv("PICODE_EXT_TOKEN", "test")
			var out bytes.Buffer
			err := cmdLandIn(dir, "w", "parent", "run", []string{"--delegated", "--expect-branch=feat/test"}, &out)
			if err == nil || git(t, dir, "status", "--porcelain") == "" {
				t.Errorf("named Land must rerun and stop on changed content: %v %s", err, out.String())
			}
			if _, err := os.Stat(filepath.Join(dir, "runs.log")); !os.IsNotExist(err) {
				t.Fatal("land command ran")
			}
			if b, _ := os.ReadFile(stamps); len(b) != 0 {
				t.Errorf("named Land recorded a dirty pass: %s", b)
			}
		})
	}
}
