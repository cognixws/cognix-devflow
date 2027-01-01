package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// toolRequest is the picode-tools/1 request on stdin (ADR-0240).
type toolRequest struct {
	Protocol    string          `json:"protocol"`
	CallerProof string          `json:"callerProof"`
	Capability  string          `json:"capability"`
	Tool        string          `json:"tool"`
	Arguments   json.RawMessage `json:"arguments"`
	Settings    map[string]any  `json:"settings,omitempty"`
	Context     struct {
		Agent        string `json:"agent"`
		Workspace    string `json:"workspace"`
		WorkDir      string `json:"workDir"`
		ExtensionDir string `json:"extensionDir"`
		DataDir      string `json:"dataDir"`
	} `json:"context"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content           []toolContent  `json:"content"`
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
}

// COGNIX[WS] caps each JSON tool response at 4 MiB.
const maxToolOutput = 4 << 20

// toolWait is how long a tool call waits for a run before answering
// "still running": below the host's 60-second bound on a call.
var toolWait = 40

func cmdToolsExec(stdin io.Reader, stdout io.Writer) error {
	var req toolRequest
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&req); err != nil {
		return writeTool(stdout, toolError("Malformed request: "+err.Error()))
	}
	if req.Protocol == "picode-tools/1" && req.Capability == "review" && req.Tool == "request-review" {
		// The host reads the arguments itself, checks the caller and files
		// the request once the tool answers with this mark.
		return writeTool(stdout, toolResult{Content: []toolContent{}, StructuredContent: map[string]any{"picode/request-review": true}})
	}
	if req.Protocol != "picode-tools/1" || req.Capability != "flow" {
		return writeTool(stdout, toolError("Unknown tool."))
	}
	dir := req.Context.WorkDir
	if dir == "" || !filepath.IsAbs(dir) {
		return writeTool(stdout, toolError("This agent has no working folder, so the Dev flow has nothing to look at."))
	}
	if err := os.Chdir(dir); err != nil {
		return writeTool(stdout, toolError("The agent's folder is gone: "+dir))
	}
	var a map[string]any
	_ = json.Unmarshal(req.Arguments, &a)
	str := func(k string) string { s, _ := a[k].(string); return s }
	boolean := func(k string) bool { b, _ := a[k].(bool); return b }
	switch req.Tool {
	case "status":
		result := local(func(w io.Writer) error { return cmdStatus(nil, w) }, func(w io.Writer) error { return cmdStatus([]string{"--json"}, w) })
		if info, err := readServe(req.Context.DataDir); err == nil && req.CallerProof != "" && !result.IsError {
			if status, err := call(info, "POST", "/runs", startReq{Kind: "status"}, req.CallerProof); err == nil {
				result = describeStatus(result, status)
			}
		}
		return writeTool(stdout, result)
	case "check", "close", "land", "wait":
		return writeTool(stdout, submitRun(req.Context.DataDir, startReq{Kind: req.Tool, proof: req.CallerProof}))
	case "cancel", "next":
		return writeTool(stdout, changeRun(req.Context.DataDir, startReq{Kind: req.Tool, proof: req.CallerProof}))
	case "adr":
		args := []string{}
		if t := str("title"); t != "" {
			args = append(args, "--title="+t)
		}
		args = append(args, str("name"))
		return writeTool(stdout, local(func(w io.Writer) error { return cmdADR(args, w) }, nil))
	case "agents":
		args := []string{}
		if boolean("write") {
			args = append(args, "--write")
		}
		if boolean("force") {
			args = append(args, "--force")
		}
		var structured func(io.Writer) error
		if len(args) == 0 { // a write runs once: no second run for the JSON
			structured = func(w io.Writer) error { return cmdAgents([]string{"--json"}, w) }
		}
		return writeTool(stdout, local(func(w io.Writer) error { return cmdAgents(args, w) }, structured))
	case "guide":
		return writeTool(stdout, local(func(w io.Writer) error { return cmdGuide([]string{str("topic")}, w) }, nil))
	}
	return writeTool(stdout, toolError("Unknown tool "+req.Tool+"."))
}

// local runs a command in this process: text for the agent, JSON beside it.
func local(text func(io.Writer) error, structured func(io.Writer) error) toolResult {
	var b bytes.Buffer
	err := text(&b)
	var ee exitError
	if err != nil && !errors.As(err, &ee) {
		return toolError(err.Error())
	}
	res := toolResult{Content: []toolContent{{Type: "text", Text: strings.TrimSpace(b.String())}}, IsError: err != nil}
	if structured != nil {
		var j bytes.Buffer
		if structured(&j) == nil || j.Len() > 0 {
			var m map[string]any
			if json.Unmarshal(j.Bytes(), &m) == nil {
				res.StructuredContent = m
			}
		}
	}
	return res
}

func readServe(dataDir string) (serveInfo, error) {
	var info serveInfo
	b, err := os.ReadFile(filepath.Join(dataDir, "serve.json"))
	if err != nil {
		return info, err
	}
	err = json.Unmarshal(b, &info)
	return info, err
}

func processDown(kind string) toolResult {
	switch kind {
	case "cancel", "next":
		return toolError("The Dev flow's background process is not running here, so no check or close is running or waiting either. One that was goes on when COGNIX[WS] starts it again.")
	case "wait":
		return toolError("Restore the Dev flow background process and retry Wait with the same run ID.")
	}
	exe, _ := os.Executable()
	return toolError(fmt.Sprintf("The Dev flow's background process is not running here, so it cannot run %s for you. Run it in your shell instead: %s %s", kind, exe, kind))
}

// localProcess is the process's one client to its background process. One
// client for the life of the process reuses its connection instead of
// leaving every call's socket idle in an abandoned client.
var localProcess = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{
	MaxIdleConns:        4,
	MaxIdleConnsPerHost: 2,
	IdleConnTimeout:     30 * time.Second,
}}

func call(info serveInfo, method, path string, body any, proof string) (*Run, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(toolWait+10)*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, "http://127.0.0.1:"+strconv.Itoa(info.Port)+path, rd)
	req.Header.Set("X-Flow-Token", info.Token)
	req.Header.Set("Content-Type", "application/json")
	if proof != "" {
		req.Header.Set(proofHeader, proof)
	}
	resp, err := localProcess.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxToolOutput+1))
		if err != nil {
			return nil, err
		}
		if len(b) > maxToolOutput {
			return nil, fmt.Errorf("Dev flow response exceeded the tool output limit")
		}
		return nil, fmt.Errorf("%s", strings.TrimSpace(string(b)))
	}
	var run Run
	return &run, json.NewDecoder(resp.Body).Decode(&run)
}

func submitRun(dataDir string, request startReq) toolResult {
	info, err := readServe(dataDir)
	if err != nil {
		return processDown(request.Kind)
	}
	path := "/runs"
	if request.Kind != "land" {
		path += "?wait=" + strconv.Itoa(toolWait)
	}
	run, err := call(info, "POST", path, request, request.proof)
	if err != nil {
		return toolError(err.Error())
	}
	result := runResult(run)
	if len(run.Branches) > 0 && result.StructuredContent != nil {
		result.StructuredContent["branches"] = run.Branches
		if run.State == "running" {
			result.Content[0].Text += "\nBatch: " + strings.Join(run.Branches, ", ")
		}
	}
	return run.QueueInfo.describe(result)
}

// changeRun cancels a run or moves it up.
func changeRun(dataDir string, request startReq) toolResult {
	info, err := readServe(dataDir)
	if err != nil {
		return processDown(request.Kind)
	}
	run, err := call(info, "POST", "/runs", request, request.proof)
	if err != nil {
		return toolError(err.Error())
	}
	text := fmt.Sprintf("Cancelled the %s of %s (run %s). It has no result. Checks that had already passed stay valid for the same content.", run.Kind, or(run.Branch, "a detached HEAD"), run.ID)
	if run.Kind == "close" {
		text += " A review it had asked for goes on, and the next close of the same commit reads it."
	}
	if request.Kind == "next" {
		text = strings.TrimSpace(fmt.Sprintf("The %s of %s is now %s in the list (run %s). %s", run.Kind, or(run.Branch, "a detached HEAD"), ordinal(run.Position), run.ID, run.Note))
	}
	return toolResult{Content: []toolContent{{Type: "text", Text: text}}, StructuredContent: map[string]any{"run": run.ID, "state": run.State, "position": run.Position}}
}

// describeStatus adds the daemon's advice for this branch's Next line and the
// checks and closes the caller can cancel or move.
func describeStatus(result toolResult, status *Run) toolResult {
	if status.StatusNext != "" {
		result = withNext(result, status.StatusNext)
	}
	return describeRuns(status.QueueInfo.describe(result), status.Runs)
}

// withNext replaces the status Next line and its JSON value.
func withNext(result toolResult, next string) toolResult {
	if len(result.Content) > 0 {
		text := result.Content[0].Text
		if i := strings.LastIndex(text, "\nNext: "); i >= 0 {
			rest := text[i+len("\nNext: "):]
			if j := strings.IndexByte(rest, '\n'); j >= 0 {
				text = text[:i] + "\nNext: " + next + rest[j:]
			} else {
				text = text[:i] + "\nNext: " + next
			}
			result.Content[0].Text = text
		}
	}
	if result.StructuredContent != nil {
		result.StructuredContent["next"] = next
	}
	return result
}

// runResult renders a run the way the CLI would print it.
func runResult(run *Run) toolResult {
	if run.State == "running" {
		if run.Kind == "land" && run.Now != nil {
			return toolResult{
				Content:           []toolContent{{Type: "text", Text: fmt.Sprintf("Still running: this land's checks run first, and nothing was asked yet (run %s). Stay on the branch until they end. Call wait with run %q.", run.ID, run.ID) + run.Now.line()}},
				StructuredContent: run.pending(),
			}
		}
		if run.Kind == "land" && run.Position > 0 {
			return toolResult{
				Content:           []toolContent{{Type: "text", Text: fmt.Sprintf("Still running: land is queued at position %d (run %s). Call wait with run %q.", run.Position, run.ID, run.ID) + run.Now.line()}},
				StructuredContent: run.pending(),
			}
		}
		if run.waits() {
			return toolResult{
				Content:           []toolContent{{Type: "text", Text: fmt.Sprintf("Waiting: this %s is %s in the list of checks and closes (run %s). Call wait with run %q to keep waiting; do other work meanwhile.", run.Kind, ordinal(run.Position), run.ID, run.ID)}},
				StructuredContent: run.pending(),
			}
		}
		return toolResult{
			Content:           []toolContent{{Type: "text", Text: fmt.Sprintf("Still running %s (run %s, asked for %s ago). Call wait with run %q to keep waiting; do other work meanwhile.", run.Kind, run.ID, time.Since(run.StartedAt).Round(time.Second), run.ID) + run.Now.line()}},
			StructuredContent: run.pending(),
		}
	}
	if run.State == "cancelled" {
		res := toolError(fmt.Sprintf("Cancelled by %s. This %s (run %s) has no result. Start it again if you still need it.", run.cancelledBy(), run.Kind, run.ID))
		res.StructuredContent = map[string]any{"run": run.ID, "state": run.State, "cancelledBy": run.cancelledBy()}
		return res
	}
	if run.State == "interrupted" {
		if run.Kind == "land" {
			return toolError("Run " + run.ID + " was cut short by a restart, but the land may have gone on. Look at the main branch first, then land again only if the change is not there.")
		}
		return toolError("Run " + run.ID + " was cut short by a restart; start it again.")
	}
	var b bytes.Buffer
	switch run.Kind {
	case "check":
		var out checkResultOut
		if json.Unmarshal(run.Result, &out) == nil {
			if len(out.Plan) == 0 {
				fmt.Fprintf(&b, "No checks to run: %s\n", strings.Join(out.Why, "; "))
			}
			printChecks(&b, out.Checks)
		}
	case "close":
		var out closeOut
		if json.Unmarshal(run.Result, &out) == nil {
			finishClose(&b, out, false, 0)
		}
	case "land":
		var out landOut
		if json.Unmarshal(run.Result, &out) == nil {
			emitLand(&b, false, out, 0)
		}
	}
	text := strings.TrimSpace(b.String())
	if text == "" {
		text = strings.TrimSpace(run.Stderr)
	}
	var m map[string]any
	_ = json.Unmarshal(run.Result, &m)
	if m == nil {
		m = map[string]any{}
	}
	m["run"] = run.ID
	if run.ReceiptError != "" {
		text += "\n" + run.ReceiptError
		m["receiptError"] = run.ReceiptError
	}
	return toolResult{Content: []toolContent{{Type: "text", Text: text}}, StructuredContent: m, IsError: run.ExitCode != 0}
}

// pending is what a tool answers, beside its text, of a run that has not ended.
func (run *Run) pending() map[string]any {
	m := map[string]any{"run": run.ID, "state": run.State}
	if run.Position > 0 {
		m["position"] = run.Position
	}
	if run.Now != nil {
		m["now"] = run.Now
	}
	return m
}

func toolError(msg string) toolResult {
	return toolResult{Content: []toolContent{{Type: "text", Text: msg}}, IsError: true}
}

func writeTool(w io.Writer, r toolResult) error {
	if r.Content == nil {
		r.Content = []toolContent{}
	}
	return json.NewEncoder(w).Encode(r)
}
