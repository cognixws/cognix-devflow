package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/group"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func TestCloseMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PICODE_GATE_DIR", dir)
	f, err := closeMarker()
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != syscall.EWOULDBLOCK {
		t.Fatal("marker not locked")
	}
	removeMarker(f)
	if syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		t.Fatal("lock survived close")
	}
}

func TestQueueInputLatestClose(t *testing.T) {
	now := time.Now()
	good := Run{Kind: "close", State: "done", Branch: "x", WorkDir: "/work/x", Workspace: "w", StartedAt: now,
		Result: json.RawMessage(`{"ok":true,"branch":"x","head":"abc","review":{"verdict":"PASS","id":"review_1"},"tail":"private"}`)}
	s := server{runs: map[string]*Run{"good": &good}}
	if got := string(s.queueInput("w")); !strings.Contains(got, "PASS") || strings.Contains(got, "private") || !strings.Contains(got, `"queued":[]`) {
		t.Fatal(got)
	}
	stopped := good
	stopped.State, stopped.StartedAt, stopped.ExitCode, stopped.Result = "cancelled", now.Add(time.Second/2), 1, nil
	s.runs["cancelled"] = &stopped
	if !strings.Contains(string(s.queueInput("w")), "PASS") {
		t.Fatal("a cancelled close hides the one that passed")
	}
	red := good
	red.StartedAt = now.Add(time.Second)
	red.ExitCode = 1
	s.runs["red"] = &red
	if strings.Contains(string(s.queueInput("w")), "PASS") {
		t.Fatal("red masked by old green")
	}
	red.Workspace = "another"
	if !strings.Contains(string(s.queueInput("w")), "PASS") {
		t.Fatal("different workspace masked green")
	}
}

func TestBatchTools(t *testing.T) {
	t.Setenv("PICODE_EXT_TOKEN", "test")
	dir := repo(t)
	data := t.TempDir()
	section := json.RawMessage(`{"flow":1,"land":"both","landCommand":"sh land.sh {branch}","queue":{"list":"sh list.sh"}}`)
	write(t, dir, map[string]string{
		".picode.json": `{"extensions":{"devflow":` + string(section) + `}}`,
		"list.sh": `set -eu
test "$FLOW_QUEUE_DISCOVERY" = 1
test -z "${PICODE_EXT_TOKEN:-}"
cat >/dev/null
echo '{"ready":["feat/a","feat/b","feat/c"],"batchMax":4,"waiting":"waiting: 2 closes running, load 17"}'
`,
		"land.sh": `set -eu
test "$1" = feat/a
test "$FLOW_LAND_BRANCHES" = '["feat/a","feat/b"]'
test -z "${PICODE_EXT_TOKEN:-}"
echo started >> "` + data + `/order"
for n in $(seq 1 500); do test -f "` + data + `/release" && break; sleep 0.02; done
echo 'picode-land-result: {"version":1,"branch":"feat/a","status":"landed","revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}'
echo 'picode-land-result: {"version":1,"branch":"feat/b","status":"failed","reason":"fast gate failed"}'
exit 9
`})
	git(t, dir, "add", ".picode.json", "list.sh", "land.sh")
	git(t, dir, "commit", "-qm", "queue")
	for _, name := range []string{"a", "b", "c"} {
		wt := filepath.Join(data, name)
		git(t, dir, "worktree", "add", "-qb", "feat/"+name, wt)
		write(t, wt, map[string]string{name: name})
		git(t, wt, "add", name)
		git(t, wt, "commit", "-qm", name)
	}
	messages := make(chan string, 4)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/messages":
			var body struct{ To, Text string }
			json.NewDecoder(r.Body).Decode(&body)
			messages <- body.To + " " + body.Text
			w.WriteHeader(http.StatusCreated)
		case "/api/ext/v1/agents":
			writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "a2", Running: true}, {ID: "a3", Running: true}}})
		case "/api/ext/v1/tool-caller/verify":
			verifyProof(w, r)
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}}})
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, hostapi.Project{Trusted: true, Found: true, Section: section})
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": []hostapi.WorkStream{
				{WorkspaceID: "w1", Branch: "feat/a", AgentID: "a2", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/b", AgentID: "a3", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/c", AgentID: "a4", Creator: "else"},
			}})
		default:
			w.WriteHeader(204)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	s := &server{data: data, token: "q", places: 1, runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	if err := os.MkdirAll(s.runDir(), 0700); err != nil {
		t.Fatal(err)
	}
	proc := httptest.NewServer(s.auth(s.start))
	defer proc.Close()
	port, _ := strconv.Atoi(strings.Split(proc.URL, ":")[2])
	b, _ := json.Marshal(serveInfo{Port: port, Token: "q"})
	write(t, data, map[string]string{"serve.json": string(b)})
	status := toolCall(t, data, dir, "status", nil)
	if status.IsError || !strings.Contains(status.Content[0].Text, "feat/a, feat/b, feat/c") || !strings.Contains(status.Content[0].Text, "branches=") {
		t.Fatal(status)
	}
	for _, bad := range []map[string]any{
		{"branches": []string{}}, {"branches": []string{"feat/a", "feat/a"}}, {"branches": []string{"feat/a", "feat/c"}},
		{"branch": "feat/b", "branches": []string{"feat/a"}}, {"branches": []string{"-unsafe"}},
	} {
		if got := toolCall(t, data, dir, "land", bad); !got.IsError {
			t.Fatalf("accepted %+v: %+v", bad, got)
		}
	}
	args := map[string]any{"branches": []string{"feat/a", "feat/b"}}
	run := toolCall(t, data, dir, "land", args)
	if run.IsError || !strings.Contains(run.Content[0].Text, "waiting: 2 closes running, load 17") || !strings.Contains(run.Content[0].Text, "feat/c") {
		t.Fatal(run)
	}
	if again := toolCall(t, data, dir, "land", args); again.StructuredContent["run"] != run.StructuredContent["run"] {
		t.Fatal(again)
	}
	if single := toolCall(t, data, dir, "land", map[string]any{"branch": "feat/b"}); !single.IsError || !strings.Contains(single.Content[0].Text, "already queued") {
		t.Fatal(single)
	}
	write(t, data, map[string]string{"release": ""})
	done := toolCall(t, data, dir, "wait", map[string]any{"run": run.StructuredContent["run"]})
	if !done.IsError || !strings.Contains(done.Content[0].Text, "Landed feat/a") || !strings.Contains(done.Content[0].Text, "fast gate failed") {
		t.Fatal(done)
	}
	if got, err := os.ReadFile(filepath.Join(data, "order")); err != nil || string(got) != "started\n" {
		t.Fatalf("one invocation expected: %s %v", got, err)
	}
	for _, want := range []string{"a1", "a3"} {
		select {
		case message := <-messages:
			if !strings.HasPrefix(message, want+" ") || !strings.Contains(message, "fast gate failed") || want == "a3" && strings.Contains(message, "feat/a") {
				t.Fatal(message)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no receipt for %s", want)
		}
	}

	// The command does not start when a next start could not know of it.
	s.life, s.end = context.WithCancel(group.With(context.Background(), group.Life{Records: filepath.Join(data, "serve.json", "running")}))
	defer s.end()
	run = toolCall(t, data, dir, "land", args)
	done = toolCall(t, data, dir, "wait", map[string]any{"run": run.StructuredContent["run"]})
	if !done.IsError || !strings.Contains(done.Content[0].Text, group.ErrNoRecord.Error()) || strings.Contains(done.Content[0].Text, "receipt") {
		t.Fatal(done)
	}
	if got, err := os.ReadFile(filepath.Join(data, "order")); err != nil || string(got) != "started\n" {
		t.Fatalf("it started: %s %v", got, err)
	}
}
