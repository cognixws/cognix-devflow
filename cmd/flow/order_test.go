package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// held is a server whose runs all wait or run, without a command: only the list
// and who may change it are at stake.
func held(t *testing.T, places int, runs ...*Run) *server {
	t.Helper()
	s := &server{data: t.TempDir(), places: places, runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	s.life, s.end = context.WithCancel(context.Background())
	t.Cleanup(s.end)
	if err := os.MkdirAll(s.runDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, run := range runs {
		run.State, run.StartedAt = or(run.State, "running"), time.Now().Add(time.Duration(i)*time.Second)
		run.WorkDir = or(run.WorkDir, filepath.Join(s.data, run.ID))
		s.runs[run.ID] = run
		if run.State == "running" {
			s.done[run.ID] = make(chan struct{})
			if run.Kind != "land" {
				s.queue(run)
				s.callNext()
			}
		}
		s.save(run)
	}
	return s
}

// line is the list as it is saved: what a restart would go on with.
func (s *server) line(t *testing.T) string {
	t.Helper()
	byPlace := map[int]string{}
	for id := range s.runs {
		b, _ := os.ReadFile(filepath.Join(s.runDir(), id+".json"))
		if run, ok := readRun(b); !ok {
			t.Fatalf("%s: %s", id, b)
		} else if run.waits() {
			byPlace[run.Position] = id
		}
	}
	var out []string
	for i := 1; byPlace[i] != ""; i++ {
		out = append(out, byPlace[i])
	}
	return strings.Join(out, " ")
}

// Leticia (a1) created Wanda (a2) and Bruna (a3). Somebody else created Caio
// (a4). w2 is another workspace.
func family(t *testing.T) {
	t.Helper()
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/work/streams":
			writeJSON(w, map[string]any{"streams": []hostapi.WorkStream{
				{WorkspaceID: "w1", Branch: "a", AgentID: "a1", AgentName: "Leticia"},
				{WorkspaceID: "w1", Branch: "b", AgentID: "a2", AgentName: "Wanda", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "c", AgentID: "a3", AgentName: "Bruna", Creator: "a1"},
				{WorkspaceID: "w1", Branch: "d", AgentID: "a4", AgentName: "Caio", Creator: "a9"},
				{WorkspaceID: "w1", Branch: "e", AgentID: "a5", AgentName: "Davi", Creator: "a1", Archived: true},
				{WorkspaceID: "w1", Branch: "f", AgentID: ""},
			}})
		case "/api/ext/v1/agents":
			writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "a1", Name: "Leticia"}, {ID: "a9", Name: "Rosa"}}})
		default:
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(host.Close)
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
}

// A process has up to 4 seconds to stop. A check asked for then goes to the end
// of the list, and one moved then keeps its new place: the next process goes on
// in that order.
func TestTheOrderWhileStopping(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	for _, tc := range []struct {
		name string
		move string
		want string
	}{
		{"asked for", "", "r1 r2 r3 late"},
		{"moved up", "r3", "r1 r3 r2 late"},
		{"asked for and moved up", "late", "r1 late r2 r3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := held(t, 1, &Run{ID: "r1", Kind: "check", resume: &resume{}}, &Run{ID: "r2", Kind: "check", resume: &resume{}}, &Run{ID: "r3", Kind: "check", resume: &resume{}})
			s.mu.Lock()
			s.end()
			s.mu.Unlock()
			late := s.startRun(startReq{Kind: "check", WorkDir: t.TempDir()})
			if late == nil || late.Position != 3 {
				t.Fatalf("asked for while stopping: %+v", late)
			}
			names := map[string]string{late.ID: "late"}
			if tc.move == "late" {
				tc.move = late.ID
			}
			if tc.move != "" {
				if moved, err := s.next(tc.move, actor{person: true}); err != nil || moved.Position != 1 {
					t.Fatalf("moved while stopping: %+v %v", moved, err)
				}
			}
			next := &server{data: s.data, places: 1, runs: map[string]*Run{}, done: map[string]chan struct{}{}}
			runs := next.load()
			next.life, next.end = context.WithCancel(context.Background())
			next.end() // it lists them and starts none
			next.goOn(runs)
			var got []string
			next.mu.Lock()
			for _, run := range next.waiting {
				got = append(got, or(names[run.ID], run.ID))
			}
			next.mu.Unlock()
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("the next process goes on with %v, want %s", got, tc.want)
			}
		})
	}
}

// Who may cancel or move a run, and what the others are told.
func TestWhoCanCancelAndMove(t *testing.T) {
	family(t)
	ended := time.Now()
	for _, tc := range []struct {
		name   string
		run    Run
		by     string // "" is the person
		in     string // the caller's workspace, w1 unless said
		cancel string // what is refused; "" when it is done
		next   string
	}{
		{"the agent that asked", Run{Agent: "a2"}, "a2", "", "", ""},
		{"who created it", Run{Agent: "a2"}, "a1", "", "", ""},
		{"the person", Run{Agent: "a2"}, "", "", "", ""},
		{"the person, their own", Run{person: true}, "", "", "", ""},
		{"a sibling", Run{Agent: "a2"}, "a3", "",
			"Only Wanda, who asked for this close, Leticia, who created Wanda, or the person can cancel it.",
			"Only Wanda, who asked for this close, Leticia, who created Wanda, or the person can move it."},
		{"who created others", Run{Agent: "a4"}, "a1", "",
			"Only Caio, who asked for this close, Rosa, who created Caio, or the person can cancel it.",
			"Only Caio, who asked for this close, Rosa, who created Caio, or the person can move it."},
		{"the one that was created, its creator's", Run{Agent: "a1"}, "a2", "",
			"Only Leticia, who asked for this close, or the person can cancel it.",
			"Only Leticia, who asked for this close, or the person can move it."},
		{"who created an archived one", Run{Agent: "a5"}, "a1", "",
			"Only agent a5, who asked for this close, or the person can cancel it.",
			"Only agent a5, who asked for this close, or the person can move it."},
		{"an agent, the person's", Run{person: true}, "a1", "",
			"The person started this close, so only they can cancel it, on the Queue tab.",
			"The person started this close, so only they can move it, on the Queue tab."},
		{"the same agent, the person's in its checkout", Run{Agent: "a1", person: true}, "a1", "",
			"The person started this close, so only they can cancel it, on the Queue tab.",
			"The person started this close, so only they can move it, on the Queue tab."},
		{"nobody's", Run{}, "a1", "",
			"The person started this close, so only they can cancel it, on the Queue tab.",
			"The person started this close, so only they can move it, on the Queue tab."},
		{"the agent, from another workspace", Run{Agent: "a2"}, "a2", "w2", errNoRun.Error(), errNoRun.Error()},
		{"a land", Run{Agent: "a2", Kind: "land", Position: 2}, "a2", "",
			"Lands have a queue of their own, so cancel does not reach this one. In a project with a land queue, the person can move or stop a waiting land on the Queue tab or on its Merge card.",
			"Lands have a queue of their own, so next does not reach this one. In a project with a land queue, the person can move or stop a waiting land on the Queue tab or on its Merge card."},
		{"after its end", Run{Agent: "a2", State: "done", EndedAt: &ended}, "a2", "",
			"This close had already ended, so nothing was cancelled and its result stays. Read it with wait.",
			"This close has already ended."},
		{"after a restart ended it", Run{Agent: "a2", State: "interrupted", EndedAt: &ended}, "a1", "",
			"This close had already ended, so nothing was cancelled and its result stays. Read it with wait.",
			"This close has already ended."},
		{"cancelled by an agent", Run{Agent: "a2", State: "cancelled", CancelledBy: "Leticia"}, "a2", "",
			"This close was already cancelled by Leticia.", "This close was already cancelled by Leticia."},
		{"cancelled by the person", Run{Agent: "a2", State: "cancelled"}, "a2", "",
			"This close was already cancelled by the person.", "This close was already cancelled by the person."},
	} {
		for _, what := range []string{"cancel", "next"} {
			run := tc.run
			run.ID, run.Kind, run.Workspace = "x", or(run.Kind, "close"), "w1"
			// Two of the caller's own runs are ahead, one of them running.
			s := held(t, 1, &Run{ID: "p", Kind: "check", Agent: tc.by, Workspace: "w1"}, &Run{ID: "q", Kind: "check", Agent: tc.by, Workspace: "w1"}, &run)
			before, _ := os.ReadFile(filepath.Join(s.runDir(), "x.json"))
			who, act, want := actor{person: true}, s.cancel, tc.cancel
			if tc.by != "" {
				who = s.actor(tc.by, or(tc.in, "w1"))
			}
			if what == "next" {
				act, want = s.next, tc.next
			}
			got, err := act("x", who)
			after, _ := os.ReadFile(filepath.Join(s.runDir(), "x.json"))
			switch {
			case want != "":
				if err == nil || err.Error() != want || string(before) != string(after) {
					t.Errorf("%s, %s: %v\n%s", what, tc.name, err, after)
				}
			case err != nil:
				t.Errorf("%s, %s: %v", what, tc.name, err)
			case what == "next":
				if s.line(t) != "x q" || got.Position != 1 || got.Note != "" {
					t.Errorf("next, %s: %s %+v", tc.name, s.line(t), got)
				}
			default:
				by := map[string]string{"a1": "Leticia", "a2": "Wanda"}[tc.by]
				stored, _ := readRun(after)
				if s.line(t) != "q" || got.State != "cancelled" || stored.State != "cancelled" || stored.CancelledBy != by || stored.EndedAt == nil || stored.ExitCode != 1 || s.done["x"] != nil {
					t.Errorf("cancel, %s: %s %s", tc.name, s.line(t), after)
				}
			}
		}
	}
	s := held(t, 1)
	if _, err := s.cancel("nothing", actor{person: true}); err != errNoRun {
		t.Error(err)
	}
	// Without a name nobody is anybody's creator, nor who asked.
	if who := s.actor("", "w1"); who.may(&Run{}) || who.may(&Run{Agent: "a1"}) || who.may(&Run{Agent: "a2"}) {
		t.Errorf("%+v", who)
	}
}

// How far a run moves, by who asks.
func TestNextStopsAtSomebodyElsesRun(t *testing.T) {
	family(t)
	list := func() []*Run {
		return []*Run{
			{ID: "runs", Kind: "close", Agent: "a4", Workspace: "w1"},
			{ID: "far", Kind: "close", Agent: "a8", Workspace: "w2"},
			{ID: "wanda", Kind: "check", Agent: "a2", Workspace: "w1"},
			{ID: "caio", Kind: "close", Agent: "a4", Workspace: "w1"},
			{ID: "leticia", Kind: "check", Agent: "a1", Workspace: "w1"},
			{ID: "bruna", Kind: "close", Agent: "a3", Workspace: "w1"},
			{ID: "person", Kind: "check", person: true, Workspace: "w1"},
			{ID: "wanda2", Kind: "close", Agent: "a2", Workspace: "w1"},
		}
	}
	for _, tc := range []struct{ run, by, says, line string }{
		{"wanda2", "", "", "wanda2 far wanda caio leticia bruna person"},
		{"wanda2", "a2", "This close stays 7th in the list, because a check the person started is ahead of it. An agent only passes its own runs and those of agents it created.", ""},
		{"bruna", "a3", "This close stays 5th in the list, because a check by Leticia is ahead of it. An agent only passes its own runs and those of agents it created.", ""},
		{"bruna", "a1", "Next is a close by Caio, which only the person can pass.", "far wanda caio bruna leticia person wanda2"},
		{"wanda", "a1", "This check stays 2nd in the list, because a close of another workspace is ahead of it. An agent only passes its own runs and those of agents it created.", ""},
		{"runs", "a4", "This close has already started, so there is nothing to move.", ""},
		{"runs", "", "This close has already started, so there is nothing to move.", ""},
	} {
		s := held(t, 1, list()...)
		who := actor{person: true}
		if tc.by != "" {
			who = s.actor(tc.by, "w1")
		}
		got, err := s.next(tc.run, who)
		said := got.Note
		if err != nil {
			said = err.Error()
		}
		if (err != nil) != (tc.line == "") || said != tc.says || s.line(t) != or(tc.line, "far wanda caio leticia bruna person wanda2") {
			t.Errorf("%s by %q: %q\n%s", tc.run, tc.by, said, s.line(t))
		}
	}
	s := held(t, 1, list()...)
	if _, err := s.next("far", actor{person: true}); err == nil || err.Error() != "This close is already the first in the list. It starts when a place is free." {
		t.Error(err)
	}
}

// Of a result and a cancel the first one saved counts, and what is freed goes to
// the next in the list.
func TestTheFirstSavedCounts(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	mine := func() (*server, *Run, chan struct{}) {
		s := held(t, 1, &Run{ID: "x", Kind: "close"}, &Run{ID: "y", Kind: "check"})
		return s, s.runs["x"], s.done["x"]
	}
	stored := func(s *server) *Run {
		b, _ := os.ReadFile(filepath.Join(s.runDir(), "x.json"))
		run, _ := readRun(b)
		return run
	}
	passed := func(run Run) Run {
		now := time.Now()
		run.State, run.EndedAt, run.Result = "done", &now, json.RawMessage(`{"ok":true}`)
		return run
	}

	s, run, done := mine()
	late := passed(*run)
	if _, err := s.cancel("x", actor{person: true}); err != nil {
		t.Fatal(err)
	}
	s.finishRun(run, done, "", late)
	if got := stored(s); got.State != "cancelled" || got.Result != nil || run.State != "cancelled" {
		t.Errorf("a late result replaced the cancel: %+v", got)
	}
	select {
	case <-done:
	default:
		t.Error("whoever waits is not told")
	}

	s, run, done = mine()
	s.finishRun(run, done, "", passed(*run))
	if _, err := s.cancel("x", actor{person: true}); err == nil || stored(s).State != "done" || stored(s).Result == nil {
		t.Errorf("a late cancel replaced the result: %v %+v", err, stored(s))
	}
	s.leave("x")
	s.leave("x") // once is enough
	if s.taken != 1 || s.runs["y"].Position != 0 || s.line(t) != "" {
		t.Errorf("%d places taken, y is %d in the list", s.taken, s.runs["y"].Position)
	}

	// Cancelled just before its command: it does not start.
	s, _, _ = mine()
	s.cancel("x", actor{person: true})
	file := filepath.Join(s.data, "started")
	if cut, err := s.runChild("x", exec.Command("touch", file)); !cut || err != nil || exists(file) {
		t.Errorf("started: %v %v", cut, err)
	}

	// Two at the same time: one is told who was first.
	s, run, done = mine()
	errs := make(chan error, 2)
	for range 2 {
		go func() { _, err := s.cancel("x", actor{person: true}); errs <- err }()
	}
	if a, b := <-errs, <-errs; (a == nil) == (b == nil) {
		t.Errorf("%v, %v", a, b)
	}
}

// A close that passes just as it is cancelled asks for no review. One that does
// not end is killed.
func TestWhatACancelledCommandAnswers(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	for name, script := range map[string]string{
		"passes":       `trap 'exit 4' TERM; echo x > "$0"; while [ -e "$0" ]; do sleep 0.02; done`,
		"does not end": `trap '' TERM; echo x > "$0"; while [ -e "$0" ]; do sleep 0.02; done`,
	} {
		s := held(t, 1, &Run{ID: "x", Kind: "close"})
		s.done["x"] = make(chan struct{})
		file := filepath.Join(t.TempDir(), "runs")
		cut := make(chan error, 1)
		go func() {
			was, err := s.runChild("x", exec.Command("/bin/sh", "-c", script, file))
			if !was {
				err = fmt.Errorf("not cut: %v", err)
			}
			s.leave("x")
			cut <- err
		}()
		eventually(t, "it runs", func() bool { return exists(file) })
		started := time.Now()
		if _, err := s.cancel("x", actor{person: true}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-cut:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(time.Second):
			t.Errorf("%s: it still runs %s after the cancel", name, time.Since(started).Round(time.Millisecond))
		}
	}
}

// ---- with real commands

// slowProject is a checkout whose quick check ends at once and whose slow one
// waits for the file "go".
func slowProject(t *testing.T, slow, more string) (dir, out, data string, a *app) {
	t.Helper()
	out, data = t.TempDir(), t.TempDir()
	quick := "echo x >> " + out + "/quick"
	slow = or(slow, `echo $$ >> %[1]s/slow; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`)
	if strings.Contains(slow, "%[1]s") {
		slow = fmt.Sprintf(slow, out)
	}
	section := fmt.Sprintf(`{"flow":1,"full":"true","checks":{"quick":{"run":%q,"when":["change"]},"slow":{"run":%q,"when":["change"]}}%s}`, quick, slow, more)
	dir = branch(t, section, nil)
	a = newApp(t, dir, section)
	a.streams = []hostapi.WorkStream{{WorkspaceID: "w1", Branch: "b", AgentID: "a2", AgentName: "Wanda", Creator: "a9"}}
	return dir, out, data, a
}

const withReview = `,"review":{"provider":"review","on":"close","require":"PASS"}`

func result(t *testing.T, run *Run) (out closeOut) {
	t.Helper()
	if err := json.Unmarshal(run.Result, &out); err != nil {
		t.Fatalf("%v: %+v", err, run)
	}
	return out
}

// A cancel ends what the check started, also in a session of its own, tells who
// waits, gives the place to the next, and is no failure to try again. What had
// passed stays valid.
func TestCancelEndsARunningClose(t *testing.T) {
	for name, slow := range map[string]string{
		"ends when told":   `echo $$ >> %[1]s/slow; setsid sh -c 'echo $$ >> %[1]s/slow; exec sleep 60' & echo half > %[1]s/half; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`,
		"ignores the stop": `trap '' TERM; echo $$ >> %[1]s/slow; setsid sh -c 'trap "" TERM; echo $$ >> %[1]s/slow; while [ -d %[1]s ]; do sleep 0.05; done' & while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, out, data, a := slowProject(t, slow, "")
			p := startProcess(t, a, data, "--parallel=1")
			run := p.ask(t, "close", dir, nil)
			next := p.ask(t, "check", dir, map[string]any{"only": "quick"})
			if next.Position != 1 {
				t.Fatalf("%+v", next)
			}
			eventually(t, "slow runs", func() bool { return len(entries(out+"/slow")) == 2 })
			told, at := make(chan *Run, 1), time.Time{}
			go func() {
				got := p.ask(t, "wait", dir, map[string]any{"run": run.ID})
				at = time.Now()
				told <- got
			}()
			time.Sleep(100 * time.Millisecond)

			started := time.Now()
			if got := p.ask(t, "cancel", dir, map[string]any{"run": run.ID}); got.State != "cancelled" || got.CancelledBy != "Leticia" || alive(out+"/slow") {
				t.Fatalf("still there %v: %+v", alive(out+"/slow"), got)
			}
			// Whoever waits does not wait for the processes to end.
			if got := <-told; got.State != "cancelled" || got.Result != nil || at.Sub(started) > 1500*time.Millisecond {
				t.Fatalf("told after %s: %+v", at.Sub(started), got)
			}
			// The place is free once nothing of it is left: the next one uses it.
			if got := p.ask(t, "wait", dir, map[string]any{"run": next.ID}); got.ExitCode != 0 || got.State != "done" {
				t.Fatalf("%+v", got)
			}
			if took := time.Since(started); took > 10*time.Second {
				t.Fatalf("took %s", took)
			}
			if n := len(entries(out + "/slow")); n != 2 {
				t.Fatalf("the cancelled check was tried again: %d starts", n)
			}
			if left := entriesOf(filepath.Join(data, "running")); len(left) != 0 {
				t.Fatalf("records left: %v", left)
			}
			write(t, out, map[string]string{"go": ""})
			again := p.ask(t, "close", dir, nil)
			got := p.ask(t, "wait", dir, map[string]any{"run": again.ID})
			if again.ID == run.ID || got.ExitCode != 0 || len(entries(out+"/quick")) != 1 {
				t.Fatalf("quick ran %d times: %+v", len(entries(out+"/quick")), got)
			}
		})
	}
}

// A new close of the same checkout waits until nothing of the cancelled one is
// left, also with a free place.
func TestACloseWaitsForACancelledOne(t *testing.T) {
	t.Parallel()
	dir, out, data, a := slowProject(t, `for p in $(cat %[1]s/slow 2>/dev/null); do kill -0 $p 2>/dev/null && echo $p >> %[1]s/overlap; done; trap '' TERM; echo $$ >> %[1]s/slow; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`, "")
	p := startProcess(t, a, data, "--parallel=2")
	run := p.ask(t, "close", dir, nil)
	eventually(t, "slow runs", func() bool { return len(entries(out+"/slow")) == 1 })
	go p.askAs("a1", "cancel", dir, map[string]any{"run": run.ID})
	var again *Run
	eventually(t, "another close is asked for", func() bool { again = p.ask(t, "close", dir, nil); return again.ID != run.ID })
	if !alive(out + "/slow") {
		t.Fatal("the check had ended: this proves nothing")
	}
	eventually(t, "slow runs again", func() bool { return len(entries(out+"/slow")) == 2 })
	write(t, out, map[string]string{"go": ""})
	if got := p.ask(t, "wait", dir, map[string]any{"run": again.ID}); got.ExitCode != 0 || len(entries(out+"/overlap")) != 0 {
		t.Fatalf("beside %v: %+v", entries(out+"/overlap"), got)
	}
}

// Cancelled, and the process killed before the check had ended: the next start
// ends it and does not go on with the run.
func TestACancelledRunIsNotResumed(t *testing.T) {
	for _, waits := range []bool{false, true} {
		t.Run(fmt.Sprintf("waiting %v", waits), func(t *testing.T) {
			t.Parallel()
			dir, out, data, a := slowProject(t, `trap '' TERM; echo $$ >> %[1]s/slow; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`, "")
			p := startProcess(t, a, data, "--parallel=1")
			run := p.ask(t, "close", dir, nil)
			eventually(t, "slow runs", func() bool { return len(entries(out+"/slow")) == 1 })
			which := run
			if waits {
				which = p.ask(t, "check", dir, map[string]any{"only": "quick"})
			}
			go p.askAs("a1", "cancel", dir, map[string]any{"run": which.ID})
			eventually(t, "the cancel is saved", func() bool { return cancelled(data, which.ID) })
			p.end(t, syscall.SIGKILL, true)
			if !alive(out + "/slow") {
				t.Fatal("the check had ended: this proves nothing")
			}
			p = startProcess(t, a, data, "--parallel=1")
			if waits {
				eventually(t, "the close goes on", func() bool { return len(entries(out+"/slow")) == 2 })
				write(t, out, map[string]string{"go": ""})
				if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 {
					t.Fatalf("%+v", got)
				}
			} else {
				eventually(t, "the check is ended", func() bool { return !alive(out + "/slow") })
			}
			if got := p.ask(t, "wait", dir, map[string]any{"run": which.ID}); got.State != "cancelled" || got.CancelledBy != "Leticia" {
				t.Fatalf("%+v", got)
			}
			if quick, slow := len(entries(out+"/quick")), len(entries(out+"/slow")); quick != 1 || slow != 1+btoi(waits) {
				t.Fatalf("quick ran %d times, slow %d", quick, slow)
			}
		})
	}
}

func cancelled(data, id string) bool {
	b, _ := os.ReadFile(filepath.Join(data, "runs", id+".json"))
	saved, ok := readRun(b)
	return ok && saved.State == "cancelled"
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// The app has no way to stop a review, so the one a cancelled close asked for
// goes on. The next close of the commit reads it, whatever it says, and asks for
// no other one.
func TestTheReviewOfACancelledClose(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict string // when the next close reads it
		early   bool   // cancelled before the app answered the request
		moved   bool   // the next close is of another commit
		ended   bool   // it said so before the next close
		asked   int
		code    int
	}{
		{name: "passes later", verdict: "PASS", asked: 1},
		{name: "says FIX", verdict: "FIX", asked: 1, code: 1},
		{name: "had said FIX by then", verdict: "FIX", ended: true, asked: 1, code: 1},
		{name: "asked for, not answered yet", verdict: "PASS", early: true, asked: 1},
		{name: "of an older commit", verdict: "PASS", moved: true, asked: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, out, data, a := slowProject(t, "true", withReview)
			a.set(func() {
				a.verdict = ""
				if tc.early {
					a.hold = make(chan struct{})
				}
			})
			p := startProcess(t, a, data)
			run := p.ask(t, "close", dir, nil)
			eventually(t, "the review is asked for", func() bool {
				a.mu.Lock()
				defer a.mu.Unlock()
				return len(a.asked) == 1 && (tc.early || a.reads > 0)
			})
			if status := p.ask(t, "status", dir, nil); len(status.Runs) != 1 || status.Runs[0].Now != nil {
				t.Fatalf("no check runs now: %+v", status.Runs)
			}
			p.ask(t, "cancel", dir, map[string]any{"run": run.ID})
			if !tc.early { // it does not stay until the review ends
				check := p.ask(t, "check", dir, map[string]any{"only": "quick"})
				if got := p.ask(t, "wait", dir, map[string]any{"run": check.ID}); got.State != "done" {
					t.Fatalf("the checkout is still held: %+v", got)
				}
			}
			if tc.moved {
				git(t, dir, "commit", "--allow-empty", "-qm", "next")
			}
			if tc.ended {
				a.set(func() { a.verdict = tc.verdict })
			}
			again := p.ask(t, "close", dir, nil)
			if tc.early {
				time.Sleep(200 * time.Millisecond)
				a.set(func() { close(a.hold); a.hold = nil })
			}
			if !tc.ended { // it waits for the review that still runs
				a.set(func() { a.reads = 0 })
				eventually(t, "the review is read", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.reads > 0 })
			}
			a.set(func() { a.verdict = tc.verdict })
			got := p.ask(t, "wait", dir, map[string]any{"run": again.ID})
			read := result(t, got)
			if got.State != "done" || got.ExitCode != tc.code || read.Review.Verdict != tc.verdict || read.Review.ID != "review_"+strconv.Itoa(tc.asked) || len(a.asked) != tc.asked {
				t.Fatalf("%d reviews, exit %d: %s", len(a.asked), got.ExitCode, got.Result)
			}
			if n := len(entries(out + "/quick")); n != 1 {
				t.Fatalf("quick ran %d times", n)
			}
			if tc.code == 0 {
				return
			}
			// Its FIX has been told now. As ever, closing again asks for a new one.
			a.set(func() { a.verdict, a.old = "PASS", map[string]string{"review_1": "FIX"} })
			last := p.ask(t, "close", dir, nil)
			if got := p.ask(t, "wait", dir, map[string]any{"run": last.ID}); got.ExitCode != 0 || len(a.asked) != 2 {
				t.Fatalf("%d reviews: %+v", len(a.asked), got)
			}
		})
	}
}

// Cancelled while the contract's commands write the generated files: the next
// close of the checkout writes them again, unless somebody changed them.
func TestGeneratedFilesOfACancelledClose(t *testing.T) {
	for _, tc := range []struct {
		name, edit, said string
		restart, killed  bool
		slow             bool   // it ignores the stop, and git is too slow to note the files before the kill
		resumed          string // all are killed, and the close is cancelled before it goes on: it "waits" for a place, or the app is "away"
	}{
		{name: "half made"},
		{name: "half made, all killed before it ended", killed: true, said: "1 uncommitted path(s): commit or discard them first"},
		{name: "half made, all killed before it ended, then changed by somebody", killed: true, edit: "made", said: "1 uncommitted path(s): commit or discard them first"},
		{name: "half made, and a restart since", restart: true},
		{name: "half made, then changed by somebody", edit: "made", said: "1 uncommitted path(s): commit or discard them first"},
		{name: "half made beside a change of somebody", edit: "other", said: "2 uncommitted path(s): commit or discard them first"},
		{name: "killed before it noted them", slow: true, said: "1 uncommitted path(s): commit or discard them first"},
		{name: "killed before it noted them, then changed by somebody", slow: true, edit: "made", said: "1 uncommitted path(s): commit or discard them first"},
		{name: "cancelled in the list after a restart", resumed: "waits", said: "1 uncommitted path(s): commit or discard them first"},
		{name: "cancelled in the list after a restart, then changed by somebody", resumed: "waits", edit: "made", said: "1 uncommitted path(s): commit or discard them first"},
		{name: "cancelled before its command after a restart, then changed by somebody", resumed: "away", edit: "made", said: "1 uncommitted path(s): commit or discard them first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, data := t.TempDir(), t.TempDir()
			gen := fmt.Sprintf(`if [ ! -e %[1]s/go ]; then echo half > made; touch %[1]s/ready; sleep 30; fi; echo whole > made`, out)
			if tc.killed || tc.slow {
				gen = "trap '' TERM; " + strings.Replace(gen, "sleep 30", "while [ -d "+out+" ]; do sleep 0.05; done", 1)
			}
			section := fmt.Sprintf(`{"flow":1,"full":"true","checks":{"unit":{"run":"echo x >> %[1]s/unit","when":["change"]},"long":{"run":"while [ -e %[1]s/long ]; do sleep 0.02; done","when":["nothing"]}},"generated":[{"run":%[2]q,"files":["made"]}]}`, out, gen)
			dir := branch(t, section, map[string]string{"made": "whole\n", "other": "theirs\n"})
			a := newApp(t, dir, section)
			if tc.slow {
				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				bin := t.TempDir()
				write(t, bin, map[string]string{"git": fmt.Sprintf("#!/bin/sh\nif [ -e %s/slow ]; then case \" $* \" in *\" status \"*) sleep 3;; esac; fi\nexec %s \"$@\"\n", out, git)})
				if err := os.Chmod(bin+"/git", 0o755); err != nil {
					t.Fatal(err)
				}
				a.env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
			}
			p := startProcess(t, a, data)
			if tc.resumed == "waits" {
				write(t, out, map[string]string{"long": ""})
				t.Cleanup(func() { os.Remove(out + "/long") })
				p.ask(t, "check", dir, map[string]any{"only": "long"})
			}
			run := p.ask(t, "close", dir, nil)
			eventually(t, "the command runs", func() bool { return exists(out + "/ready") })
			if tc.resumed != "" {
				p.end(t, syscall.SIGKILL, false)
				a.set(func() {
					if tc.resumed == "waits" {
						a.settings = func(w http.ResponseWriter) { fmt.Fprint(w, `{"values":{"parallel":"1"}}`) }
					} else {
						a.down = func(path string) bool { return path == "workspaces/w1/project" }
					}
				})
				p = startProcess(t, a, data)
			}
			if tc.slow {
				write(t, out, map[string]string{"slow": ""})
			}
			if tc.killed {
				go p.askAs("a1", "cancel", dir, map[string]any{"run": run.ID})
				eventually(t, "the cancel is saved", func() bool { return cancelled(data, run.ID) })
				p.end(t, syscall.SIGKILL, false)
				p = startProcess(t, a, data)
			} else {
				p.ask(t, "cancel", dir, map[string]any{"run": run.ID})
			}
			if tc.resumed != "" {
				if noted, err := os.ReadFile(filepath.Join(data, "runs", run.ID+".generating")); err != nil || len(noted) != 0 {
					t.Fatalf("the close went on before it was cancelled: %q %v", noted, err)
				}
				a.set(func() { a.down = nil })
				os.Remove(out + "/long")
			}
			write(t, out, map[string]string{"go": ""})
			os.Remove(out + "/slow")
			if tc.edit != "" {
				write(t, dir, map[string]string{tc.edit: "mine"})
			}
			if tc.restart {
				p.end(t, syscall.SIGTERM, false)
				p = startProcess(t, a, data)
			}
			again := p.ask(t, "close", dir, nil)
			got := p.ask(t, "wait", dir, map[string]any{"run": again.ID})
			if read := result(t, got); got.ExitCode != btoi(tc.said != "") || read.Refused != tc.said || len(entries(out+"/unit")) != 1 {
				t.Fatalf("exit %d: %s", got.ExitCode, got.Result)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, tc.edit)); tc.edit != "" && string(b) != "mine" {
				t.Fatalf("somebody's change was lost: %q", b)
			}
			if left := entriesOf(filepath.Join(data, "runs")); len(left) != 2+btoi(tc.resumed == "waits") {
				t.Fatalf("left in runs: %v", left)
			}
		})
	}
}

// The checks and closes of a computer are one list. It keeps its order, with
// what somebody moved, through a restart. A land waits only for the lands of its
// own repository.
func TestOneListForAll(t *testing.T) {
	t.Parallel()
	dir, out, data, a := slowProject(t, "", "")
	a.streams = append(a.streams, hostapi.WorkStream{WorkspaceID: "w1", Branch: "c", AgentID: "a3", AgentName: "Bruna", Creator: "a1"})
	p := startProcess(t, a, data, "--parallel=1")
	first := p.ask(t, "close", dir, nil)
	eventually(t, "slow runs", func() bool { return len(entries(out+"/slow")) == 1 })
	var ids []string
	for i, agent := range []string{"a2", "a1", "a3", "a1"} {
		tree := filepath.Join(out, "tree-"+strconv.Itoa(i))
		git(t, dir, "worktree", "add", "-q", "--detach", tree)
		run, err := p.askAs(agent, "check", tree, map[string]any{"only": "quick"})
		if err != nil || run.Position != i+1 {
			t.Fatalf("%v %+v", err, run)
		}
		ids = append(ids, run.ID)
	}
	// Leticia passes her own and Bruna's, and stops at Wanda's.
	moved := p.ask(t, "next", dir, map[string]any{"run": ids[3]})
	if moved.Position != 2 || moved.Note != "Next is a check by Wanda, which only the person can pass." {
		t.Fatalf("%+v", moved)
	}
	if _, err := p.askAs("a1", "cancel", dir, map[string]any{"run": ids[0]}); err == nil || !strings.HasPrefix(err.Error(), "Only Wanda, who asked for this check") {
		t.Fatal(err)
	}
	if code, said := p.person(t, "/page/runs", map[string]string{"run": ids[2], "action": "next"}); code != 200 {
		t.Fatal(code, said)
	}
	p.ask(t, "cancel", dir, map[string]any{"run": ids[1]})
	order := func() (got string) {
		for _, f := range entriesOf(filepath.Join(data, "runs")) {
			b, _ := os.ReadFile(filepath.Join(data, "runs", f))
			if run, ok := readRun(b); ok && run.waits() {
				got += fmt.Sprintf("%d:%s ", run.Position, map[string]string{ids[0]: "wanda", ids[1]: "leticia", ids[2]: "bruna", ids[3]: "leticia2"}[run.ID])
			}
		}
		return got
	}
	for i := range 2 {
		got := order()
		if !strings.Contains(got, "1:bruna") || !strings.Contains(got, "2:wanda") || !strings.Contains(got, "3:leticia2") || strings.Contains(got, "4:") {
			t.Fatalf("round %d: %s", i, got)
		}
		if i == 0 {
			p.end(t, syscall.SIGTERM, false)
			p = startProcess(t, a, data, "--parallel=1")
			eventually(t, "what ran goes on first", func() bool { return len(entries(out+"/slow")) == 2 })
		}
	}
	write(t, out, map[string]string{"go": ""})
	var ended [5]time.Time
	for i, id := range []string{first.ID, ids[2], ids[0], ids[3]} {
		agent := map[string]string{ids[2]: "a3", ids[0]: "a2"}[id]
		run, err := p.askAs(or(agent, "a1"), "wait", dir, map[string]any{"run": id})
		if err != nil || run.ExitCode != 0 || run.EndedAt == nil {
			t.Fatalf("%d: %v %+v", i, err, run)
		}
		ended[i] = *run.EndedAt
		if i > 0 && ended[i].Before(ended[i-1]) {
			t.Fatalf("%d ended before the one ahead of it", i)
		}
	}
}

// Two lands of different repositories run at once, also while every place is
// taken by a close, and the second of one repository waits.
func TestLandsWaitOnlyForTheirRepository(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	s := held(t, 2, &Run{ID: "c1", Kind: "close"}, &Run{ID: "c2", Kind: "close"}, &Run{ID: "c3", Kind: "close"})
	started, end := make(chan string, 3), make(chan struct{})
	land := func(repository, id string) {
		s.mu.Lock()
		run := &Run{ID: id, Kind: "land", State: "running", StartedAt: time.Now()}
		var turn chan struct{}
		if queue := s.lands[repository]; len(queue) > 0 {
			turn = s.done[queue[len(queue)-1].ID]
		}
		if s.lands == nil {
			s.lands = map[string][]*Run{}
		}
		s.lands[repository] = append(s.lands[repository], run)
		done := make(chan struct{})
		s.runs[id], s.done[id] = run, done
		s.mu.Unlock()
		go s.execute(run, done, turn, startReq{Kind: "land", repository: repository}, func(*Run, startReq) { started <- id; <-end })
	}
	land("one", "a")
	if got := <-started; got != "a" {
		t.Fatal(got)
	}
	land("one", "b")
	land("two", "c")
	select {
	case got := <-started:
		if got != "c" {
			t.Fatalf("%s started beside the land before it", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a land waits for one of another repository, or for a close")
	}
	close(end)
	if got := <-started; got != "b" {
		t.Fatal(got)
	}
	eventually(t, "the lands end", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.lands) == 0 })
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taken != 2 || s.runs["c3"].Position != 1 {
		t.Fatalf("lands took places: %d taken, c3 is %d", s.taken, s.runs["c3"].Position)
	}
}

// Each check is told which run it belongs to, and nobody can make a check in a
// terminal carry another run's name.
func TestAChecksRun(t *testing.T) {
	t.Parallel()
	out, data := t.TempDir(), t.TempDir()
	tell := fmt.Sprintf(`echo "$FLOW_KIND ${FLOW_RUN:-none} ${FLOW_NOW:-clean}" >> %s/told`, out)
	section := fmt.Sprintf(`{"flow":1,"full":%q,"landCommand":"true {branch}","checks":{"tell":{"run":%[1]q,"when":["change"]}}}`, tell)
	dir := branch(t, section, nil)
	p := startProcess(t, newApp(t, dir, section), data)
	var want []string
	for _, kind := range []string{"check", "close", "land"} {
		run := p.ask(t, kind, dir, nil)
		if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 {
			t.Fatalf("%s: %+v", kind, got)
		}
		want = append(want, kind+" "+run.ID+" clean")
		os.RemoveAll(filepath.Join(dir, ".git/picode-devflow")) // no reuse
	}
	exe, _ := os.Executable()
	for _, kind := range []string{"check", "close"} {
		cmd := exec.Command(exe, kind)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "FLOW_TEST_AS_CLI=1", "FLOW_RUN=forged", "FLOW_NOW="+out+"/now", "PICODE_URL=")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
		want = append(want, kind+" none clean")
		os.RemoveAll(filepath.Join(dir, ".git/picode-devflow"))
	}
	b, _ := os.ReadFile(out + "/told")
	if got := strings.Split(strings.TrimSpace(string(b)), "\n"); strings.Join(got, "|") != strings.Join(want, "|") || exists(out+"/now") {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

// While a check runs, wait and status show where it is, to those who may cancel
// it and to nobody else.
func TestWhereARunIs(t *testing.T) {
	t.Parallel()
	dir, out, data, a := slowProject(t, `printf 'line one\nwaiting for 2 of 7: \033[31mthe gate\033[0m of %[1]s\n' ; echo $$ >> %[1]s/slow; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done`, "")
	p := startProcess(t, a, data, "--parallel=1")
	run := p.ask(t, "close", dir, nil)
	eventually(t, "slow runs", func() bool { return len(entries(out+"/slow")) == 1 })
	other := p.ask(t, "check", dir, map[string]any{"only": "quick"})
	line := "waiting for 2 of 7: the gate of " + out
	status := p.ask(t, "status", dir, nil)
	if len(status.Runs) != 2 || status.Runs[0].ID != run.ID || status.Runs[0].Now == nil || status.Runs[0].Now.Check != "slow" || status.Runs[0].Now.Line != line || status.Runs[1].ID != other.ID || status.Runs[1].Position != 1 || status.Runs[1].Now != nil {
		t.Fatalf("%+v", status.Runs)
	}
	text := describeRuns(toolResult{Content: []toolContent{{Text: "On feature."}}}, status.Runs).Content[0].Text
	for _, want := range []string{"On feature.\nChecks and closes you can cancel, or move up with next while they wait:\n- close of feature: running, asked for ", " ago (run " + run.ID + ")\n  At slow for ", ": " + line, "\n- check of feature: waiting, 1st in the list, asked for "} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q in\n%s", want, text)
		}
	}
	if theirs, err := p.askAs("a2", "status", dir, nil); err != nil || len(theirs.Runs) != 0 {
		t.Fatalf("shown to another agent: %v %+v", err, theirs)
	}
	saved, _ := os.ReadFile(filepath.Join(data, "runs", run.ID+".json"))
	if strings.Contains(string(saved), `"now"`) {
		t.Fatalf("the log is in the run's file: %s", saved)
	}
	write(t, out, map[string]string{"go": ""})
	if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 || got.Now != nil {
		t.Fatalf("%+v", got)
	}
	eventually(t, "only the runs' files are left", func() bool { return len(entriesOf(filepath.Join(data, "runs"))) == 2 })
}

func TestTheLastLineOfALog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	long := strings.Repeat("ã", 300)
	for log, want := range map[string]string{
		"":                                 "",
		"$ make x   (attempt 1)":           "",
		"$ make x   (attempt 1)\n":         "",
		"$ make x\nok\n\n  \n":             "ok",
		"$ make x\n10%\r50%\r100%":         "100%",
		"$ make x\n10%\r50%\r   \r":        "50%",
		"$ make x\n\x1b[1;31mred\x1b[0m\n": "red",
		"$ make x\n\x1b]0;title\x07text\n": "text",
		"$ make x\n\x1b]8;;http://a\x1b\\link\x1b]8;;\x1b\\\n": "link",
		"$ make x\na\tb\x00\x08c\n":                            "a bc",
		"$ make x\n\u202eevil\u200b\n":                         "evil",
		"$ make x\nbad \xff\xfe bytes\n":                       "bad  bytes",
		"$ make x\n" + long + "\n":                             clip(long, maxLine),
		"$ make x\n" + strings.Repeat("y", 20<<10):             clip(strings.Repeat("y", 300), maxLine),
		"$ make x\n" + strings.Repeat("y\n", 20<<10) + "end":   "end",
	} {
		if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := lastLine(path); got != want || len([]rune(got)) > maxLine {
			t.Errorf("%.40q: %q, want %q", log, got, want)
		}
	}
	if got := lastLine(path + "/none"); got != "" {
		t.Error(got)
	}
}

// What the tools say of a run that waits, one that was cancelled, and a change.
func TestWhatTheToolsSay(t *testing.T) {
	waits := runResult(&Run{ID: "r1", Kind: "close", State: "running", Position: 2, StartedAt: time.Now()})
	if want := `Waiting: this close is 2nd in the list of checks and closes (run r1). Call wait with run "r1" to keep waiting; do other work meanwhile.`; waits.Content[0].Text != want || waits.IsError || waits.StructuredContent["position"] != 2 {
		t.Errorf("%+v", waits)
	}
	for by, want := range map[string]string{
		"Wanda": "Cancelled by Wanda. This check (run r1) has no result. Start it again if you still need it.",
		"":      "Cancelled by the person. This check (run r1) has no result. Start it again if you still need it.",
	} {
		if got := runResult(&Run{ID: "r1", Kind: "check", State: "cancelled", CancelledBy: by, ExitCode: 1}); got.Content[0].Text != want || !got.IsError || got.StructuredContent["state"] != "cancelled" {
			t.Errorf("%+v", got)
		}
	}
	answer := make(chan any, 1)
	proc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch v := (<-answer).(type) {
		case string:
			http.Error(w, v, http.StatusConflict)
		default:
			writeJSON(w, v)
		}
	}))
	defer proc.Close()
	port, _ := strconv.Atoi(strings.Split(proc.URL, ":")[2])
	data := t.TempDir()
	b, _ := json.Marshal(serveInfo{Port: port})
	write(t, data, map[string]string{"serve.json": string(b)})
	for _, tc := range []struct {
		kind  string
		reply any
		want  string
		bad   bool
	}{
		{"cancel", Run{ID: "r1", Kind: "check", Branch: "feat", State: "cancelled"}, "Cancelled the check of feat (run r1). It has no result. Checks that had already passed stay valid for the same content.", false},
		{"cancel", Run{ID: "r1", Kind: "close", State: "cancelled"}, "Cancelled the close of a detached HEAD (run r1). It has no result. Checks that had already passed stay valid for the same content. A review it had asked for goes on, and the next close of the same commit reads it.", false},
		{"next", Run{ID: "r1", Kind: "close", Branch: "feat", Position: 1}, "The close of feat is now 1st in the list (run r1).", false},
		{"next", Run{ID: "r1", Kind: "close", Branch: "feat", Position: 2, Note: "Next is a close by Caio, which only the person can pass."}, "The close of feat is now 2nd in the list (run r1). Next is a close by Caio, which only the person can pass.", false},
		{"cancel", "This close was already cancelled by Leticia.", "This close was already cancelled by Leticia.", true},
	} {
		answer <- tc.reply
		if got := changeRun(data, startReq{Kind: tc.kind}); got.Content[0].Text != tc.want || got.IsError != tc.bad {
			t.Errorf("%+v", got)
		}
	}
	if got := changeRun(t.TempDir(), startReq{Kind: "cancel"}); !got.IsError || !strings.Contains(got.Content[0].Text, "background process is not running") {
		t.Errorf("%+v", got)
	}
}

// The Queue page shows what waits, in order, with what the person can do to it.
func TestTheQueuePageOrdersRuns(t *testing.T) {
	dir := repo(t)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/me":
			writeJSON(w, hostapi.Identity{APIVersion: 40})
		case "/api/ext/v1/workspaces":
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}}})
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, hostapi.Project{Found: true, Trusted: true, Section: json.RawMessage(`{"flow":1}`)})
		case "/api/ext/v1/agents":
			writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "a1", Name: "Leticia"}, {ID: "a2", Name: "Wanda"}}})
		default:
			writeJSON(w, map[string]any{})
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_EXT_PROXY_SECRET", "page")
	s := held(t, 1,
		&Run{ID: "r", Kind: "close", Branch: "one", Agent: "a1", Workspace: "w1", WorkDir: dir},
		&Run{ID: "far", Kind: "close", Branch: "secret", Agent: "a7", Workspace: "w2"},
		&Run{ID: "b", Kind: "check", Branch: "two", Agent: "a2", Workspace: "w1", WorkDir: dir},
		&Run{ID: "c", Kind: "close", Branch: "three", person: true, Workspace: "w1", WorkDir: dir},
		&Run{ID: "old", Kind: "close", Branch: "one", State: "done", Workspace: "w1", WorkDir: dir},
	)
	log := filepath.Join(s.data, "gate.log")
	write(t, s.data, map[string]string{"gate.log": "$ make\n12 of 40\n"})
	s.info(s.runs["r"]).at("gate", log)
	page := func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path+"?workspace=w1", strings.NewReader(body))
		req.Header.Set("X-PiCode-Proxy-Secret", "page")
		if method == "POST" {
			req.Header.Set("X-PiCode-Person", "1")
		}
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	look := func() string {
		code, body := page("GET", "/page/queue", "")
		var q queueOut
		if err := json.Unmarshal([]byte(body), &q); err != nil || code != 200 || strings.Contains(body, "secret") {
			t.Fatalf("%d %v %s", code, err, body)
		}
		out := ""
		for _, group := range [][]queueRun{q.Running, q.Waiting, q.Verdicts} {
			for _, v := range group {
				out += fmt.Sprintf("%s %s %q %q %d %v; ", v.ID, v.Agent, v.Text, v.Title, v.Place, v.Actions)
			}
			out += "| "
		}
		return out
	}
	verdict := `old  "Not closed" "" 0 []; | `
	s.runs["old"].Result = json.RawMessage(`{"refused":"dirty"}`)
	running := `r Leticia "Running" "gate: 12 of 40" 0 [cancel]; | `
	if got, want := look(), running+`b Wanda "2nd in line" "" 2 [next cancel]; c You "3rd in line" "" 3 [next cancel]; | `+verdict; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	for _, tc := range []struct {
		body string
		code int
		says string
	}{
		{`{"run":"far","action":"cancel"}`, 404, "That run is not in this workspace."},
		{`{"run":"none","action":"next"}`, 404, "That run is not in this workspace."},
		{`{"run":"b","action":"stop"}`, 400, "Name a run, and cancel or next."},
		{`{`, 400, "Name a run, and cancel or next."},
		{`{"run":"r","action":"next"}`, 409, "This close has already started, so there is nothing to move."},
		{`{"run":"old","action":"cancel"}`, 409, "This close had already ended, so nothing was cancelled and its result stays."},
		{`{"run":"c","action":"next"}`, 200, `"ok":true`},
		{`{"run":"b","action":"cancel"}`, 200, `"ok":true`},
		{`{"run":"b","action":"cancel"}`, 409, "This check was already cancelled by the person."},
	} {
		if code, body := page("POST", "/page/runs", tc.body); code != tc.code || !strings.Contains(body, tc.says) {
			t.Errorf("%s: %d %s", tc.body, code, body)
		}
	}
	if got, want := look(), running+`c You "1st in line" "" 1 [cancel]; | b  "Cancelled" "By you" 0 []; `+verdict; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// A cancelled run says nothing of the change: the Board still shows what an
// earlier run found, and that the last close was cancelled.
func TestTheBoardAfterACancel(t *testing.T) {
	head := strings.Repeat("a", 40)
	passed := json.RawMessage(`{"ok":true,"head":"` + head + `","branch":"feat","checks":[{"name":"unit","ok":true}]}`)
	tree := worktree{Path: "/w", Branch: "feat", Head: head}
	for name, tc := range map[string]struct {
		runs          []*Run // newest first
		checks, close state
	}{
		"a close":         {[]*Run{{Kind: "close", State: "cancelled", CancelledBy: "Wanda"}, {Kind: "close", State: "done", Result: passed}}, state{Is: "passed", Text: "Passed 1 of 1"}, state{Is: "none", Text: "Cancelled", Title: "By Wanda"}},
		"a check":         {[]*Run{{Kind: "check", State: "cancelled"}, {Kind: "close", State: "done", Result: passed}}, state{Is: "passed", Text: "Passed 1 of 1"}, state{Is: "closed", Text: "Closed"}},
		"the only run":    {[]*Run{{Kind: "close", State: "cancelled"}}, state{Is: "none", Text: "Cancelled", Title: "By you"}, state{Is: "none", Text: "Cancelled", Title: "By you"}},
		"one that waits":  {[]*Run{{Kind: "close", State: "running", Position: 2}, {Kind: "close", State: "done", Result: passed}}, state{Is: "running", Text: "Waiting · 2nd"}, state{Is: "running", Text: "Waiting · 2nd"}},
		"one that closes": {[]*Run{{Kind: "close", State: "running"}}, state{Is: "running", Text: "Closing"}, state{Is: "running", Text: "Closing…"}},
	} {
		for _, provider := range []string{"", "review"} {
			for _, run := range tc.runs {
				run.Workspace, run.Branch = "w1", "feat"
			}
			row := (&server{}).row(tree, "main", nil, tc.runs, "w1", contract.Review{Provider: provider})
			want := tc.close
			if provider != "" && want.Is == "closed" {
				want = state{Is: "none"} // that one had no review
			}
			if row.Checks != tc.checks || row.Close != want {
				t.Errorf("%s, review by %q: %+v %+v", name, provider, row.Checks, row.Close)
			}
		}
	}
}
