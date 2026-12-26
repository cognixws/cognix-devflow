package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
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

	"github.com/cognixws/cognix-devflow/internal/group"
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
	fail    int                    // answer 500 to this many reads
	old     map[string]string      // verdicts of earlier reviews
	down    func(path string) bool // the app does not answer
	streams []hostapi.WorkStream   // beside a1's
	hold    chan struct{}          // a review asked for is not answered before this closes
	env     []string               // more for the process
	// settings answers what the person chose; nil: nothing
	settings func(w http.ResponseWriter)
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
		case path == "settings":
			answer := a.settings
			if answer == nil {
				answer = func(w http.ResponseWriter) { writeJSON(w, map[string]any{"values": map[string]any{}}) }
			}
			a.mu.Unlock()
			answer(w)
			a.mu.Lock()
		case path == "workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: a.dir, ExtensionOn: true}}})
		case path == "heavy-work":
			w.WriteHeader(204)
		case path == "work/streams":
			writeJSON(w, map[string]any{"streams": append([]hostapi.WorkStream{{WorkspaceID: "w1", Branch: "feature", AgentID: "a1", AgentName: "Leticia"}}, a.streams...)})
		case path == "me":
			writeJSON(w, hostapi.Identity{APIVersion: 41})
		case path == "agents":
			writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "a1", WorkDir: a.dir}}})
		case path == "checks":
			writeJSON(w, map[string]any{"providers": []string{"review"}})
		case path == "checks/review/runs":
			var body struct{ Revision string }
			json.NewDecoder(r.Body).Decode(&body)
			a.asked = append(a.asked, body.Revision)
			if hold := a.hold; hold != nil {
				a.mu.Unlock()
				<-hold
				a.mu.Lock()
			}
			w.WriteHeader(201)
			writeJSON(w, record(body.Revision))
		case strings.HasPrefix(path, "checks/review/runs/") && a.fail > 0:
			a.fail--
			w.WriteHeader(500)
			writeJSON(w, map[string]string{"error": "database is locked"})
		case a.old[strings.TrimPrefix(path, "checks/review/runs/")] != "":
			id := strings.TrimPrefix(path, "checks/review/runs/")
			n, _ := strconv.Atoi(strings.TrimPrefix(id, "review_"))
			out := record(a.asked[n-1])
			out["run"].(map[string]any)["id"], out["run"].(map[string]any)["state"], out["run"].(map[string]any)["verdict"] = id, "done", a.old[id]
			writeJSON(w, out)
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
	p.Env = append(os.Environ(), "FLOW_TEST_AS_CLI=1", "PICODE_EXT_PROXY_SECRET=page", "PICODE_URL="+a.URL, "PICODE_EXT_TOKEN=test", "PICODE_GATE_DIR="+data, "PICODE_CA_FILE=")
	p.Env = append(p.Env, a.env...)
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
// itself dies, or the computer runs out of memory, the process is hit alone. It
// waits for the end, however busy the computer is: that the time a stop is
// given fits the app's 5 seconds is TestAStopFitsTheAppsLimit.
func (p *process) end(t *testing.T, sig syscall.Signal, alone bool) {
	t.Helper()
	pid := -p.Process.Pid
	if alone {
		pid = p.Process.Pid
	}
	syscall.Kill(pid, sig)
	ended := make(chan struct{})
	go func() { p.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(time.Minute):
		t.Fatal("the process does not end")
	}
}

func TestAStopFitsTheAppsLimit(t *testing.T) {
	if group.Grace+500*time.Millisecond >= stopWait || stopWait >= 5*time.Second {
		t.Fatalf("a check has %s and a stop %s, and the app kills after 5 s", group.Grace, stopWait)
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
	run, err := p.askAs("a1", kind, dir, args)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (p *process) askAs(agent, kind, dir string, args map[string]any) (*Run, error) {
	path := "/runs"
	if kind == "wait" {
		path += "?wait=30"
	}
	return call(p.info, "POST", path, startReq{Kind: kind}, issueProof(startReq{Kind: kind, Agent: agent, Workspace: "w1", WorkDir: dir, RequestID: randHex(8)}, args))
}

// person posts what the person does on the page.
func (p *process) person(t *testing.T, path string, body map[string]string) (int, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d%s?workspace=w1", p.info.Port, path), strings.NewReader(string(b)))
	req.Header.Set("X-PiCode-Proxy-Secret", "page")
	req.Header.Set("X-PiCode-Person", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func entries(path string) []string {
	b, _ := os.ReadFile(path)
	return strings.Fields(string(b))
}

func entriesOf(dir string) (names []string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func alive(path string) bool {
	for _, l := range entries(path) {
		if pid, err := strconv.Atoi(l); err == nil && syscall.Kill(pid, 0) == nil {
			return true
		}
	}
	return false
}

// A check that ignores the stop is the slowest one: killed after its grace, and
// all of it still inside the app's 5 seconds. When it is not, the test says when
// each process ended.
func TestASlowStopFitsTheAppsLimit(t *testing.T) {
	out, data := t.TempDir(), t.TempDir()
	section := fmt.Sprintf(`{"flow":1,"full":"true","checks":{"slow":{"run":%q,"when":["change"]}}}`, fmt.Sprintf(`trap '' TERM; echo $$ > %[1]s/slow; while [ -d %[1]s ]; do sleep 0.05; done`, out))
	dir := branch(t, section, nil)
	p := startProcess(t, newApp(t, dir, section), data)
	p.ask(t, "close", dir, nil)
	eventually(t, "slow starts", func() bool { return len(entries(out+"/slow")) == 1 })
	left, _ := filepath.Glob(filepath.Join(data, "running", "*.json"))
	var r struct{ Owner struct{ PID int } }
	if len(left) != 1 {
		t.Fatalf("records %v", left)
	}
	b, _ := os.ReadFile(left[0])
	json.Unmarshal(b, &r)
	check, _ := strconv.Atoi(entries(out + "/slow")[0])

	started := time.Now()
	syscall.Kill(-p.Process.Pid, syscall.SIGTERM)
	go p.Wait()
	steps, waits := "", map[string]int{"the check": check, "its command": r.Owner.PID, "the background process": p.Process.Pid}
	for len(waits) > 0 && time.Since(started) < time.Minute {
		for name, pid := range waits {
			if syscall.Kill(pid, 0) != nil {
				steps += fmt.Sprintf("\n%s ended after %s", name, time.Since(started).Round(time.Millisecond))
				delete(waits, name)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if took := time.Since(started); took > 5*time.Second || took < group.Grace {
		t.Fatalf("the stop took %s:%s", took.Round(time.Millisecond), steps)
	}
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
//	the check ignores the stop          | killed before the process ends
//	its own command was killed too      | the next start ends the check first
//	the check answers a stop with a pass | it is not a pass, whoever stopped it
//	generated files are made            | made again, half made ones too
//
// The old copy of a check and the new one never run at once.
func TestRunsGoOnAfterARestart(t *testing.T) {
	// slow records its shell and waits for the file "go".
	setup := func(t *testing.T, before string) (dir, out, data string, a *app) {
		out, data = t.TempDir(), t.TempDir()
		// "where" comes first: the tests stop the process as soon as they see "slow".
		slow := before + fmt.Sprintf(`for p in $(cat %[1]s/slow 2>/dev/null); do kill -0 $p 2>/dev/null && echo $p >> %[1]s/overlap; done; cat /proc/$$/cgroup >> %[1]s/where 2>/dev/null; echo $$ >> %[1]s/slow; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done && rm -f %[1]s/pid`, out)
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

	stubborn, agrees := "trap '' TERM; ", "trap 'exit 0' TERM; "
	for _, tc := range []struct {
		name   string
		sig    syscall.Signal
		alone  bool
		before string
	}{
		{"while a check runs", syscall.SIGTERM, false, ""},
		{"told alone while a check runs", syscall.SIGTERM, true, ""},
		{"killed while a check runs", syscall.SIGKILL, true, ""},
		{"killed, and started again later", syscall.SIGKILL, true, ""},
		{"while a check that ignores the stop runs", syscall.SIGTERM, false, stubborn},
		{"killed while a check that ignores the stop runs", syscall.SIGKILL, true, stubborn},
		{"killed with its commands while a check runs", syscall.SIGKILL, false, stubborn},
		{"while a check that passes when it is stopped runs", syscall.SIGTERM, false, agrees},
		{"killed while a check that passes when it is stopped runs", syscall.SIGKILL, true, agrees},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, out, data, a := setup(t, tc.before)
			p := startProcess(t, a, data)
			run := p.ask(t, "close", dir, nil)
			eventually(t, "slow starts", func() bool { return len(entries(out+"/slow")) == 1 })
			p.end(t, tc.sig, tc.alone)
			if tc.sig == syscall.SIGTERM && alive(out+"/slow") {
				t.Fatal("the check outlived the process")
			}
			if tc.sig == syscall.SIGKILL && !alive(out+"/slow") {
				t.Fatal("the check did not outlive the process: this proves nothing")
			}
			if strings.HasSuffix(tc.name, "later") {
				eventually(t, "the check ends by itself", func() bool { return !alive(out + "/slow") })
			}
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
			if both := entries(out + "/overlap"); len(both) != 0 {
				t.Fatalf("the check ran beside its old copy %v", both)
			}
			if left := entriesOf(filepath.Join(data, "running")); len(left) != 0 {
				t.Fatalf("records left: %v", left)
			}
			// In both lives the check ran outside this process's own group.
			if where := entries(out + "/where"); exec.Command("systemctl", "--user", "show", "-p", "Version").Run() == nil &&
				(len(where) != 2 || !strings.Contains(where[0], "/"+group.Slice+"/") || !strings.Contains(where[1], "/"+group.Slice+"/") || where[0] == where[1]) {
				t.Fatalf("the check ran in %v", where)
			}
			b, _ := os.ReadFile(filepath.Join(data, "runs", run.ID+".json"))
			if strings.Contains(string(b), `"resume"`) || !strings.Contains(string(b), `"done"`) {
				t.Fatalf("a finished run keeps its resume state: %s", b)
			}
		})
	}

	t.Run("while runs wait for a slot", func(t *testing.T) {
		t.Parallel()
		dir, out, data, a := setup(t, "")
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
			dir, out, data, a := setup(t, "")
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

	// A close ends before it has read what its review said (two closes of
	// COGNIX[WS] itself, 2026-12-26: each lost its PASS and was reviewed twice).
	// The next close of the commit reads that review, and passes on a PASS or
	// says FIX. A second review would say PASS, which must not hide the FIX.
	//
	// Each step is a close, and what the app does not answer it after so many
	// answers; the first can be cut by a restart before that.
	type step struct {
		path string
		ok   int
	}
	const project, providers, record = "workspaces/w1/project", "checks", "checks/review/runs/review_1"
	for _, tc := range []struct {
		name    string
		restart bool
		limit   string // the time a review has
		ends    []step
	}{
		{"away before the checks, after a restart", true, "", []step{{project, 0}}},
		{"away at the review, after a restart", true, "", []step{{providers, 0}}},
		{"away while it reads the review, after a restart", true, "", []step{{record, 0}}},
		{"away while it reads the review", false, "", []step{{record, 0}}},
		{"away again for the close that found the review", true, "", []step{{providers, 0}, {record, 1}}},
		{"no verdict in time", false, "300ms", []step{{"", 0}}},
		{"no verdict in time, after a restart", true, "300ms", []step{{"", 0}}},
	} {
		for _, verdict := range []string{"PASS", "FIX"} {
			t.Run(tc.name+", "+verdict, func(t *testing.T) {
				t.Parallel()
				dir, out, data, a := setup(t, "")
				write(t, out, map[string]string{"go": ""})
				a.set(func() { a.verdict = "" })
				a.env = append(a.env, "FLOW_TEST_PATIENCE=300ms", "FLOW_TEST_REVIEW_LIMIT="+tc.limit)
				p := startProcess(t, a, data)
				seen := map[string]bool{}
				for i, end := range tc.ends {
					away := func() {
						answers := 0
						a.down = func(path string) bool {
							if path == end.path {
								answers++
							}
							return path == end.path && answers > end.ok
						}
					}
					if i > 0 {
						a.set(away)
					}
					run := p.ask(t, "close", dir, nil)
					if i == 0 {
						eventually(t, "the review is read", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.reads > 0 })
						if tc.restart {
							p.end(t, syscall.SIGTERM, false)
						}
						a.set(away)
						if tc.restart {
							p = startProcess(t, a, data)
						}
					}
					cut := p.ask(t, "wait", dir, map[string]any{"run": run.ID})
					want := "COGNIX[WS] did not answer for"
					if tc.limit != "" {
						want = "The review deadline passed without a verdict."
					}
					if said := cut.Stderr + string(cut.Result); seen[run.ID] || cut.State != "done" || cut.ExitCode != 1 || !strings.Contains(said, want) {
						t.Fatalf("close %d did not end as it should: %+v\n%s", i+1, cut, said)
					}
					seen[run.ID] = true
				}
				a.set(func() { a.down, a.verdict, a.old = nil, "PASS", map[string]string{"review_1": verdict} })
				next := p.ask(t, "close", dir, nil)
				got := finish(t, p, next.ID, dir, map[string]int{"PASS": 0, "FIX": 1}[verdict])
				if seen[next.ID] || got.Review == nil || got.Review.ID != "review_1" || got.Review.Verdict != verdict || len(a.asked) != 1 {
					t.Fatalf("%d reviews asked for, the next close has %+v", len(a.asked), got.Review)
				}
			})
		}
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
	// Of a close that ends here, only the review it asked for is kept.
	for kind, keeps := range map[string]bool{"close": true, "land": false} {
		s := &server{data: t.TempDir(), runs: map[string]*Run{}}
		full := ready()
		full.Person, full.Times, full.Review = true, resumeTimes, &askedReview{ID: "review_1", Head: "h"}
		s.save(&Run{ID: "r1", Kind: kind, State: "running", StartedAt: now, resume: full})
		s.load()
		b, _ := os.ReadFile(filepath.Join(s.runDir(), "r1.json"))
		stored, _ := readRun(b)
		if got := stored.reviewed(); (got != nil) != keeps || (stored.resume != nil) != keeps || strings.Contains(string(b), "project") || strings.Contains(string(b), `"times"`) {
			t.Fatalf("%s: %s", kind, b)
		}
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

// The time the app does not answer is not the review's: a close that waited for
// it goes on to the verdict. A slow answer is one, and what is given back ends
// too, so no app keeps a close in its place for good.
//
//	the app                                      | the review     | the close
//	away for longer than the limit, then back    | PASS after it  | passes
//	there                                        | no verdict     | ends at the limit
//	there, each answer slow                      | PASS too late  | ends at the limit
//	away again and again, one answer in between  | PASS too late  | ends after limit and patience
func TestAnAwayAppCostsTheReviewNoTime(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_CA_FILE", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	limit, pause, patience := reviewLimit, reviewPause, hostapi.Patience
	defer func() { reviewLimit, reviewPause, hostapi.Patience = limit, pause, patience }()
	reviewLimit, reviewPause = 600*time.Millisecond, 20*time.Millisecond
	const late = "The review deadline passed without a verdict."
	for _, tc := range []struct {
		name     string
		patience time.Duration
		away     time.Duration // at each time it goes away
		again    bool          // away again after each answer
		slow     time.Duration
		passes   int // PASS from this answer on; 0 is never
		said     string
	}{
		{"away for longer than the limit, then PASS", 30 * time.Second, 1200 * time.Millisecond, false, 0, 3, ""},
		{"there all the time, and no verdict", 30 * time.Second, 0, false, 0, 0, late},
		{"there, and every answer slow", 30 * time.Second, 0, false, 150 * time.Millisecond, 25, late},
		{"away again and again", 900 * time.Millisecond, 400 * time.Millisecond, true, 0, 12, late},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostapi.Patience = tc.patience
			dir := reviewBranch(t, reviewSection)
			a := newApp(t, dir, reviewSection)
			a.verdict = ""
			var since time.Time
			a.down = func(path string) bool {
				if path != "checks/review/runs/review_1" {
					return false
				}
				if since.IsZero() {
					since = time.Now()
				}
				if time.Since(since) < tc.away {
					return true
				}
				if tc.again {
					since = time.Time{}
				}
				time.Sleep(tc.slow)
				if a.reads+1 == tc.passes {
					a.verdict = "PASS"
				}
				return false
			}
			t.Setenv("PICODE_URL", a.URL)
			t.Setenv("PICODE_GATE_DIR", t.TempDir())
			run := Run{Kind: "close", WorkDir: dir, Workspace: "w1", Agent: "a1", Branch: "feature"}
			(&server{exe: exe}).runCommand(&run, startReq{Kind: "close", Agent: "a1", WorkDir: dir, Workspace: "w1", RequestID: "signed"})
			said := run.Stderr + string(run.Result)
			if run.ExitCode != btoi(tc.said != "") || !strings.Contains(said, tc.said) || a.reads < 2 {
				t.Fatalf("exit %d after %d answers: %s", run.ExitCode, a.reads, said)
			}
		})
	}
}

// A close that waits for an app that is away ends as soon as it is cancelled, or
// the process is told to stop: it does not hold its place for the whole wait.
//
//	it waits for the app            | Cancel                         | the process stops
//	before its checks               | ends, and the next close runs  | goes on after the start
//	at the review, or reading it    | ends, and the next close runs  | goes on after the start
func TestAWaitForTheAppEndsWithTheRun(t *testing.T) {
	for _, path := range []string{"workspaces/w1/project", "checks", "checks/review/runs/review_1"} {
		for _, stop := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stop %v", path, stop), func(t *testing.T) {
				t.Parallel()
				dir, data := reviewBranch(t, reviewSection), t.TempDir()
				a := newApp(t, dir, reviewSection)
				// The app is back at once, and the next try would be in 5 minutes:
				// only the end of the run can end its wait before that.
				a.env = append(a.env, "FLOW_TEST_PATIENCE=10m", "FLOW_TEST_PAUSE=5m")
				// The tool that asks for the close reads the project first, twice.
				answers, misses := 2*btoi(path == "workspaces/w1/project"), 0
				a.down = func(p string) bool {
					if p != path {
						return false
					}
					if answers > 0 {
						answers--
						return false
					}
					misses++
					return true
				}
				p := startProcess(t, a, data, "--parallel=1")
				run := p.ask(t, "close", dir, nil)
				eventually(t, "it waits for the app", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return misses > 0 })
				a.set(func() { a.down = nil })
				started := time.Now()
				id := run.ID
				if stop {
					p.end(t, syscall.SIGTERM, true)
					if took := time.Since(started); took > stopWait-time.Second {
						t.Fatalf("the process ended after %s: it gave up on the run", took)
					}
					p = startProcess(t, a, data, "--parallel=1")
				} else {
					p.ask(t, "cancel", dir, map[string]any{"run": run.ID})
					id = p.ask(t, "close", dir, nil).ID
				}
				got := p.ask(t, "wait", dir, map[string]any{"run": id})
				if took := time.Since(started); got.State != "done" || got.ExitCode != 0 || (id == run.ID) != stop || len(a.asked) != 1 || took > 25*time.Second {
					t.Fatalf("after %s, %d reviews: %+v\n%s", took, len(a.asked), got, got.Result)
				}
			})
		}
	}
}

// Nothing starts in a process that is stopping. That holds for a land too: it
// runs in the process itself, and half of one would be lost.
func TestNothingStartsWhileStopping(t *testing.T) {
	for _, kind := range []string{"land", "close"} {
		s := &server{data: t.TempDir(), places: 1, runs: map[string]*Run{}, done: map[string]chan struct{}{}}
		s.life, s.end = context.WithCancel(context.Background())
		run := &Run{ID: "r1", Kind: kind, State: "running", StartedAt: time.Now()}
		s.runs["r1"] = run
		s.save(run)
		s.stopRuns()
		s.execute(run, make(chan struct{}), nil, startReq{Kind: kind}, func(*Run, startReq) { t.Errorf("a %s started", kind) })
		b, _ := os.ReadFile(filepath.Join(s.runDir(), "r1.json"))
		if stored, ok := readRun(b); !ok || stored.State != "running" || s.taken != 0 {
			t.Errorf("%s: %s", kind, b)
		}
		if cut, err := s.runChild("", exec.Command("/bin/false")); !cut || err != nil {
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
	s := &server{data: t.TempDir(), exe: exe, places: 1, runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	s.life, s.end = context.WithCancel(context.Background())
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

// branch is a feature branch under a contract that main already has.
func branch(t *testing.T, section string, files map[string]string) string {
	t.Helper()
	dir := repo(t)
	all := map[string]string{".picode.json": `{"extensions":{"devflow":` + section + `}}`}
	for name, text := range files {
		all[name] = text
	}
	write(t, dir, all)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "contract")
	git(t, dir, "switch", "-qc", "feature")
	write(t, dir, map[string]string{"change": "test"})
	git(t, dir, "add", "change")
	git(t, dir, "commit", "-qm", "change")
	return dir
}

// A check that a restart stopped has not passed, even when its report so far
// names only failures the project expects. The store of passes is shared by
// every worktree, so a wrong one would outlive the run.
func TestAStoppedCheckIsNotAPass(t *testing.T) {
	out, data := t.TempDir(), t.TempDir()
	cmd := fmt.Sprintf(`echo $$ >> %[1]s/unit; mkdir -p reports; echo '<testsuite><testcase classname="a" name="Known"><failure/></testcase></testsuite>' > reports/a.xml; [ -e %[1]s/second ] && { rm reports/a.xml; exit 9; }; touch %[1]s/ready; sleep 30`, out)
	section := fmt.Sprintf(`{"flow":1,"full":"true","quarantine":"quarantine.txt","checks":{"unit":{"run":%q,"when":["change"],"junit":"reports/*.xml"}}}`, cmd)
	dir := branch(t, section, map[string]string{"quarantine.txt": "a.Known flaky\n", ".gitignore": "reports\n"})
	a := newApp(t, dir, section)
	p := startProcess(t, a, data)
	run := p.ask(t, "close", dir, nil)
	eventually(t, "the report is there", func() bool { return len(entriesOf(out)) == 2 })
	p.end(t, syscall.SIGTERM, false)
	if b, _ := os.ReadFile(filepath.Join(dir, ".git/picode-devflow/green.jsonl")); len(b) != 0 {
		t.Fatalf("a stopped check was saved as passed: %s", b)
	}
	write(t, out, map[string]string{"second": ""})
	p = startProcess(t, a, data)
	// It runs again, and fails twice: once more on the retry.
	if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 1 || len(entries(out+"/unit")) != 3 {
		t.Fatalf("exit %d after %d starts: %s", got.ExitCode, len(entries(out+"/unit")), got.Result)
	}
}

// fileContext ends when a file appears.
type fileContext struct {
	context.Context
	path string
}

func (c fileContext) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		return context.Canceled
	}
	return nil
}

// The stop can also come after the check passed and before that is saved.
func TestAPassIsNotSavedAfterTheStop(t *testing.T) {
	out := t.TempDir()
	dir := branch(t, fmt.Sprintf(`{"flow":1,"full":"true","checks":{"unit":{"run":%q,"when":["change"]}}}`, "touch "+out+"/passed"), nil)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	write(t, out, map[string]string{"bin/git": fmt.Sprintf("#!/bin/sh\n[ -e %[1]s/passed ] && touch %[1]s/stopped\nexec %[2]s \"$@\"\n", out, real)})
	os.Chmod(out+"/bin/git", 0o755)
	t.Setenv("PATH", out+"/bin:"+os.Getenv("PATH"))
	s, err := openSessionIn(dir, false, "")
	if err != nil {
		t.Fatal(err)
	}
	s.ctx = fileContext{context.Background(), out + "/stopped"}
	s.runChecks([]string{"unit"}, true, s.changed)
	if _, err := os.Stat(out + "/passed"); err != nil || s.ctx.Err() == nil {
		t.Fatal("the stop did not come after the pass")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".git/picode-devflow/green.jsonl")); len(b) != 0 {
		t.Fatalf("saved: %s", b)
	}
}

// The commands that write generated files are part of the close: a restart
// runs them again. One that was cut can leave its file half made, which is
// not a change somebody forgot to commit.
func TestGeneratedFilesAfterARestart(t *testing.T) {
	const one, two = "1 uncommitted path(s): commit or discard them first", "2 uncommitted path(s): commit or discard them first"
	for _, tc := range []struct {
		name  string
		half  string // what the cut command leaves in the file
		edit  string // then somebody changes this file
		check bool   // the cut falls in the check, before the commands
		again bool   // commits, and is cut in the check of that commit before the edit
		kill  string // the process is killed, "alone" or "all" with its close
		code  int
		said  string
	}{
		{name: "nothing written yet"},
		{name: "half made", half: "half"},
		{name: "half made, killed", half: "half", kill: "alone"},
		{name: "half made, all killed", half: "half", kill: "all"},
		{name: "half made, then changed by somebody", half: "half", edit: "made", code: 1, said: one},
		{name: "half made beside a change of somebody", half: "half", edit: "other", code: 1, said: two},
		{name: "half made beside a change of somebody, all killed", half: "half", edit: "other", kill: "all", code: 1, said: two},
		{name: "cut before, then changed by somebody", edit: "made", check: true, code: 1, said: one},
		{name: "made again, cut before the next, then changed by somebody", half: "half", edit: "made", again: true, code: 1, said: one},
		{name: "nothing written, all killed, cut before the next, then changed by somebody", edit: "made", again: true, kill: "all", code: 1, said: one},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, data := t.TempDir(), t.TempDir()
			unit := fmt.Sprintf(`echo x >> %[1]s/unit; [ ! -e %[1]s/hold ] || { touch %[1]s/ready; sleep 30; }`, out)
			gen := fmt.Sprintf(`echo x >> %[1]s/gen; if [ ! -e %[1]s/go ]; then [ -z "%[2]s" ] || echo %[2]s > made; touch %[1]s/ready; sleep 30; fi; echo whole > made`, out, tc.half)
			section := fmt.Sprintf(`{"flow":1,"full":"true","checks":{"unit":{"run":%q,"when":["change"]}},"generated":[{"run":%q,"files":["made"]}]}`, unit, gen)
			dir := branch(t, section, map[string]string{"made": "whole\n", "other": "theirs\n"})
			a := newApp(t, dir, section)
			if tc.check {
				write(t, out, map[string]string{"hold": ""})
			}
			ready := func() bool { _, err := os.Stat(out + "/ready"); return err == nil }
			p := startProcess(t, a, data)
			run := p.ask(t, "close", dir, nil)
			eventually(t, "the command runs", ready)
			if write(t, out, map[string]string{"go": ""}); tc.kill != "" {
				p.end(t, syscall.SIGKILL, tc.kill == "alone")
			} else {
				p.end(t, syscall.SIGTERM, false)
			}
			units := 1
			if tc.again {
				os.Remove(out + "/ready")
				write(t, out, map[string]string{"hold": ""})
				write(t, dir, map[string]string{"change": "more"})
				git(t, dir, "commit", "-qm", "more", "change")
				p = startProcess(t, a, data)
				eventually(t, "the check of the new commit runs", ready)
				p.end(t, syscall.SIGTERM, false)
				units = 2
			}
			os.Remove(out + "/hold")
			if tc.edit != "" {
				write(t, dir, map[string]string{tc.edit: "mine"})
			}
			p = startProcess(t, a, data)
			got := p.ask(t, "wait", dir, map[string]any{"run": run.ID})
			var close closeOut
			json.Unmarshal(got.Result, &close)
			if got.State != "done" || got.ExitCode != tc.code || close.Refused != tc.said || len(entries(out+"/unit")) != units {
				t.Fatalf("%s, exit %d, unit ran %d times: %s", got.State, got.ExitCode, len(entries(out+"/unit")), got.Result)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, tc.edit)); tc.edit != "" && string(b) != "mine" {
				t.Fatalf("somebody's change was lost: %q", b)
			}
			if left := entriesOf(filepath.Join(data, "runs")); len(left) != 1 {
				t.Fatalf("left in runs: %v", left)
			}
		})
	}
}

// One process serves a data folder. Another one waits for it to end, and
// touches nothing if it does not: what runs there is not left from an earlier
// start.
func TestOneProcessForADataFolder(t *testing.T) {
	setup := func(t *testing.T) (dir, out, data string, a *app) {
		out, data = t.TempDir(), t.TempDir()
		unit := fmt.Sprintf(`trap 'exit 0' TERM; echo $$ >> %[1]s/unit; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`, out)
		section := fmt.Sprintf(`{"flow":1,"full":"true","checks":{"unit":{"run":%q,"when":["change"]}}}`, unit)
		dir = branch(t, section, nil)
		return dir, out, data, newApp(t, dir, section)
	}
	t.Run("the first one stays", func(t *testing.T) {
		t.Parallel()
		dir, out, data, a := setup(t)
		p := startProcess(t, a, data)
		run := p.ask(t, "close", dir, nil)
		eventually(t, "the check runs", func() bool { return len(entries(out+"/unit")) == 1 })
		before, _ := os.ReadFile(filepath.Join(data, "serve.json"))
		running := entriesOf(filepath.Join(data, "running"))
		exe, _ := os.Executable()
		second := exec.Command(exe, "serve", "--port=0", "--data="+data)
		second.Env = p.Env
		said, err := second.CombinedOutput()
		if want := fmt.Sprintf("Another Dev flow process (%d) still serves", p.Process.Pid); err == nil || !strings.Contains(string(said), want) {
			t.Fatalf("%v: %s", err, said)
		}
		// One that is told to stop while it waits does so.
		third := &process{Cmd: exec.Command(exe, "serve", "--port=0", "--data="+data)}
		third.Env = p.Env
		if err := third.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		started := time.Now()
		third.end(t, syscall.SIGTERM, true)
		if took := time.Since(started); took > 3*time.Second || third.ProcessState.Success() {
			t.Errorf("it stopped after %s: %v", took, third.ProcessState)
		}
		if after, _ := os.ReadFile(filepath.Join(data, "serve.json")); string(after) != string(before) {
			t.Error("tool calls no longer reach the first one")
		}
		if now := entriesOf(filepath.Join(data, "running")); len(now) != 1 || now[0] != running[0] || !alive(out+"/unit") {
			t.Errorf("records %v, then %v; the check is alive: %v", running, now, alive(out+"/unit"))
		}
		write(t, out, map[string]string{"go": ""})
		if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.State != "done" || got.ExitCode != 0 || len(entries(out+"/unit")) != 1 {
			t.Fatalf("%+v, %d starts", got, len(entries(out+"/unit")))
		}
	})
	// Where nothing tells the process that COGNIX[WS] died, it looks.
	t.Run("the first one lost COGNIX[WS]", func(t *testing.T) {
		t.Parallel()
		dir, out, data, a := setup(t)
		exe, _ := os.Executable()
		host := exec.Command("/bin/sh", "-c", `"$0" serve --port=0 --data="$1" & wait`, exe, data)
		host.Env = append(os.Environ(), "FLOW_TEST_AS_CLI=1", "PICODE_URL="+a.URL, "PICODE_EXT_TOKEN=test", "PICODE_CA_FILE=", "PICODE_EXT_PORT=0")
		host.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := host.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { syscall.Kill(-host.Process.Pid, syscall.SIGKILL); host.Wait() })
		first := &process{}
		eventually(t, "serve starts", func() bool { info, err := readServe(data); first.info = info; return err == nil })
		run := first.ask(t, "close", dir, nil)
		eventually(t, "the check runs", func() bool { return len(entries(out+"/unit")) == 1 })
		host.Process.Kill()
		p := startProcess(t, a, data) // at once: it waits for the first one
		eventually(t, "the first one is gone", func() bool { return syscall.Kill(first.info.PID, 0) != nil })
		eventually(t, "the check runs again", func() bool { return len(entries(out+"/unit")) == 2 })
		write(t, out, map[string]string{"go": ""})
		if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.State != "done" || got.ExitCode != 0 {
			t.Fatalf("%+v", got)
		}
	})
}

// Only the lock keeps a second process off a data folder. If somebody removes
// its file, the first one finds that another took over what it runs. It then
// ends, and leaves the runs to the other one.
func TestTheOneWhoseRunsWereTakenEnds(t *testing.T) {
	for _, kind := range []string{"close", "land"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			out, data := t.TempDir(), t.TempDir()
			unit := fmt.Sprintf(`echo $$ >> %[1]s/unit; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`, out)
			section := fmt.Sprintf(`{"flow":1,"full":"true","landCommand":"echo {branch}","checks":{"unit":{"run":%q,"when":["change"]}}}`, unit)
			dir := branch(t, section, nil)
			a := newApp(t, dir, section)
			first := startProcess(t, a, data)
			run := first.ask(t, kind, dir, nil)
			eventually(t, "the check runs", func() bool { return len(entries(out+"/unit")) == 1 })
			if err := os.Remove(filepath.Join(data, "serve.lock")); err != nil {
				t.Fatal(err)
			}
			second := startProcess(t, a, data)
			ended := make(chan struct{})
			go func() { first.Wait(); close(ended) }()
			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatal("the first one stays")
			}
			if first.ProcessState.Success() {
				t.Error("it ended as if it had been told to")
			}
			want := "interrupted"
			if kind == "close" {
				want = "done"
				eventually(t, "the check runs again", func() bool { return len(entries(out+"/unit")) == 2 })
			}
			write(t, out, map[string]string{"go": ""})
			if got := second.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.State != want || want == "done" && got.ExitCode != 0 {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// A land command that a next start could not know of is not started.
func TestALandWithoutARecord(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_CA_FILE", "")
	out := t.TempDir()
	s := &server{data: t.TempDir()}
	s.life, s.end = context.WithCancel(group.With(context.Background(), group.Life{Records: s.recordsDir()}))
	defer s.end()
	section := fmt.Sprintf(`{"flow":1,"full":"true","landCommand":%q,"checks":{"unit":{"run":%q,"when":["change"]}}}`, "echo {branch} > "+out+"/landed", "chmod 500 "+s.recordsDir())
	defer os.Chmod(s.recordsDir(), 0o700)
	dir := branch(t, section, nil)
	t.Setenv("PICODE_URL", newApp(t, dir, section).URL)
	run := &Run{ID: "r1", Kind: "land", WorkDir: dir, Workspace: "w1", Agent: "a1", Branch: "feature"}
	s.runCommand(run, startReq{Kind: "land", Workspace: "w1", Agent: "a1", WorkDir: dir})
	if _, err := os.Stat(out + "/landed"); err == nil || run.cut || run.ExitCode != 1 || !strings.HasPrefix(run.Stderr, group.ErrNoRecord.Error()+": ") {
		t.Fatalf("landed %v: %+v", err == nil, run)
	}
}

// A land is never resumed. A stop ends its checks, and nothing lands after it.
// The project's land command may be changing the main branch: it finishes on
// its own, and the next land waits for it.
func TestALandWhenTheProcessStops(t *testing.T) {
	setup := func(t *testing.T) (dir, out, data string, a *app, land func(p *process) *Run) {
		out, data = t.TempDir(), t.TempDir()
		unit := fmt.Sprintf(`echo $$ >> %[1]s/unit; while [ -d %[1]s ] && [ ! -e %[1]s/checked ]; do sleep 0.02; done`, out)
		command := fmt.Sprintf(`echo start >> %[1]s/land; echo $$ >> %[1]s/landing; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done; echo end >> %[1]s/land; echo {branch} >/dev/null`, out)
		section := fmt.Sprintf(`{"flow":1,"full":"true","landCommand":%q,"checks":{"unit":{"run":%q,"when":["change"]}}}`, command, unit)
		dir = branch(t, section, nil)
		a = newApp(t, dir, section)
		return dir, out, data, a, func(p *process) *Run {
			t.Helper()
			run, err := call(p.info, "POST", "/runs", startReq{Kind: "land"}, issueProof(startReq{Kind: "land", Agent: "a1", Workspace: "w1", WorkDir: dir, RequestID: randHex(8)}, nil))
			if err != nil {
				t.Fatal(err)
			}
			return run
		}
	}
	interrupted := func(t *testing.T, p *process, dir, id string) {
		t.Helper()
		run := p.ask(t, "wait", dir, map[string]any{"run": id})
		if text := runResult(run).Content[0].Text; run.State != "interrupted" || !strings.Contains(text, "Look at the main branch first") {
			t.Fatalf("%s: %s", run.State, text)
		}
	}

	t.Run("its check stops", func(t *testing.T) {
		t.Parallel()
		dir, out, data, a, land := setup(t)
		p := startProcess(t, a, data)
		run := land(p)
		eventually(t, "the check runs", func() bool { return len(entries(out+"/unit")) == 1 })
		p.end(t, syscall.SIGTERM, false)
		if alive(out + "/unit") {
			t.Fatal("the check outlived the process")
		}
		write(t, out, map[string]string{"checked": "", "go": ""})
		p = startProcess(t, a, data)
		interrupted(t, p, dir, run.ID)
		if got := entries(out + "/land"); len(got) != 0 {
			t.Fatalf("it landed after the stop: %v", got)
		}
	})
	t.Run("its land command finishes", func(t *testing.T) {
		t.Parallel()
		dir, out, data, a, land := setup(t)
		write(t, out, map[string]string{"checked": ""})
		p := startProcess(t, a, data)
		first := land(p)
		eventually(t, "the land command runs", func() bool { return len(entries(out+"/landing")) == 1 })
		p.end(t, syscall.SIGTERM, false)
		if !alive(out + "/landing") {
			t.Fatal("the land command was cut half way")
		}
		p = startProcess(t, a, data)
		interrupted(t, p, dir, first.ID)
		second := land(p)
		// A close is not held by it, and by then the land had time to start.
		if run := p.ask(t, "close", dir, nil); second.ID == first.ID {
			t.Fatalf("%+v", run)
		} else if run = p.ask(t, "wait", dir, map[string]any{"run": run.ID}); run.ExitCode != 0 {
			t.Fatalf("%+v", run)
		}
		if got := strings.Join(entries(out+"/land"), " "); got != "start" {
			t.Fatalf("two lands at once: %s", got)
		}
		write(t, out, map[string]string{"go": ""})
		if run := p.ask(t, "wait", dir, map[string]any{"run": second.ID}); run.State != "done" || run.ExitCode != 0 {
			t.Fatalf("%+v", run)
		}
		if got := strings.Join(entries(out+"/land"), " "); got != "start end start end" {
			t.Fatalf("landed %s", got)
		}
	})
}

// However a project lands, a stop during the checks is not followed by a land,
// and the run keeps no result: it did not fail.
func TestNothingLandsAfterTheStop(t *testing.T) {
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_CA_FILE", "")
	for _, tc := range []struct {
		name, command string
		batch         bool
	}{{"through Merge", "", false}, {"with its command", "echo {branch} > %s/landed", false}, {"a batch", "echo {branch} > %s/landed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			command := ""
			if tc.command != "" {
				command = fmt.Sprintf(`"landCommand":%q,`, fmt.Sprintf(tc.command, out))
			}
			section := fmt.Sprintf(`{"flow":1,"full":"true",%s"checks":{"unit":{"run":%q,"when":["change"]}}}`, command, "echo $$ >> "+out+"/unit; sleep 30")
			dir := branch(t, section, nil)
			a := newApp(t, dir, section)
			var merges atomic.Int32
			a.down = func(path string) bool {
				if path == "merge" {
					merges.Add(1)
				}
				return false
			}
			t.Setenv("PICODE_URL", a.URL)
			s := &server{data: t.TempDir()}
			s.life, s.end = context.WithCancel(group.With(context.Background(), group.Life{Records: s.recordsDir()}))
			req := startReq{Kind: "land", Workspace: "w1", Agent: "a1", WorkDir: dir}
			if tc.batch {
				member := startReq{Branch: "feature", Workspace: "w1", Agent: "a1", WorkDir: dir, target: "main"}
				req.members = []startReq{member, member}
			}
			run := &Run{ID: "r1", Kind: "land", WorkDir: dir, Workspace: "w1", Agent: "a1", Branch: "feature"}
			done := make(chan struct{})
			go func() { defer close(done); s.runCommand(run, req) }()
			for started := time.Now(); len(entries(out+"/unit")) == 0; time.Sleep(10 * time.Millisecond) {
				select {
				case <-done:
					t.Fatalf("it ended before its check: %+v", run)
				default:
				}
				if time.Since(started) > 20*time.Second {
					t.Fatal("never: the check runs")
				}
			}
			s.stopRuns()
			if alive(out + "/unit") {
				t.Error("the process would end before its check")
			}
			<-done
			if _, err := os.Stat(out + "/landed"); err == nil || merges.Load() != 0 || !run.cut {
				t.Errorf("landed %v, %d merge requests, %+v", err == nil, merges.Load(), run)
			}
		})
	}
}

// Whoever asked reads what to do next, and for a land that is not to repeat it.
func TestWhatAnInterruptedRunSays(t *testing.T) {
	for kind, want := range map[string]string{
		"close": "Run r1 was cut short by a restart; start it again.",
		"check": "Run r1 was cut short by a restart; start it again.",
		"land":  "Run r1 was cut short by a restart, but the land may have gone on. Look at the main branch first, then land again only if the change is not there.",
	} {
		if got := runResult(&Run{ID: "r1", Kind: kind, State: "interrupted"}); !got.IsError || got.Content[0].Text != want {
			t.Errorf("%s: %+v", kind, got)
		}
	}
}

// What is still there after the wait refuses the run, where it matters only.
func TestWhatIsLeftHoldsOnlyItsCheckout(t *testing.T) {
	wait := leftWait
	leftWait = 50 * time.Millisecond
	defer func() { leftWait = wait }()
	dir, other := repo(t), repo(t)
	tree := t.TempDir() + "/tree"
	git(t, dir, "worktree", "add", "-q", "-b", "tree", tree)
	common, _ := filepath.EvalSymlinks(dir + "/.git")
	check := &leftover{&group.Record{Dir: dir, Leader: group.ID{PID: 77}}, make(chan struct{})}
	land := &leftover{&group.Record{Dir: common, Land: true, Leader: group.ID{PID: 78}}, make(chan struct{})}
	for _, tc := range []struct {
		name string
		left *leftover
		kind string
		dirs []string
		want string
	}{
		{"a check in its checkout", check, "close", []string{dir}, "A check from before a restart may still be running in this checkout (process group 77)"},
		{"in another worktree", check, "check", []string{tree}, ""},
		{"in another repository", check, "check", []string{other}, ""},
		{"a land of that checkout", check, "land", []string{tree, dir}, "A check from before a restart may still"},
		{"another land of the repository", land, "land", []string{tree}, "A land command from before a restart is still running (process 78)."},
		{"a close beside a land command", land, "close", []string{dir}, ""},
	} {
		s := &server{left: []*leftover{tc.left}}
		err := s.awaitLeft(s.lifetime(), tc.kind, tc.dirs...)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	close(check.gone)
	if err := (&server{left: []*leftover{check}}).awaitLeft(context.Background(), "close", dir); err != nil {
		t.Error(err)
	}
	s := &server{left: []*leftover{land}}
	s.life, s.end = context.WithCancel(context.Background())
	s.end()
	if err := s.awaitLeft(s.lifetime(), "land", dir); err != errStopped {
		t.Errorf("a stop while it waits: %v", err)
	}
}

// The file of a write that was cut is not a run, a run's file is its owner's
// alone, and a start that cannot serve does not count as a restart.
func TestRunFiles(t *testing.T) {
	data := t.TempDir()
	section := `{"flow":1,"full":"true","checks":{"a":{"run":"sleep 20","when":["change"]}}}`
	dir := branch(t, section, nil)
	a := newApp(t, dir, section)
	p := startProcess(t, a, data)
	run := p.ask(t, "check", dir, nil)
	file := filepath.Join(data, "runs", run.ID+".json")
	saved := func() *Run {
		t.Helper()
		b, err := os.ReadFile(file)
		r, ok := readRun(b)
		if err != nil || !ok {
			t.Fatalf("%v: %s", err, b)
		}
		return r
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v %v", info.Mode(), err)
	}
	exe, _ := os.Executable()
	p.end(t, syscall.SIGKILL, false)
	busy, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p.info.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	for range resumeTimes + 1 {
		c := exec.Command(exe, "serve", "--port="+strconv.Itoa(p.info.Port), "--data="+data)
		c.Env = append(os.Environ(), "FLOW_TEST_AS_CLI=1", "PICODE_URL="+a.URL, "PICODE_EXT_TOKEN=test", "PICODE_CA_FILE=")
		if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "address already in use") {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if r := saved(); r.State != "running" || r.resume == nil || r.resume.Times != 0 {
		t.Errorf("starts that failed changed the run: %+v %+v", r, r.resume)
	}

	s := &server{data: t.TempDir(), runs: map[string]*Run{}}
	now := time.Now().UTC()
	s.save(&Run{ID: "r1", Kind: "check", State: "done", StartedAt: now})
	b, _ := json.Marshal(savedRun{&Run{ID: "r1", Kind: "check", State: "running", StartedAt: now}, &resume{}})
	write(t, s.runDir(), map[string]string{"r1.json.tmp-0a0b0c0d": string(b)})
	if cut := s.load(); len(cut) != 0 || len(s.runs) != 1 || s.runs["r1"].State != "done" {
		t.Errorf("%d go on, %+v", len(cut), s.runs["r1"])
	}
}
