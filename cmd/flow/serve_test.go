package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// TestMain lets the server's child runs reuse the test binary as the CLI.
func TestMain(m *testing.M) {
	if os.Getenv("FLOW_TEST_AS_CLI") == "1" {
		if d, err := time.ParseDuration(os.Getenv("FLOW_TEST_PATIENCE")); err == nil {
			hostapi.Patience, hostapi.Pause, reviewPause = d, 10*time.Millisecond, 20*time.Millisecond
		}
		if d, err := time.ParseDuration(os.Getenv("FLOW_TEST_PAUSE")); err == nil {
			hostapi.Pause = d
		}
		if d, err := time.ParseDuration(os.Getenv("FLOW_TEST_REVIEW_LIMIT")); err == nil {
			reviewLimit = d
		}
		os.Exit(runMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	hostapi.Patience, hostapi.Pause = 200*time.Millisecond, 10*time.Millisecond
	os.Exit(m.Run())
}

func toolCall(t *testing.T, data, dir, tool string, args map[string]any) toolResult {
	t.Helper()
	return toolCallAs(t, data, dir, "a1", tool, args)
}

func toolCallAs(t *testing.T, data, dir, agent, tool string, args map[string]any) toolResult {
	t.Helper()
	proof := issueProof(startReq{Kind: tool, Agent: agent, Workspace: "w1", WorkDir: dir, RequestID: randHex(16)}, args)
	req := map[string]any{"callerProof": proof, "protocol": "picode-tools/1", "requestId": randHex(16), "capability": "flow", "tool": tool, "arguments": args,
		"context": map[string]any{"agent": agent, "workspace": "w1", "workDir": dir, "dataDir": data}}
	in, _ := json.Marshal(req)
	old, _ := os.Getwd()
	defer os.Chdir(old)
	var out bytes.Buffer
	if err := cmdToolsExec(bytes.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var res toolResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("%s", out.String())
	}
	return res
}

func TestToolsThroughTheProcess(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	dir := repo(t)
	git(t, dir, "switch", "-qc", "feat/tools")
	write(t, dir, map[string]string{"src/a.go": "package a\n"})
	git(t, dir, "add", "src/a.go")
	git(t, dir, "commit", "-qm", "a")
	receipt := make(chan struct{})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/tool-caller/verify":
			verifyProof(w, r)
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}}})
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": []hostapi.WorkStream{{WorkspaceID: "w1", Branch: "feat/tools", AgentID: "a1"}}})
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, map[string]bool{"found": true, "trusted": true})
		case "/api/ext/v1/messages":
			close(receipt)
			w.WriteHeader(http.StatusNoContent)
		case "/api/ext/v1/settings":
			writeJSON(w, map[string]any{"values": map[string]any{}})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")

	data := t.TempDir()

	// Without the process, long tools say how to run them in a shell.
	if r := toolCall(t, data, dir, "check", map[string]any{}); !r.IsError || !strings.Contains(r.Content[0].Text, "not running") {
		t.Fatalf("down: %+v", r)
	}
	go cmdServe([]string{"--port=0", "--data=" + data}, &bytes.Buffer{})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(data, "serve.json")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("serve did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	r := toolCall(t, data, dir, "check", map[string]any{})
	if r.IsError || !strings.Contains(r.Content[0].Text, "✓ unit") {
		t.Fatalf("check: %+v", r)
	}
	checkID, ok := r.StructuredContent["run"].(string)
	if !ok || checkID == "" {
		t.Fatal("Check returned no run ID", r)
	}
	info, err := readServe(data)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/runs": http.StatusMethodNotAllowed, "/runs/" + checkID: http.StatusNotFound} {
		req, err := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", info.Port, path), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Flow-Token", info.Token)
		resp, err := localProcess.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != want || bytes.Contains(body, []byte(checkID)) {
			t.Errorf("queue token alone on %s: HTTP %d, want %d without run data, err %v", path, resp.StatusCode, want, err)
		}
	}
	if r := toolCallAs(t, data, dir, "another", "wait", map[string]any{"run": checkID}); !r.IsError || r.Content[0].Text != "not found" {
		t.Errorf("other agent read Check: %+v", r)
	}
	if r := toolCall(t, data, dir, "wait", map[string]any{"run": checkID}); r.IsError || !strings.Contains(r.Content[0].Text, "✓ unit") {
		t.Errorf("requester could not read Check: %+v", r)
	}
	r = toolCall(t, data, dir, "close", map[string]any{})
	if r.IsError || !strings.Contains(r.Content[0].Text, "no handoff note") || r.StructuredContent["run"] == nil {
		t.Fatalf("close: %+v", r)
	}
	st := toolCall(t, data, dir, "status", map[string]any{})
	if st.IsError || st.StructuredContent["branch"] != "feat/tools" || !strings.Contains(st.Content[0].Text, "Next:") {
		t.Fatalf("status: %+v", st)
	}
	if d := toolCall(t, data, dir, "debt", map[string]any{"topic": "cart", "text": "Refunds keep the payment id"}); !d.IsError {
		t.Fatalf("the debt tool is gone: %+v", d)
	}
	write(t, dir, map[string]string{"notes.txt": "not committed"})
	g := toolCall(t, data, dir, "guide", map[string]any{"topic": "handoff-note"})
	if g.IsError || !strings.Contains(g.Content[0].Text, "# Handoff note") {
		t.Fatalf("guide: %+v", g)
	}
	l := toolCall(t, data, dir, "land", map[string]any{})
	id, _ := l.StructuredContent["run"].(string)
	if l.IsError || id == "" || l.StructuredContent["position"] != float64(1) {
		t.Fatalf("land admission: %+v", l)
	}
	l = toolCall(t, data, dir, "wait", map[string]any{"run": id})
	if !l.IsError || !strings.Contains(l.Content[0].Text, "uncommitted") {
		t.Fatalf("land with a file uncommitted: %+v", l)
	}
	awaitLand(t, receipt)
}

func TestStillRunningAnswersWithTheRun(t *testing.T) {
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/tool-caller/verify":
			verifyProof(w, r)
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, hostapi.Project{Found: true, Trusted: true})
		case "/api/ext/v1/settings":
			writeJSON(w, map[string]any{"values": map[string]any{}})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	old := toolWait
	toolWait = 1
	defer func() { toolWait = old }()
	dir := repo(t)
	write(t, dir, map[string]string{".picode.json": strings.Replace(contractFile, `echo unit >> runs.log; test ! -f src/fail`, `sleep 3`, 1)})
	git(t, dir, "add", ".picode.json")
	git(t, dir, "commit", "-qm", "slow")
	git(t, dir, "switch", "-qc", "feat/slow")
	write(t, dir, map[string]string{"src/a.go": "x"})
	git(t, dir, "add", "src/a.go")
	git(t, dir, "commit", "-qm", "a")
	data := t.TempDir()
	go cmdServe([]string{"--port=0", "--data=" + data}, &bytes.Buffer{})
	for i := 0; i < 250; i++ {
		if _, err := os.Stat(filepath.Join(data, "serve.json")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	r := toolCall(t, data, dir, "check", map[string]any{})
	id, _ := r.StructuredContent["run"].(string)
	if r.IsError || id == "" || !strings.Contains(r.Content[0].Text, "Still running") {
		t.Fatalf("%+v", r)
	}
	if got := toolCallAs(t, data, dir, "other", "check", map[string]any{}); !got.IsError || got.StructuredContent["run"] != nil {
		t.Errorf("another agent joined pending Check: %+v", got)
	}
	toolWait = 10
	r = toolCall(t, data, dir, "wait", map[string]any{"run": id})
	if r.IsError || !strings.Contains(r.Content[0].Text, "✓ unit") {
		t.Fatalf("wait: %+v", r)
	}
}
