package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func TestLandDecisionTable(t *testing.T) {
	for _, mode := range []string{"agent", "coordinator", "both"} {
		for _, row := range []struct {
			label, caller, creator string
			delegated, person      bool
			owner                  string
			admitted               bool
		}{
			{label: "own checkout", caller: "a1", owner: "a1", admitted: true},
			{label: "creator", caller: "a1", creator: "a1", delegated: true, owner: "a2", admitted: true},
			{label: "other agent", caller: "a3", creator: "a1", delegated: true, owner: "a2"},
			{label: "owner names their own branch", caller: "a2", creator: "a1", delegated: true, owner: "a2"},
			{label: "creator cannot name an unowned branch", caller: "a1", delegated: true},
			{label: "person names an owned branch", person: true, delegated: true, owner: "a2", admitted: true},
			{label: "person names an unowned branch", person: true, delegated: true, admitted: true},
		} {
			t.Run(mode+"/"+row.label, func(t *testing.T) {
				c, err := contract.Parse([]byte(fmt.Sprintf(`{"flow":1,"land":%q,"landCommand":"land {branch}"}`, mode)))
				if err != nil {
					t.Fatal(err)
				}
				err = allowLandMode(c.LandMode, row.delegated)
				if err == nil && row.delegated {
					_, err = landOwner([]hostapi.WorkStream{
						{WorkspaceID: "other", Branch: "feat/x", AgentID: "elsewhere", Creator: row.caller},
						{WorkspaceID: "w1", Branch: "feat/x", AgentID: row.owner, Creator: row.creator},
					}, "w1", "feat/x", row.caller, row.person)
				}
				want := row.admitted && !(row.delegated && mode == "agent") && !(!row.delegated && mode == "coordinator")
				if (err == nil) != want {
					t.Fatalf("admitted=%v, want %v, error=%v", err == nil, want, err)
				}
			})
		}
	}
	for _, setting := range []string{`"bogus"`, `true`, `null`, `""`, `"echo without a branch"`} {
		if _, err := contract.Parse([]byte(`{"flow":1,"land":` + setting + `}`)); err == nil {
			t.Errorf("accepted invalid mode %s", setting)
		}
	}
}

func TestLandSmokeThroughToolsAndPage(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	t.Setenv("PICODE_EXT_PROXY_SECRET", "relay")
	t.Setenv("PICODE_EXT_TOKEN", "test")
	dir := repo(t)
	tmp := t.TempDir()
	t.Setenv("SMOKE_DIRECTORY", tmp)
	section := json.RawMessage(`{"flow":1,"land":"both","landCommand":"sh smoke-land.sh {branch}","checks":{"unit":{"run":"test ! -f broken || { echo unit is red; exit 4; }","when":["broken"]}}}`)
	script := `set -eu
echo "$1 $(pwd)" >> "$SMOKE_DIRECTORY/order"
case "$1" in
  feat/own)
    tries=0
    while [ ! -f "$SMOKE_DIRECTORY/go" ]; do
      tries=$((tries + 1))
      [ "$tries" -lt 500 ] || exit 99
      sleep .02
    done ;;
  feat/red|feat/self-red) echo 'integration gate failed'; exit 7 ;;
esac
echo "smoke landed $1"
`
	write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + string(section) + `}}`, "smoke-land.sh": script})
	git(t, dir, "add", ".picode.json", "smoke-land.sh")
	git(t, dir, "commit", "-qm", "fake contract")
	makeBranch := func(name, file string) string {
		wt := filepath.Join(tmp, name)
		git(t, dir, "worktree", "add", "-qb", "feat/"+name, wt)
		write(t, wt, map[string]string{file: name})
		git(t, wt, "add", file)
		git(t, wt, "commit", "-qm", name)
		return wt
	}
	own := makeBranch("own", "own.txt")
	red := makeBranch("red", "red.txt")
	green := makeBranch("green", "green.txt")
	makeBranch("gate", "broken")
	selfRed := makeBranch("self-red", "self-red.txt")
	pass := makeBranch("pass", "pass.txt")
	if code, out := flow(t, pass, "validate", "--json"); code != 0 {
		t.Fatalf("flow validate: exit %d, %s", code, out)
	}
	t.Log("flow validate on the scratch repository exited 0")
	var mu sync.Mutex
	var messages []string
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}}})
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, map[string]any{"found": true, "trusted": true, "section": section})
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": []hostapi.WorkStream{
				{WorkspaceID: "w1", Branch: "feat/red", AgentID: "a2", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/green", AgentID: "a3", Creator: "different"},
				{WorkspaceID: "w1", Branch: "feat/gate", AgentID: "a4", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/pass", AgentID: "a5", Creator: "a1"},
			}})
		case "/api/ext/v1/messages", "/api/ext/v1/inbox":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			messages = append(messages, body["to"]+body["text"]+body["body"])
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	old := toolWait
	toolWait = 1
	defer func() { toolWait = old }()
	data := t.TempDir()
	go cmdServe([]string{"--data=" + data, "--port=0"}, &bytes.Buffer{})
	deadline := time.Now().Add(10 * time.Second)
	var info serveInfo
	for {
		var err error
		info, err = readServe(data)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	resultText := func(r toolResult) string { return r.Content[0].Text }
	runID := func(r toolResult) string {
		id, _ := r.StructuredContent["run"].(string)
		if id == "" {
			t.Fatalf("no run ID: %v", r)
		}
		return id
	}
	checkLog := func(r toolResult, status, output string) {
		t.Helper()
		path, _ := r.StructuredContent["log"].(string)
		log, err := os.ReadFile(path)
		if !r.IsError || !strings.Contains(resultText(r), status) || err != nil || !strings.Contains(string(log), output) {
			t.Fatalf("failure receipt: %+v; log=%q, err=%v", r, log, err)
		}
		t.Logf("run %s reports %s, log %s", runID(r), status, path)
	}
	first := toolCall(t, data, own, "land", nil)
	if first.IsError || !strings.Contains(resultText(first), "Still running") {
		t.Fatal(first)
	}
	second := toolCall(t, data, own, "land", map[string]any{"branch": "feat/red"})
	if second.IsError || !strings.Contains(resultText(second), "position 2") {
		t.Fatal(second)
	}
	refuse := toolCall(t, data, own, "land", map[string]any{"branch": "feat/green"})
	if !refuse.IsError || !strings.Contains(resultText(refuse), "only the creator") {
		t.Fatal(refuse)
	}
	third := toolCall(t, data, selfRed, "land", nil)
	if third.IsError || !strings.Contains(resultText(third), "position 3") {
		t.Fatal(third)
	}
	t.Logf("self run %s still running; delegated run %s position 2; self run %s position 3; non-creator refused while busy", runID(first), runID(second), runID(third))
	write(t, tmp, map[string]string{"go": ""})
	wait := func(id string) toolResult {
		t.Helper()
		for i := 0; i < 10; i++ {
			r := toolCall(t, data, own, "wait", map[string]any{"run": id})
			if r.StructuredContent["state"] != "running" {
				return r
			}
		}
		t.Fatalf("run %s did not finish", id)
		return toolResult{}
	}
	if r := wait(runID(first)); r.IsError || !strings.Contains(resultText(r), "smoke landed feat/own") {
		t.Fatal(r)
	}
	checkLog(wait(runID(second)), "exit status 7", "integration gate failed")
	checkLog(wait(runID(third)), "exit status 7", "integration gate failed")
	refuse = toolCall(t, data, own, "land", map[string]any{"branch": "feat/green"})
	if !refuse.IsError || !strings.Contains(resultText(refuse), "only the creator") || refuse.StructuredContent["run"] != nil {
		t.Fatal(refuse)
	}
	t.Log("non-creator refused with the queue empty")
	passed := toolCall(t, data, own, "land", map[string]any{"branch": "feat/pass"})
	if r := wait(runID(passed)); r.IsError || !strings.Contains(resultText(r), "smoke landed feat/pass") {
		t.Fatal(r)
	}
	checkLog(wait(runID(toolCall(t, data, own, "land", map[string]any{"branch": "feat/gate"}))), "check unit failed", "unit is red")

	body, _ := json.Marshal(map[string]string{"path": green, "kind": "land"})
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/page/run?workspace=w1", info.Port), bytes.NewReader(body))
	req.Header.Set("X-PiCode-Proxy-Secret", "relay")
	resp, err := localProcess.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var person Run
	if err := json.NewDecoder(resp.Body).Decode(&person); err != nil || resp.StatusCode != 200 || person.ID == "" {
		t.Fatalf("person land: %d %v %+v", resp.StatusCode, err, person)
	}
	if r := wait(person.ID); r.IsError || !strings.Contains(resultText(r), "smoke landed feat/green") {
		t.Fatal(r)
	}
	order, err := os.ReadFile(filepath.Join(tmp, "order"))
	want := fmt.Sprintf("feat/own %s\nfeat/red %s\nfeat/self-red %s\nfeat/pass %s\nfeat/green %s\n", dir, red, dir, pass, green)
	if err != nil || string(order) != want {
		t.Fatalf("land order and cwd: %q, want %q (%v)", order, want, err)
	}
	t.Logf("both modes passed in their expected working directories; person run %s passed", person.ID)
	mu.Lock()
	defer mu.Unlock()
	for _, prefix := range []string{"a1Dev flow land feat/own", "a1Dev flow land feat/red", "a2Dev flow land feat/red", "a4Dev flow land feat/gate", "a5Dev flow land feat/pass", "a3Dev flow land feat/green", "Dev flow land feat/green"} {
		found := false
		for _, msg := range messages {
			if strings.HasPrefix(msg, prefix) {
				found = true
				if strings.Contains(prefix, "feat/red") && (!strings.Contains(msg, "integration gate failed") || !strings.Contains(msg, "Log: ")) {
					t.Fatal(msg)
				}
			}
		}
		if !found {
			t.Errorf("missing receipt %q in %v", prefix, messages)
		}
	}
}

func TestLandRefusesAppendOnlyConflict(t *testing.T) {
	dir := repo(t)
	index := "docs/decisions/README.md"
	write(t, dir, map[string]string{index: "| ADR |\n", ".picode.json": `{"extensions":{"devflow":{"flow":1,"landCommand":"echo must-not-run {branch}"}}}`})
	git(t, dir, "add", index, ".picode.json")
	git(t, dir, "commit", "-qm", "index")
	wt := filepath.Join(t.TempDir(), "topic")
	git(t, dir, "worktree", "add", "-qb", "feat/index", wt)
	for tree, text := range map[string]string{dir: "| Main row |\n", wt: "| Topic row |\n"} {
		write(t, tree, map[string]string{index: "| ADR |\n" + text})
		git(t, tree, "add", index)
		git(t, tree, "commit", "-qm", "append row")
	}
	code, out := flow(t, wt, "land")
	if code != 1 || !strings.Contains(out, "conflicts in \""+index+"\"") || strings.Contains(out, "must-not-run") {
		t.Fatalf("conflict: %d %s", code, out)
	}
	if status := git(t, wt, "status", "--porcelain"); status != "" {
		t.Fatalf("conflict check altered the worktree: %s", status)
	}
	t.Log(strings.TrimSpace(out))
}
