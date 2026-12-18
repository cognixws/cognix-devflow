package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	for _, id := range []string{"mine", "other", "foreign", "board", "legacy", "unknown", strings.Repeat("é", 33), strings.Repeat("é", 64), "../mine", "mine?wait=1"} {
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
	for _, p := range []string{"", issueProof(wrong, nil), issueProof(claims, nil), issueProof(claims, map[string]any{"run": strings.Repeat("é", 65)}), issueProof(claims, map[string]any{"run": "mine", "agent": "a"})} {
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

func TestLongLandRefusalRetainsBlocker(t *testing.T) {
	var streams []hostapi.WorkStream
	for i := 0; i < 80; i++ {
		streams = append(streams, hostapi.WorkStream{AgentID: fmt.Sprintf("builder-%d", i), Creator: "parent"})
	}
	streams = append(streams, hostapi.WorkStream{AgentID: "z-reviewer", Creator: "other"})
	_, refusal := landOwner(streams, "parent", false)
	if refusal == nil {
		t.Fatal("admitted mixed creators")
	}
	proc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, refusal.Error(), http.StatusConflict)
	}))
	defer proc.Close()
	info := serveInfo{Port: proc.Listener.Addr().(*net.TCPAddr).Port}
	_, err := call(info, "POST", "/runs", startReq{Kind: "land"}, "")
	if err == nil || !strings.Contains(err.Error(), "z-reviewer created by other") || strings.Count(err.Error(), " created by ") != len(streams) {
		t.Fatal("the tool lost agents or creators in the refusal")
	}
}

func TestConcurrentCheckPayloadsStayWithTheirRequester(t *testing.T) {
	root, syncDir := repo(t), t.TempDir()
	command := fmt.Sprintf(`if test -f first; then
echo first;
touch %[1]q/ready;
until test -f %[1]q/release; do sleep .02; done;
cat "$FLOW_CHANGED_FILE" > %[1]q/observed;
else
echo second;
fi`, syncDir)
	section, _ := json.Marshal(map[string]any{"flow": 1, "checks": map[string]any{"unit": map[string]string{"run": strings.ReplaceAll(command, "\n", " ")}}})
	write(t, root, map[string]string{".picode.json": `{"extensions":{"devflow":` + string(section) + `}}`})
	git(t, root, "commit", "-qam", "check")
	tree := func(branch, file string) *session {
		dir := filepath.Join(t.TempDir(), "linked")
		git(t, root, "worktree", "add", "-qb", branch, dir)
		write(t, dir, map[string]string{file: "tracked"})
		git(t, dir, "add", file)
		git(t, dir, "commit", "-qm", file)
		s, err := openSessionIn(dir, true, "")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := tree("feat/a-b", "first"), tree("feat-a/b", "second")
	run := func(s *session) []checkOut { return s.runChecks([]string{"unit"}, false, s.changed) }
	done := make(chan []checkOut, 1)
	go func() { done <- run(a) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(syncDir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			write(t, syncDir, map[string]string{"release": ""})
			t.Fatal("first check never signalled", <-done)
		}
		time.Sleep(10 * time.Millisecond)
	}
	second := run(b)
	write(t, syncDir, map[string]string{"release": ""})
	first := <-done
	got, err := os.ReadFile(filepath.Join(syncDir, "observed"))
	if err != nil || string(got) != "first\n" {
		t.Errorf("first check read %q, error %v", got, err)
	}
	if len(first) != 1 || len(second) != 1 || !first[0].OK || !second[0].OK {
		t.Fatalf("checks did not finish: %+v, %+v", first, second)
	}
	if first[0].LogPath == second[0].LogPath ||
		!strings.HasSuffix(strings.TrimSpace(first[0].Tail), "\nfirst") ||
		!strings.HasSuffix(strings.TrimSpace(second[0].Tail), "\nsecond") {
		t.Fatalf("concurrent checks shared output: first=%+v, second=%+v", first, second)
	}
}

func TestWaitWithoutProcess(t *testing.T) {
	r := toolCall(t, t.TempDir(), t.TempDir(), "wait", map[string]any{"run": "mine"})
	if !r.IsError || !strings.Contains(r.Content[0].Text, "background process") || !strings.Contains(r.Content[0].Text, "same run ID") || strings.Contains(r.Content[0].Text, "shell") {
		t.Fatalf("Wait needs a real recovery path: %+v", r)
	}
}

func TestOversizeLandRefusalPrioritizesBlocker(t *testing.T) {
	streams := []hostapi.WorkStream{
		{AgentID: "a", AgentName: strings.Repeat("&", 1<<20), Creator: "parent"},
		{AgentID: "z-reviewer", Creator: "other"},
	}
	_, err := landOwner(streams, "parent", false)
	if err == nil {
		t.Fatal("admitted mixed creators")
	}
	raw, _ := json.Marshal(toolError(err.Error()))
	if len(raw) > 4<<20 || !strings.Contains(err.Error(), "z-reviewer created by other") || !strings.Contains(err.Error(), "1 more") {
		t.Fatalf("lost blocker or exceeded output budget: %d bytes", len(raw))
	}
}
