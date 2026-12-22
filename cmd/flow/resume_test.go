package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// app is COGNIX[WS] as a run sees it. It outlives the Dev flow process.
type app struct {
	*httptest.Server
	mu      sync.Mutex
	dir     string
	digest  string
	verdict string // "" while the review runs
	asked   []string
	reads   int
	down    func(path string) bool // the app does not answer
}

func (a *app) set(change func()) { a.mu.Lock(); defer a.mu.Unlock(); change() }

func newApp(t *testing.T, dir, section string) *app {
	a := &app{dir: dir, digest: "known", verdict: "PASS"}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		record := func(head string) map[string]any {
			out := map[string]any{"id": "review_" + strconv.Itoa(len(a.asked)), "revision": head, "provider": "review", "state": "running",
				"subject": map[string]string{"kind": "git", "ref": git(t, a.dir, "branch", "--show-current"), "version": git(t, a.dir, "rev-parse", "main") + ".." + head}}
			if a.verdict != "" {
				out["state"], out["verdict"] = "done", a.verdict
			}
			return map[string]any{"run": out}
		}
		switch path := strings.TrimPrefix(r.URL.Path, "/api/ext/v1/"); {
		case a.down != nil && a.down(path):
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
		case path == "tool-caller/verify":
			verifyProof(w, r)
		case path == "workspaces/w1/project":
			writeJSON(w, hostapi.Project{Found: true, Trusted: true, Digest: a.digest, Section: json.RawMessage(section)})
		case path == "workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: a.dir, ExtensionOn: true}}})
		case path == "agents":
			writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "a1", WorkDir: a.dir}}})
		case path == "checks":
			writeJSON(w, map[string]any{"providers": []string{"review"}})
		case path == "checks/review/runs":
			var body struct{ Revision string }
			json.NewDecoder(r.Body).Decode(&body)
			a.asked = append(a.asked, body.Revision)
			w.WriteHeader(201)
			writeJSON(w, record(body.Revision))
		case path == "checks/review/runs/review_"+strconv.Itoa(len(a.asked)):
			a.reads++
			writeJSON(w, record(a.asked[len(a.asked)-1]))
		default:
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(a.Close)
	return a
}

// process is one life of `flow serve`.
type process struct {
	*exec.Cmd
	info serveInfo
}

func startProcess(t *testing.T, a *app, data string, args ...string) *process {
	t.Helper()
	os.Remove(filepath.Join(data, "serve.json"))
	exe, _ := os.Executable()
	p := &process{Cmd: exec.Command(exe, append([]string{"serve", "--port=0", "--data=" + data}, args...)...)}
	p.Env = append(os.Environ(), "FLOW_TEST_AS_CLI=1", "PICODE_URL="+a.URL, "PICODE_EXT_TOKEN=test", "PICODE_GATE_DIR="+data, "PICODE_CA_FILE=")
	p.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-p.Process.Pid, syscall.SIGKILL); p.Wait() })
	eventually(t, "serve starts", func() bool {
		info, err := readServe(data)
		p.info = info
		return err == nil
	})
	return p
}

// end stops the process. The app signals the whole group at once; when the app
// itself dies, or the computer runs out of memory, the process is hit alone.
func (p *process) end(t *testing.T, sig syscall.Signal, alone bool) {
	t.Helper()
	pid := -p.Process.Pid
	if alone {
		pid = p.Process.Pid
	}
	syscall.Kill(pid, sig)
	started := time.Now()
	p.Wait()
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("stopping took %s: the app kills it after 5 s", took)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("never: " + what)
		}
	}
}

func (p *process) ask(t *testing.T, kind, dir string, args map[string]any) *Run {
	t.Helper()
	path := "/runs"
	if kind == "wait" {
		path += "?wait=30"
	}
	run, err := call(p.info, "POST", path, startReq{Kind: kind}, issueProof(startReq{Kind: kind, Agent: "a1", Workspace: "w1", WorkDir: dir, RequestID: randHex(8)}, args))
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func entries(path string) []string {
	b, _ := os.ReadFile(path)
	return strings.Fields(string(b))
}

func alive(path string) bool {
	for _, l := range entries(path) {
		if pid, err := strconv.Atoi(l); err == nil && syscall.Kill(pid, 0) == nil {
			return true
		}
	}
	return false
}

// A restart does not cost a check or a close: the run goes on under its ID.
//
//	at the restart                      | after it
//	a check runs                        | stopped, run again; passed ones reused
//	waits for a slot                    | keeps its place
//	the review runs                     | the same review is read
//	the review ended meanwhile          | its verdict counts
//	HEAD moved meanwhile                | the new commit is checked and reviewed
//	the contract changed meanwhile      | the close refuses
//	the process was killed              | its checks end by themselves
func TestRunsGoOnAfterARestart(t *testing.T) {
	// slow records its shell and waits for the file "go".
	setup := func(t *testing.T) (dir, out, data string, a *app) {
		out, data = t.TempDir(), t.TempDir()
		slow := fmt.Sprintf(`echo $$ >> %[1]s/slow; while [ ! -e %[1]s/go ]; do sleep 0.02; done && rm -f %[1]s/pid`, out)
		section := fmt.Sprintf(`{"flow":1,"full":"true","checks":{"fast":{"run":%q,"when":["change"]},"slow":{"run":%q,"when":["change"]}},"review":{"provider":"review","on":"close","require":"PASS"}}`, "echo x >> "+out+"/fast", slow)
		dir = repo(t)
		write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + section + `}}`})
		git(t, dir, "commit", "-qam", "contract")
		git(t, dir, "switch", "-qc", "feature")
		write(t, dir, map[string]string{"change": "test"})
		git(t, dir, "add", "change")
		git(t, dir, "commit", "-qm", "change")
		return dir, out, data, newApp(t, dir, section)
	}
	finish := func(t *testing.T, p *process, id, dir string, code int) closeOut {
		t.Helper()
		run := p.ask(t, "wait", dir, map[string]any{"run": id})
		var out closeOut
		if run.ID != id || run.State != "done" || run.ExitCode != code || json.Unmarshal(run.Result, &out) != nil {
			t.Fatalf("want exit %d: %+v\n%s", code, run, run.Result)
		}
		return out
	}

	for _, tc := range []struct {
		name  string
		sig   syscall.Signal
		alone bool
	}{{"while a check runs", syscall.SIGTERM, false}, {"told alone while a check runs", syscall.SIGTERM, true}, {"killed while a check runs", syscall.SIGKILL, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, out, data, a := setup(t)
			p := startProcess(t, a, data)
			run := p.ask(t, "close", dir, nil)
			eventually(t, "slow starts", func() bool { return len(entries(out+"/slow")) == 1 })
			p.end(t, tc.sig, tc.alone)
			if tc.sig == syscall.SIGTERM && alive(out+"/slow") {
				t.Fatal("the check outlived the process")
			}
			eventually(t, "the check ends", func() bool { return !alive(out + "/slow") })
			p = startProcess(t, a, data)
			eventually(t, "slow starts again", func() bool { return len(entries(out+"/slow")) == 2 })
			// Whoever asks again meets the same run.
			if again := p.ask(t, "close", dir, nil); again.ID != run.ID || again.State != "running" {
				t.Fatalf("a second close started: %+v", again)
			}
			write(t, out, map[string]string{"go": ""})
			got := finish(t, p, run.ID, dir, 0)
			if !got.OK || got.Review.Verdict != "PASS" || len(entries(out+"/fast")) != 1 || len(entries(out+"/slow")) != 2 || len(a.asked) != 1 {
				t.Fatalf("%+v, fast %v, slow %v, %d reviews", got, entries(out+"/fast"), entries(out+"/slow"), len(a.asked))
			}
			b, _ := os.ReadFile(filepath.Join(data, "runs", run.ID+".json"))
			if strings.Contains(string(b), `"resume"`) || !strings.Contains(string(b), `"done"`) {
				t.Fatalf("a finished run keeps its resume state: %s", b)
			}
		})
	}

	t.Run("while runs wait for a slot", func(t *testing.T) {
		t.Parallel()
		dir, out, data, a := setup(t)
		p := startProcess(t, a, data, "--parallel=1")
		first := p.ask(t, "close", dir, nil)
		eventually(t, "slow starts", func() bool { return len(entries(out+"/slow")) == 1 })
		second := p.ask(t, "check", dir, map[string]any{"only": "fast"})
		p.end(t, syscall.SIGTERM, false)
		if n := len(entries(out + "/slow")); n != 1 {
			t.Fatalf("a waiting run started while the process was stopping (%d)", n)
		}
		p = startProcess(t, a, data, "--parallel=1")
		eventually(t, "the first goes first", func() bool { return len(entries(out+"/slow")) == 2 })
		write(t, out, map[string]string{"go": ""})
		finish(t, p, first.ID, dir, 0)
		if run := p.ask(t, "wait", dir, map[string]any{"run": second.ID}); run.State != "done" || run.ExitCode != 0 {
			t.Fatalf("%+v", run)
		}
	})

	for _, tc := range []struct {
		name    string
		away    func(t *testing.T, a *app, dir string)
		code    int
		verdict string
		asked   int
		message string
	}{
		{"while the review runs", func(*testing.T, *app, string) {}, 0, "PASS", 1, ""},
		{"and the review ended meanwhile", func(t *testing.T, a *app, dir string) { a.set(func() { a.verdict = "FIX" }) }, 1, "FIX", 1, "Review returned FIX."},
		{"and HEAD moved meanwhile", func(t *testing.T, a *app, dir string) { git(t, dir, "commit", "--allow-empty", "-qm", "next") }, 0, "PASS", 2, ""},
		{"and the contract changed meanwhile", func(t *testing.T, a *app, dir string) { a.set(func() { a.digest = "other" }) }, 1, "", 1, "The trusted project changed while Close was waiting. Close again."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, out, data, a := setup(t)
			write(t, out, map[string]string{"go": ""})
			a.set(func() { a.verdict = "" })
			p := startProcess(t, a, data)
			run := p.ask(t, "close", dir, nil)
			eventually(t, "the review is read", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.reads > 0 })
			p.end(t, syscall.SIGTERM, false)
			tc.away(t, a, dir)
			p = startProcess(t, a, data)
			if tc.name != "and the review ended meanwhile" {
				a.set(func() { a.reads = 0 })
				if tc.message == "" {
					eventually(t, "the review is read again", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.reads > 0 })
				}
				a.set(func() { a.verdict = "PASS" })
			}
			got := finish(t, p, run.ID, dir, tc.code)
			last := ""
			if n := len(got.Findings); n > 0 {
				last = got.Findings[n-1].Message
			}
			verdict := ""
			if got.Review != nil {
				verdict = got.Review.Verdict
			}
			if fast, slow := len(entries(out+"/fast")), len(entries(out+"/slow")); fast != 1 || slow != 1 {
				t.Fatalf("the checks that passed ran again: fast %d, slow %d", fast, slow)
			}
			if len(a.asked) != tc.asked || verdict != tc.verdict || !strings.HasPrefix(last, tc.message) {
				t.Fatalf("%d reviews, verdict %q, said %q", len(a.asked), verdict, last)
			}
			if head := git(t, dir, "rev-parse", "HEAD"); tc.code == 0 && (got.Head != head || a.asked[tc.asked-1] != head) {
				t.Fatalf("closed %s, reviewed %v, HEAD is %s", got.Head, a.asked, head)
			}
		})
	}
}

// Which runs go on is decided from their files alone.
func TestLoadDecidesWhatGoesOn(t *testing.T) {
	now := time.Now().UTC()
	ready := func() *resume { return &resume{Project: &hostapi.Project{Found: true, Trusted: true, Digest: "d"}} }
	for _, tc := range []struct {
		name  string
		run   Run
		state string
		goes  bool
	}{
		{"close", Run{Kind: "close", State: "running", StartedAt: now, Agent: "a1", resume: ready()}, "running", true},
		{"check", Run{Kind: "check", State: "running", StartedAt: now, Agent: "a1", resume: ready()}, "running", true},
		{"a person's close", Run{Kind: "close", State: "running", StartedAt: now, resume: &resume{Person: true}}, "running", true},
		{"second restart", Run{Kind: "close", State: "running", StartedAt: now, resume: &resume{Times: resumeTimes - 1}}, "running", true},
		{"one restart too many", Run{Kind: "close", State: "running", StartedAt: now, resume: &resume{Times: resumeTimes}}, "interrupted", false},
		{"forgotten", Run{Kind: "close", State: "running", StartedAt: now.Add(-resumeAge - time.Minute), resume: ready()}, "interrupted", false},
		{"from an earlier version", Run{Kind: "close", State: "running", StartedAt: now}, "interrupted", false},
		{"land", Run{Kind: "land", State: "running", Position: 2, StartedAt: now}, "interrupted", false},
		{"land with a forged state", Run{Kind: "land", State: "running", StartedAt: now, resume: ready()}, "interrupted", false},
		{"finished", Run{Kind: "close", State: "done", StartedAt: now}, "done", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &server{data: t.TempDir(), runs: map[string]*Run{}}
			tc.run.ID = "r1"
			times := 0
			if tc.run.resume != nil {
				times = tc.run.resume.Times
			}
			s.save(&tc.run)
			cut := s.load()
			got := s.runs["r1"]
			if got.State != tc.state || (len(cut) == 1) != tc.goes || got.Position != 0 || (got.EndedAt != nil) != (tc.state == "interrupted") {
				t.Fatalf("%+v, %d go on", got, len(cut))
			}
			if tc.goes && (got.resume.Times != times+1 || got.person != tc.run.resume.Person) {
				t.Fatalf("%+v %+v", got, got.resume)
			}
			// The file says the same, and no answer carries the state.
			b, _ := os.ReadFile(filepath.Join(s.runDir(), "r1.json"))
			if stored, ok := readRun(b); !ok || stored.State != tc.state || (stored.resume != nil) != tc.goes {
				t.Fatalf("%s", b)
			}
			if b, _ := json.Marshal(got); strings.Contains(string(b), "resume") {
				t.Fatalf("the answer shows it: %s", b)
			}
		})
	}
	// A contract that went through a run's file is still the same contract.
	for _, section := range []json.RawMessage{json.RawMessage(`{ "full": "a && b", "x": "<é>" }`), json.RawMessage(`null`), nil} {
		p := hostapi.Project{Found: true, Section: section}
		s := &server{data: t.TempDir(), runs: map[string]*Run{}}
		s.save(&Run{ID: "r", Kind: "close", State: "running", StartedAt: now, resume: &resume{Project: &p}})
		cut := s.load()
		if other := (hostapi.Project{Found: true, Section: json.RawMessage(`{"full":"other"}`)}); len(cut) != 1 || !sameProject(*cut[0].resume.Project, p) || sameProject(*cut[0].resume.Project, other) {
			t.Fatalf("%q came back different: %+v", section, cut)
		}
	}
}

// The app can be away for a moment while this process keeps running, as when
// it changes its address. A close waits and goes on, and says so when the app
// does not come back.
func TestCloseWaitsForTheApp(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_CA_FILE", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		path   string // what the app does not answer
		misses int    // how many times; 0 for good
		person bool
		code   int
		asked  int
	}{
		{"before the checks", "workspaces/w1/project", 3, false, 0, 1},
		{"before asking for the review", "agents", 3, false, 0, 1},
		{"while the review runs", "checks/review/runs/review_1", 3, false, 0, 1},
		{"a person's close", "checks/review/runs/review_1", 3, true, 0, 1},
		{"for good, before the checks", "workspaces/w1/project", 0, false, 1, 0},
		{"for good, before asking for the review", "workspaces", 0, false, 1, 0},
		{"for good, at the providers", "checks", 0, false, 1, 0},
		{"for good, while the review runs", "checks/review/runs/review_1", 0, false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := reviewBranch(t, reviewSection)
			a := newApp(t, dir, reviewSection)
			var missed atomic.Int32
			a.down = func(path string) bool {
				if path != tc.path || tc.misses > 0 && int(missed.Load()) == tc.misses {
					return false
				}
				missed.Add(1)
				return true
			}
			t.Setenv("PICODE_URL", a.URL)
			t.Setenv("PICODE_GATE_DIR", t.TempDir())
			req := startReq{Kind: "close", Agent: "a1", WorkDir: dir, Workspace: "w1", RequestID: "signed"}
			if tc.person {
				req.Agent, req.RequestID, req.person = "", "", true
			}
			run := Run{Kind: "close", WorkDir: dir, Workspace: "w1", Agent: req.Agent, Branch: "feature"}
			(&server{exe: exe}).runCommand(&run, req)
			said := run.Stderr + string(run.Result)
			if run.ExitCode != tc.code || len(a.asked) != tc.asked || missed.Load() < 3 {
				t.Fatalf("exit %d, %d reviews, %d misses: %s", run.ExitCode, len(a.asked), missed.Load(), said)
			}
			if (tc.code == 1) != strings.Contains(said, "COGNIX[WS] did not answer for") {
				t.Fatalf("said %s", said)
			}
		})
	}
}

// Nothing starts in a process that is stopping. That holds for a land too: it
// runs in the process itself, and half of one would be lost.
func TestNothingStartsWhileStopping(t *testing.T) {
	for _, kind := range []string{"land", "close"} {
		s := &server{data: t.TempDir(), sem: make(chan struct{}, 1), runs: map[string]*Run{}, done: map[string]chan struct{}{}, stop: make(chan struct{})}
		run := &Run{ID: "r1", Kind: kind, State: "running", StartedAt: time.Now()}
		s.runs["r1"] = run
		s.save(run)
		s.stopRuns()
		s.execute(run, make(chan struct{}), nil, startReq{Kind: kind}, func(*Run, startReq) { t.Errorf("a %s started", kind) })
		b, _ := os.ReadFile(filepath.Join(s.runDir(), "r1.json"))
		if stored, ok := readRun(b); !ok || stored.State != "running" || len(s.sem) != 0 {
			t.Errorf("%s: %s", kind, b)
		}
		if cut, err := s.runChild(exec.Command("/bin/false")); !cut || err != nil {
			t.Errorf("a command started: %v %v", cut, err)
		}
	}
}

// Runs keep the order they were asked for in, whatever order their files
// have, and a run asked for once is run once.
func TestRunsKeepTheirPlace(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	out := t.TempDir()
	exe := filepath.Join(out, "flow")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nbasename \"$PWD\" >> "+out+"/order\necho '{}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &server{data: t.TempDir(), exe: exe, sem: make(chan struct{}, 1), runs: map[string]*Run{}, done: map[string]chan struct{}{}, stop: make(chan struct{})}
	const n = 12
	var want []string
	for i := range n {
		dir := filepath.Join(out, fmt.Sprintf("tree-%02d", i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		want = append(want, filepath.Base(dir))
		s.save(&Run{ID: fmt.Sprintf("r%02d", (i*7)%n), Kind: "check", WorkDir: dir, State: "running", StartedAt: time.Now().Add(time.Duration(i-n) * time.Second), resume: &resume{}})
	}
	s.goOn(s.load())
	// One asked for after the restart comes last.
	late := filepath.Join(out, "tree-late")
	if err := os.Mkdir(late, 0o755); err != nil {
		t.Fatal(err)
	}
	s.startRun(startReq{Kind: "check", WorkDir: late})
	want = append(want, "tree-late")
	eventually(t, "all end", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.done) == 0 })
	if got := entries(out + "/order"); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("ran %v", got)
	}
}
