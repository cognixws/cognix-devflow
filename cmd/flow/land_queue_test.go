package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
					var owner string
					owner, err = landOwner(activeBranchStreams([]hostapi.WorkStream{
						{WorkspaceID: "other", Branch: "feat/x", AgentID: "elsewhere", Creator: row.caller},
						{WorkspaceID: "w1", Branch: "feat/x", AgentID: row.owner, Creator: row.creator},
					}, "w1", "feat/x"), row.caller, row.person)
					if err == nil && owner != row.owner {
						t.Fatalf("owner=%q, want %q", owner, row.owner)
					}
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

func TestSharedBranchLandOwnership(t *testing.T) {
	for _, row := range []struct {
		name, caller, first, second string
		person, archived, admit     bool
	}{
		{name: "both created by caller", caller: "coord", first: "coord", second: "coord", admit: true},
		{name: "mixed creators", caller: "coord", first: "coord", second: "other"},
		{name: "person-created reviewer", caller: "coord", first: "coord"},
		{name: "both person-created", person: true, admit: true},
		{name: "agent-created reviewer", person: true, second: "coord"},
		{name: "archived reviewer", caller: "coord", first: "coord", second: "other", archived: true, admit: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			streams := []hostapi.WorkStream{
				{WorkspaceID: "w1", Branch: "topic", AgentID: "reviewer", Creator: row.second, Archived: row.archived},
				{WorkspaceID: "w1", Branch: "topic", AgentID: "builder", Creator: row.first},
				{WorkspaceID: "other", Branch: "topic", AgentID: "elsewhere", Creator: "foreign"},
				{WorkspaceID: "w1", Branch: "other", AgentID: "unrelated", Creator: "foreign"},
			}
			owner, err := landOwner(activeBranchStreams(streams, "w1", "topic"), row.caller, row.person)
			if (err == nil) != row.admit || (row.admit && owner != "builder") {
				t.Fatalf("owner=%q, error=%v", owner, err)
			}
		})
	}
}

func TestLandSmokeThroughToolsAndPage(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	t.Setenv("PICODE_EXT_PROXY_SECRET", "relay")
	t.Setenv("PICODE_EXT_TOKEN", "test")
	dir := repo(t)
	tmp := t.TempDir()
	t.Setenv("PICODE_EXT_SENTINEL", "extension-only")
	t.Setenv("UNRELATED_SECRET", "unrelated")
	section := json.RawMessage(`{"flow":1,"land":"both","landCommand":"sh smoke-land.sh {branch}","checks":{"unit":{"run":"sh check-env.sh {affected} && { test ! -f broken || { echo unit is red; exit 4; }; }","affected":"sh check-env.sh","when":["broken","pass.txt"]}}}`)
	envCheck := `if env | grep -Eq '^(PICODE_EXT_|UNRELATED_SECRET=)'; then
  echo unexpected environment secret
  exit 42
fi
`
	script := fmt.Sprintf("SMOKE_DIRECTORY=%q\nPRIMARY_CHECKOUT=%q\n", tmp, dir) + `set -eu
sh check-env.sh
echo "$1 $(pwd)" >> "$SMOKE_DIRECTORY/order"
case "$1" in
  feat/own)
    tries=0
    while [ ! -f "$SMOKE_DIRECTORY/go" ]; do
      tries=$((tries + 1))
      [ "$tries" -lt 500 ] || exit 99
      sleep .02
    done ;;
  feat/red)
    echo 'picode-land-result: {"version":1,"branch":"feat/red","status":"failed","reason":"integration gate failed","gateLog":"/fixture/land-batch-culprit.log","tests":["TestIntegration"]}'
    exit 7 ;;
  feat/self-red) echo 'integration gate failed'; exit 7 ;;
  feat/pass)
    git -C "$PRIMARY_CHECKOUT" merge --ff-only "$1"
    printf 'picode-land-result: {"version":1,"branch":"feat/pass","status":"landed","revision":"%s"}\n' "$(git -C "$PRIMARY_CHECKOUT" rev-parse HEAD)"
    echo 'fatal: fixture push refused by remote' >&2
    exit 1 ;;
esac
echo "smoke landed $1"
`
	write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + string(section) + `}}`, "smoke-land.sh": script, "check-env.sh": envCheck})
	git(t, dir, "add", ".picode.json", "smoke-land.sh", "check-env.sh")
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
	// The branch may edit its contract, but self-land uses the target command.
	write(t, own, map[string]string{".picode.json": `{"extensions":{"devflow":{"flow":1,"landCommand":"echo branch override {branch}"}}}`})
	git(t, own, "add", ".picode.json")
	git(t, own, "commit", "-qm", "change branch land command")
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
		case "/api/ext/v1/me":
			writeJSON(w, hostapi.Identity{APIVersion: 29})
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}, {ID: "off", Path: dir}}})
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, map[string]any{"found": true, "trusted": true, "section": section})
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": []hostapi.WorkStream{
				{WorkspaceID: "w1", Branch: "feat/own", AgentID: "a1"},
				{WorkspaceID: "w1", Branch: "feat/self-red", AgentID: "self"},
				{WorkspaceID: "w1", Branch: "feat/red", AgentID: "a2", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/green", AgentID: "a3"},
				{WorkspaceID: "w1", Branch: "feat/gate", AgentID: "a4", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/pass", AgentID: "a5", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/pass", AgentID: "reviewer", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "feat/green", AgentID: "reviewer-person"},
			}})
		case "/api/ext/v1/agents":
			writeJSON(w, map[string]any{"agents": []hostapi.Agent{
				{ID: "a1", Running: true, WorkDir: dir},
				{ID: "another", Running: true, WorkDir: dir},
				{ID: "a2", Running: true, WorkDir: red},
				{ID: "a4", Running: true},
				{ID: "a5", Running: true},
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
	if _, err := call(info, "POST", "/runs", startReq{Kind: "land", Workspace: "w1", WorkDir: red, Agent: "a1", Branch: "feat/pass"}, ""); err == nil || !strings.Contains(err.Error(), "only the creator") {
		t.Fatalf("forged caller identity was not refused: %v", err)
	}
	first := toolCall(t, data, own, "land", nil)
	if first.IsError || !strings.Contains(resultText(first), "Still running") {
		t.Fatal(first)
	}
	retryFirst := toolCall(t, data, own, "land", nil)
	if retryFirst.IsError || runID(retryFirst) != runID(first) {
		t.Fatalf("running land was not deduplicated: %+v", retryFirst)
	}
	second := toolCall(t, data, own, "land", map[string]any{"branch": "feat/red"})
	if second.IsError || !strings.Contains(resultText(second), "position 2") {
		t.Fatal(second)
	}
	retrySecond := toolCall(t, data, own, "land", map[string]any{"branch": "feat/red"})
	if retrySecond.IsError || runID(retrySecond) != runID(second) || !strings.Contains(resultText(retrySecond), "position 2") {
		t.Fatalf("queued land was not deduplicated: %+v", retrySecond)
	}
	refuse := toolCall(t, data, own, "land", map[string]any{"branch": "feat/green"})
	if !refuse.IsError || !strings.Contains(resultText(refuse), "only the creator") {
		t.Fatal(refuse)
	}
	third := toolCallAs(t, data, selfRed, "", "land", nil)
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
	checkLog(wait(runID(second)), "TestIntegration", "integration gate failed")
	checkLog(wait(runID(third)), "exit status 7", "integration gate failed")
	refuse = toolCall(t, data, own, "land", map[string]any{"branch": "feat/green"})
	if !refuse.IsError || !strings.Contains(resultText(refuse), "only the creator") || refuse.StructuredContent["run"] != nil {
		t.Fatal(refuse)
	}
	t.Log("non-creator refused with the queue empty")
	forged := startReq{Kind: "land", Workspace: "w1", WorkDir: dir, Agent: "a1", Branch: "feat/pass",
		RequestID: randHex(16), ExpiresAt: time.Now().Add(landRequestTTL).UnixMilli()}
	if _, err := call(info, "POST", "/runs", forged, ""); err == nil || !strings.Contains(err.Error(), "more than one active agent") {
		t.Fatalf("unsigned caller bypassed ambiguous checkout: %v", err)
	}
	tokenProof := hex.EncodeToString(landSignature([]byte(info.Token), forged))
	if _, err := call(info, "POST", "/runs", forged, tokenProof); err == nil || !strings.Contains(err.Error(), "invalid land request signature") {
		t.Fatalf("HTTP access token was accepted as the signing key: %v", err)
	}
	key, err := os.ReadFile(filepath.Join(data, landKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	signed := forged
	signed.Agent = "another"
	proof := hex.EncodeToString(landSignature(key, signed))
	if _, err := call(info, "POST", "/runs", forged, proof); err == nil || !strings.Contains(err.Error(), "invalid land request signature") {
		t.Fatalf("a signature survived changing the caller: %v", err)
	}
	sign := func(req startReq) string {
		return hex.EncodeToString(landSignature(key, req))
	}
	for _, row := range []struct {
		change             func(*startReq)
		signedBeforeChange bool
		want               string
	}{
		{func(req *startReq) { req.RequestID = randHex(16) }, true, "invalid land request signature"},
		{func(req *startReq) { req.ExpiresAt-- }, true, "invalid land request signature"},
		{func(req *startReq) { req.RequestID = "" }, false, "missing, expired or already used"},
		{func(req *startReq) { req.ExpiresAt = time.Now().Add(-time.Second).UnixMilli() }, false, "missing, expired or already used"},
		{func(req *startReq) { req.ExpiresAt = time.Now().Add(2 * landRequestTTL).UnixMilli() }, false, "missing, expired or already used"},
	} {
		req := forged
		proof := sign(req)
		row.change(&req)
		if !row.signedBeforeChange {
			proof = sign(req)
		}
		if _, err := call(info, "POST", "/runs", req, proof); err == nil || !strings.Contains(err.Error(), row.want) {
			t.Fatalf("nonce or expiry rejection: got %v, want %q", err, row.want)
		}
	}
	for _, row := range []struct {
		workspace, path, agent, want string
	}{
		{"w1", own, "another", "only the agent that owns"},
		{"w1", dir, "a1", "only the agent that owns"},
		{"off", own, "a1", "Dev flow is off"},
		{"w1", repo(t), "a1", "outside the landing workspace"},
	} {
		req := startReq{Kind: "land", Workspace: row.workspace, WorkDir: row.path, Agent: row.agent,
			RequestID: randHex(16), ExpiresAt: time.Now().Add(landRequestTTL).UnixMilli()}
		if _, err := call(info, "POST", "/runs", req, sign(req)); err == nil || !strings.Contains(err.Error(), row.want) {
			t.Fatalf("signed self-land: got %v, want %q", err, row.want)
		}
	}
	refuse = toolCallAs(t, data, dir, "another", "land", map[string]any{"branch": "feat/pass", "agent": "a1"})
	if !refuse.IsError || !strings.Contains(resultText(refuse), "only the creator") {
		t.Fatalf("non-creator in shared checkout was not refused: %+v", refuse)
	}
	forged.ExpiresAt = time.Now().Add(landRequestTTL).UnixMilli()
	proof = sign(forged)
	passed, err := call(info, "POST", "/runs", forged, proof)
	if err != nil {
		t.Fatal(err)
	}
	if r := wait(passed.ID); !r.IsError || !strings.Contains(resultText(r), "Landed feat/pass at "+git(t, pass, "rev-parse", "HEAD")) || !strings.Contains(resultText(r), "fixture push refused") {
		t.Fatal(r)
	}
	if _, err := call(info, "POST", "/runs", forged, proof); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("signed land replayed after completion: %v", err)
	}
	if landed, child := git(t, dir, "rev-parse", "main"), git(t, pass, "rev-parse", "HEAD"); landed != child {
		t.Fatalf("shared-checkout coordinator did not land the child: main=%s child=%s", landed, child)
	}
	t.Log("shared-checkout creator landed the child's commit; non-creator and forged identities were refused")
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
	for _, prefix := range []string{"a1Dev flow land feat/own", "a1Dev flow land feat/red", "a2Dev flow land feat/red", "a4Dev flow land feat/gate", "a1Dev flow land feat/pass", "a5Dev flow land feat/pass", "Dev flow land feat/green"} {
		deadline := time.Now().Add(5 * time.Second)
		for {
			mu.Lock()
			snapshot := append([]string(nil), messages...)
			mu.Unlock()
			found := false
			for _, msg := range snapshot {
				if strings.HasPrefix(msg, prefix) {
					found = true
					if strings.Contains(prefix, "feat/pass") && (!strings.Contains(msg, "fixture push refused") || !strings.Contains(msg, git(t, pass, "rev-parse", "HEAD"))) {
						t.Fatal(msg)
					}
					if strings.Contains(prefix, "feat/red") && (!strings.Contains(msg, "integration gate failed") || !strings.Contains(msg, "TestIntegration") || !strings.Contains(msg, "/fixture/land-batch-culprit.log")) {
						t.Fatal(msg)
					}
				}
			}
			if found {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing receipt %q in %v", prefix, snapshot)
			}
			time.Sleep(10 * time.Millisecond)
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

func TestLandPanicAndSlowReceiptReleaseQueue(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{}, 1)
	secondReceipt := make(chan struct{})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ext/v1/messages" {
			// Read the body so the server observes request cancellation.
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body["text"], "first") {
				close(started)
				select {
				case <-r.Context().Done():
				case <-release:
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				return
			}
			close(secondReceipt)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer host.Close()
	defer close(release)
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")

	first := &Run{ID: "first", Kind: "land", Branch: "first", State: "running", Agent: "caller", Position: 1}
	second := &Run{ID: "second", Kind: "land", Branch: "second", State: "running", Agent: "next", Position: 2}
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	s := &server{data: t.TempDir(), sem: make(chan struct{}, 1),
		runs:  map[string]*Run{"first": first, "second": second},
		done:  map[string]chan struct{}{"first": firstDone, "second": secondDone},
		lands: map[string][]*Run{"repo": {first, second}},
	}
	req := startReq{repository: "repo"}
	go s.execute(first, firstDone, nil, req, func(*Run, startReq) {
		panic("crashing land")
	})
	awaitLand(t, started)
	go s.execute(second, secondDone, firstDone, req, func(*Run, startReq) {})
	awaitLand(t, secondDone)
	awaitLand(t, secondReceipt)
	s.mu.Lock()
	recovered := first.ExitCode == 1 && strings.Contains(first.Stderr, "crashing land") &&
		second.ExitCode == 0 && second.Position == 0 && len(s.lands) == 0 && len(s.done) == 0 && len(s.sem) == 0
	s.mu.Unlock()
	if !recovered {
		t.Fatal("queue did not recover after the panic")
	}
	release <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		recorded := strings.Contains(first.ReceiptError, "delivery failed")
		s.mu.Unlock()
		if recorded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("asynchronous receipt failure was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitLand(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for land")
	}
}

func TestLandStartErrorAndRestart(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	s := &server{data: t.TempDir(), exe: "/bin/true", sem: make(chan struct{}, 1), runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	dir := filepath.Join(t.TempDir(), "removed")
	snapshot := s.startRun(startReq{WorkDir: dir, Kind: "land", repository: "repo"})
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/runs/"+snapshot.ID+"?wait=5", nil)
	req.SetPathValue("id", snapshot.ID)
	s.get(w, req)
	var run Run
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil || run.State != "done" || run.ExitCode != 1 || !strings.Contains(run.Stderr, dir) {
		t.Fatalf("missing command start error: %v %+v", err, run)
	}
	s.save(&Run{ID: "pending", State: "running", Position: 2})
	restarted := &server{data: s.data, runs: map[string]*Run{}}
	restarted.load()
	if pending := restarted.runs["pending"]; pending.State != "interrupted" || pending.Position != 0 || pending.EndedAt == nil {
		t.Fatalf("restart lost queued run: %+v", pending)
	}
}

func TestLandOwnershipEdges(t *testing.T) {
	dir := repo(t)
	wt := filepath.Join(t.TempDir(), "topic")
	git(t, dir, "worktree", "add", "-qb", "feat/topic", wt)
	duplicate := filepath.Join(t.TempDir(), "duplicate")
	git(t, dir, "worktree", "add", "--force", duplicate, "feat/topic")
	if err := (&server{}).prepareLand(&startReq{Kind: "land", WorkDir: dir, Branch: "feat/topic", person: true}); err == nil || !strings.Contains(err.Error(), "more than one checkout") {
		t.Fatalf("duplicate checkout: %v", err)
	}
	git(t, dir, "worktree", "remove", duplicate)

	var archived atomic.Bool
	receipt := make(chan struct{})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}}})
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": []hostapi.WorkStream{
				{WorkspaceID: "w1", Branch: "feat/topic", AgentID: "owner", Archived: archived.Load()},
			}})
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, map[string]any{"found": true, "trusted": r.URL.Query().Get("ref") == "", "section": json.RawMessage(`{"flow":1,"landCommand":"echo {branch}"}`)})
		case "/api/ext/v1/inbox":
			close(receipt)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	if err := (&server{}).prepareLand(&startReq{Kind: "land", WorkDir: dir, Workspace: "w1", Branch: "feat/topic", person: true}); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("untrusted target: %v", err)
	}
	if code, out := flow(t, wt, "land"); code != 1 || !strings.Contains(out, "requires a workspace") {
		t.Fatalf("host land without workspace: %d %s", code, out)
	}

	// Admit a queued person request with the original owner, then archive
	// that owner before this request reaches the front of the queue.
	owner, err := namedLandOwner("w1", "feat/topic", "", true)
	if err != nil || owner != "owner" {
		t.Fatalf("owner before archive: %q %v", owner, err)
	}
	firstDone, done := make(chan struct{}), make(chan struct{})
	run := &Run{ID: "queued", Kind: "land", Branch: "feat/topic", WorkDir: wt, Workspace: "w1", Owner: owner, Position: 2}
	s := &server{data: t.TempDir(), exe: "/bin/true", sem: make(chan struct{}, 1),
		done: map[string]chan struct{}{run.ID: done}, lands: map[string][]*Run{"repo": {run}}}
	go s.execute(run, done, firstDone, startReq{repository: "repo", Branch: run.Branch, person: true}, s.runCommand)
	archived.Store(true)
	close(firstDone)
	awaitLand(t, done)
	awaitLand(t, receipt)
	if run.ExitCode != 1 || !strings.Contains(run.Stderr, "ownership changed") {
		t.Fatalf("queued run used stale owner: %+v", run)
	}
	if _, err := namedLandOwner("w1", run.Branch, "creator", false); err == nil {
		t.Fatal("creator authorized for an archived owner")
	}
	if caller, err := landCaller("w1", wt); err == nil || caller != "" {
		t.Fatalf("archived agent identified as an active caller: %q %v", caller, err)
	}
}

func TestLandRejectsUnsafeBranchAndReportsPrimaryConflict(t *testing.T) {
	dir := repo(t)
	git(t, dir, "config", "user.name", "Land test")
	git(t, dir, "config", "user.email", "land@example.test")
	section := `{"extensions":{"devflow":{"flow":1,"landCommand":"git merge --no-edit overlap && echo {branch}"}}}`
	write(t, dir, map[string]string{".picode.json": section, "overlap.txt": "base\n"})
	git(t, dir, "add", ".picode.json", "overlap.txt")
	git(t, dir, "commit", "-qm", "base")
	git(t, dir, "switch", "-qc", "overlap")
	write(t, dir, map[string]string{"overlap.txt": "overlap\n"})
	git(t, dir, "commit", "-qam", "overlap")
	git(t, dir, "switch", "-q", "main")
	write(t, dir, map[string]string{"overlap.txt": "target\n"})
	git(t, dir, "commit", "-qam", "target")
	wt := filepath.Join(t.TempDir(), "topic")
	git(t, dir, "worktree", "add", "-qb", "feat/semicolon;echo", wt)
	if code, out := flow(t, wt, "land"); code != 1 || !strings.Contains(out, "characters unsupported") {
		t.Fatalf("unsafe branch accepted: %d %s", code, out)
	}
	git(t, wt, "branch", "-m", "feat/safe")
	if code, out := flow(t, wt, "land"); code != 1 || !strings.Contains(out, "conflicting files: overlap.txt") {
		t.Fatalf("primary conflicts missing: %d %s", code, out)
	}
	if git(t, wt, "status", "--porcelain") != "" {
		t.Fatal("branch checkout has unexpected changes")
	}
	if _, err := contract.Parse([]byte(`{"flow":1,"land":"old {branch}","landCommand":"new {branch}"}`)); err == nil {
		t.Fatal("accepted a legacy land command together with landCommand")
	}
}

func TestLandConcurrentPostsAndBoard(t *testing.T) {
	dir := repo(t)
	other := repo(t)
	wt := filepath.Join(t.TempDir(), "one")
	otherWT := filepath.Join(t.TempDir(), "two")
	git(t, dir, "worktree", "add", "-qb", "feat/topic", wt)
	git(t, other, "worktree", "add", "-qb", "feat/topic", otherWT)
	workspaces := []hostapi.Workspace{
		{ID: "w1", Path: dir, ExtensionOn: true}, {ID: "w2", Path: other, ExtensionOn: true},
	}
	streams := []hostapi.WorkStream{
		{WorkspaceID: "w1", Branch: "feat/topic", AgentID: "a1"},
		{WorkspaceID: "w2", Branch: "feat/topic", AgentID: "a2"},
	}
	tmp := t.TempDir()
	release := filepath.Join(tmp, "release")
	landScript := filepath.Join(tmp, "land.sh")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$PWD" = %q ]; then
  tries=0
  while [ ! -f %q ]; do
    tries=$((tries+1))
    [ "$tries" -lt 500 ] || exit 3
    sleep .02
  done
fi
echo "$1"
`, dir, release)
	if err := os.WriteFile(landScript, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.WriteFile(release, nil, 0o600)
	section, err := json.Marshal(map[string]any{
		"flow": 1, "landCommand": fmt.Sprintf("sh %q {branch}", landScript),
	})
	if err != nil {
		t.Fatal(err)
	}
	const count = 8
	receipts := make(chan struct{}, 2)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": workspaces})
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": streams})
		case "/api/ext/v1/workspaces/w1/project", "/api/ext/v1/workspaces/w2/project":
			writeJSON(w, map[string]any{"found": true, "trusted": true, "section": json.RawMessage(section)})
		case "/api/ext/v1/agents":
			writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "primary", Running: true, WorkDir: dir}}})
		case "/api/ext/v1/messages":
			receipts <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_EXT_PROXY_SECRET", "test-relay")
	if caller, err := landCaller("w1", dir); err != nil || caller != "primary" {
		t.Fatalf("primary checkout caller: %q %v", caller, err)
	}

	s := &server{data: tmp, token: "token", sem: make(chan struct{}, 2), runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	post := func(workspace, path string) (*Run, error) {
		body, _ := json.Marshal(startReq{Kind: "land", WorkDir: path, Workspace: workspace})
		req := httptest.NewRequest("POST", "/runs", bytes.NewReader(body))
		req.Header.Set("X-Flow-Token", s.token)
		w := httptest.NewRecorder()
		s.auth(s.start)(w, req)
		if w.Code != 200 {
			return nil, fmt.Errorf("POST /runs: HTTP %d: %s", w.Code, w.Body)
		}
		var run Run
		return &run, json.Unmarshal(w.Body.Bytes(), &run)
	}
	readBoard := func() (boardOut, error) {
		req := httptest.NewRequest("GET", "/page/board?workspace=w1", nil)
		req.Header.Set("X-PiCode-Proxy-Secret", "test-relay")
		w := httptest.NewRecorder()
		s.page(s.pageBoard)(w, req)
		var board boardOut
		return board, json.Unmarshal(w.Body.Bytes(), &board)
	}
	runs := make(chan Run, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, err := post("w1", wt)
			if err != nil {
				errs <- err
				return
			}
			runs <- *run
		}()
	}
	wg.Wait()
	close(runs)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	var original string
	for run := range runs {
		if original == "" {
			original = run.ID
		}
		if run.Position != 1 || run.ID != original {
			t.Fatalf("concurrent requests did not share the first run: %+v", run)
		}
	}
	board, err := readBoard()
	if err != nil || len(board.InFlight) != 1 || board.InFlight[0].Land.Is != "landing" {
		t.Fatalf("running Board row: %+v %v", board, err)
	}
	independent, err := post("w2", otherWT)
	if err != nil || independent.Position != 1 {
		t.Fatalf("different repository joined the blocked queue: %+v %v", independent, err)
	}
	wait := func(id string) Run {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/runs/"+id+"?wait=5", nil)
		req.SetPathValue("id", id)
		s.get(w, req)
		var run Run
		if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil || run.State != "done" || run.ExitCode != 0 {
			t.Fatalf("run did not finish: %+v %v", run, err)
		}
		return run
	}
	wait(independent.ID)

	s.mu.Lock()
	var last string
	for _, queue := range s.lands {
		if len(queue) == 1 {
			last = queue[0].ID
		}
	}
	s.mu.Unlock()
	if last == "" || last != original {
		t.Fatal("original repository was not still blocked")
	}
	// Hold readers across queue advancement and the final result update.
	boardRead := make(chan struct{})
	stopReading := make(chan struct{})
	defer close(stopReading)
	go func() {
		defer close(boardRead)
		for {
			select {
			case <-stopReading:
				return
			default:
				if board, err := readBoard(); err == nil && len(board.InFlight) == 1 && board.InFlight[0].Land.Is == "landed" {
					return
				}
			}
		}
	}()
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wait(last)
	awaitLand(t, boardRead)
	for i := 0; i < 2; i++ {
		awaitLand(t, receipts)
	}
}
