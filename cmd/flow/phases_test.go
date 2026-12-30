package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A Close with checks that wait for the review: "quick" does not, "slow" and
// "late" do. Each says when it ran; slow waits for the file "go" and fails
// while the file "bad" is there.
func TestChecksAfterTheReview(t *testing.T) {
	setup := func(t *testing.T, change string) (dir, out string, a *app, p *process, data string) {
		out, data = t.TempDir(), t.TempDir()
		section := fmt.Sprintf(`{"flow":1,"full":"echo full >> %[1]s/ran","everything":["lock"],"checks":{
"quick":{"run":"echo quick >> %[1]s/ran; [ ! -e %[1]s/wrong ]","when":["change"]},
"slow":{"run":"echo slow >> %[1]s/ran; while [ -d %[1]s ] && [ ! -e %[1]s/go ]; do sleep 0.02; done; [ ! -e %[1]s/bad ]","when":["change"],"after":"review"},
"late":{"run":"echo late >> %[1]s/ran","when":["change"],"after":"review"}},
"review":{"provider":"review","on":"close","require":"PASS"}}`, out)
		dir = repo(t)
		write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + section + `}}`})
		git(t, dir, "commit", "-qam", "contract")
		git(t, dir, "switch", "-qc", "feature")
		write(t, dir, map[string]string{change: "test"})
		git(t, dir, "add", change)
		git(t, dir, "commit", "-qm", "change")
		a = newApp(t, dir, section)
		return dir, out, a, startProcess(t, a, data), data
	}
	closed := func(t *testing.T, p *process, dir string, code int) closeOut {
		t.Helper()
		run := p.ask(t, "close", dir, nil)
		run = p.ask(t, "wait", dir, map[string]any{"run": run.ID})
		var got closeOut
		if run.State != "done" || run.ExitCode != code || json.Unmarshal(run.Result, &got) != nil || got.OK != (code == 0) {
			t.Fatalf("want exit %d: %+v\n%s", code, run, run.Result)
		}
		return got
	}
	ran := func(t *testing.T, out string, want ...string) {
		t.Helper()
		if got := entries(out + "/ran"); !slices.Equal(got, want) {
			t.Fatalf("ran %v, want %v", got, want)
		}
	}
	asked := func(a *app) int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.asked) }
	names := func(cs []checkOut) (out []string) {
		for _, c := range cs {
			out = append(out, c.Name)
		}
		return out
	}

	t.Run("they start once it passed", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, _ := setup(t, "change")
		a.set(func() { a.verdict = "" })
		write(t, out, map[string]string{"go": ""})
		run := p.ask(t, "close", dir, nil)
		eventually(t, "the review is read", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.reads > 1 })
		ran(t, out, "quick")
		a.set(func() { a.verdict = "PASS" })
		run = p.ask(t, "wait", dir, map[string]any{"run": run.ID})
		var got closeOut
		json.Unmarshal(run.Result, &got)
		if run.ExitCode != 0 || !got.OK || !strings.HasPrefix(got.Next, "ready to land. Review review_") || !strings.Contains(got.Next, "a message to the builder") || len(got.Waiting) != 0 || !slices.Equal(names(got.Checks), []string{"quick", "late", "slow"}) {
			t.Fatalf("%+v %s", run, run.Result)
		}
		ran(t, out, "quick", "late", "slow")
	})
	t.Run("a quick check that fails asks for no review", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, _ := setup(t, "change")
		write(t, out, map[string]string{"wrong": ""})
		got := closed(t, p, dir, 1)
		ran(t, out, "quick", "quick") // a failed check is tried twice
		if asked(a) != 0 || !slices.Equal(got.Waiting, []string{"late", "slow"}) {
			t.Fatalf("%d reviews, %+v", asked(a), got)
		}
	})
	t.Run("a FIX runs none of them", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, _ := setup(t, "change")
		a.set(func() { a.verdict = "FIX" })
		got := closed(t, p, dir, 1)
		ran(t, out, "quick")
		var text strings.Builder
		finishClose(&text, got, false, 1)
		if !strings.Contains(text.String(), "late, slow") || !strings.Contains(text.String(), "not run: waits for the review to pass") {
			t.Fatal(text.String())
		}
	})
	t.Run("one that fails keeps the review of the same commit", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, data := setup(t, "change")
		write(t, out, map[string]string{"go": "", "bad": ""})
		got := closed(t, p, dir, 1)
		ran(t, out, "quick", "late", "slow", "slow")
		if got.Review.Verdict != "PASS" || !strings.HasPrefix(got.Next, "The review stays valid for this commit.") || asked(a) != 1 {
			t.Fatalf("%+v, %d reviews", got, asked(a))
		}
		os.Remove(out + "/bad")
		p.end(t, syscall.SIGTERM, false) // the next process reads it from the run's file
		p = startProcess(t, a, data)
		if again := closed(t, p, dir, 0); again.Review.ID != got.Review.ID || asked(a) != 1 {
			t.Fatalf("%+v, %d reviews", again, asked(a))
		}
		ran(t, out, "quick", "late", "slow", "slow", "slow")
		// A new commit is another change, with a review of its own.
		git(t, dir, "commit", "--allow-empty", "-qm", "next")
		closed(t, p, dir, 0)
		if asked(a) != 2 {
			t.Fatalf("%d reviews", asked(a))
		}
	})
	t.Run("a review the app no longer calls a PASS is asked for again", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, _ := setup(t, "change")
		write(t, out, map[string]string{"go": "", "bad": ""})
		closed(t, p, dir, 1)
		a.set(func() { a.verdict = "FIX" })
		if got := closed(t, p, dir, 1); got.Review.Verdict != "FIX" || asked(a) != 2 {
			t.Fatalf("%+v, %d reviews", got.Review, asked(a))
		}
	})
	t.Run("the full gate waits, and the quick checks go before it", func(t *testing.T) {
		t.Parallel()
		dir, out, _, p, _ := setup(t, "lock")
		got := closed(t, p, dir, 0)
		ran(t, out, "quick", "full")
		if !slices.Equal(names(got.Checks), []string{"quick", "full"}) {
			t.Fatal(names(got.Checks))
		}
	})
	t.Run("a PASS that cannot be read asks for no other review", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, _ := setup(t, "change")
		write(t, out, map[string]string{"go": "", "bad": ""})
		first := closed(t, p, dir, 1)
		os.Remove(out + "/bad")
		a.set(func() { a.fail = 1; a.verdict = "FIX"; a.old = map[string]string{"review_1": "PASS"} })
		if got := closed(t, p, dir, 1); asked(a) != 1 || len(got.Findings) != 1 || !strings.Contains(got.Findings[0].Message, "Could not read review review_1") {
			t.Fatalf("%+v, %d reviews", got.Findings, asked(a))
		}
		if got := closed(t, p, dir, 0); asked(a) != 1 || got.Review.ID != first.Review.ID {
			t.Fatalf("%+v, %d reviews", got.Review, asked(a))
		}
	})
	t.Run("an older PASS does not answer for a newer FIX", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, _ := setup(t, "change")
		write(t, out, map[string]string{"go": "", "bad": ""})
		closed(t, p, dir, 1)
		os.Remove(out + "/bad")
		a.set(func() { a.verdict = "FIX" })
		closed(t, p, dir, 1)
		a.set(func() { a.old = map[string]string{"review_1": "PASS"} })
		if got := closed(t, p, dir, 1); got.Review.ID == "review_1" || got.Review.Verdict != "FIX" {
			t.Fatalf("%+v", got.Review)
		}
	})
	t.Run("restarts that end the close keep its PASS", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, data := setup(t, "change")
		run := p.ask(t, "close", dir, nil)
		for i := 1; i <= resumeTimes+1; i++ {
			eventually(t, "slow starts", func() bool { return count(entries(out+"/ran"), "slow") == i })
			p.end(t, syscall.SIGTERM, false)
			p = startProcess(t, a, data)
		}
		if run = p.ask(t, "wait", dir, map[string]any{"run": run.ID}); run.State != "interrupted" {
			t.Fatalf("%+v", run)
		}
		p.end(t, syscall.SIGTERM, false) // it is in the run's file, not in memory
		p = startProcess(t, a, data)
		write(t, out, map[string]string{"go": ""})
		if closed(t, p, dir, 0); asked(a) != 1 {
			t.Fatalf("%d reviews", asked(a))
		}
	})
	t.Run("only the checks that waited count", func(t *testing.T) {
		t.Parallel()
		dir, out, a, p, _ := setup(t, "change")
		write(t, out, map[string]string{"go": ""})
		a.set(func() { a.verdict = "" })
		run := p.ask(t, "close", dir, nil)
		eventually(t, "the review is read", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.reads > 0 })
		b, _ := os.ReadFile(dir + "/.picode.json")
		git(t, dir, "update-index", "--assume-unchanged", ".picode.json")
		write(t, dir, map[string]string{".picode.json": strings.Replace(string(b), `"slow":{`, `"other":{"run":"true","when":["change"],"after":"review"},"slow":{"only":"full",`, 1)})
		a.set(func() { a.verdict = "PASS" })
		run = p.ask(t, "wait", dir, map[string]any{"run": run.ID})
		if run.ExitCode != 1 || !strings.Contains(string(run.Result), "after the review (late, other) are not the ones that waited for it (late, slow)") {
			t.Fatalf("%+v %s", run, run.Result)
		}
	})
	t.Run("killed alone, its check ends with it", func(t *testing.T) {
		t.Parallel()
		dir, out, _, p, data := setup(t, "change")
		run := p.ask(t, "close", dir, nil)
		eventually(t, "slow starts", func() bool { return slices.Contains(entries(out+"/ran"), "slow") })
		left, _ := filepath.Glob(filepath.Join(data, "running", "*.json"))
		var r struct{ Owner, Leader struct{ PID int } }
		if len(left) != 1 {
			t.Fatalf("records %v", left)
		}
		b, _ := os.ReadFile(left[0])
		if json.Unmarshal(b, &r); r.Owner.PID < 2 || r.Leader.PID < 2 {
			t.Fatalf("%s", b)
		}
		syscall.Kill(r.Owner.PID, syscall.SIGKILL)
		run = p.ask(t, "wait", dir, map[string]any{"run": run.ID})
		if !strings.HasSuffix(run.Stderr, "The close was killed (signal 9, killed) before it ended, so it has no result. Start it again.") {
			t.Errorf("said %q", run.Stderr)
		}
		// Killed, it stays in the list of processes until the system clears it.
		eventually(t, "its check is gone", func() bool { return syscall.Kill(-r.Leader.PID, 0) != nil })
		if run.ExitCode != 1 || len(entriesOf(filepath.Join(data, "running"))) != 0 {
			t.Fatalf("%+v, records %v", run, entriesOf(filepath.Join(data, "running")))
		}
	})
	for name, change := range map[string]func(t *testing.T, a *app, dir string){
		"a new commit":     func(t *testing.T, _ *app, dir string) { git(t, dir, "commit", "--allow-empty", "-qm", "next") },
		"an edited file":   func(t *testing.T, _ *app, dir string) { write(t, dir, map[string]string{"change": "edited"}) },
		"another contract": func(_ *testing.T, a *app, _ string) { a.set(func() { a.digest = "other" }) },
	} {
		t.Run(name+" while they run ends it", func(t *testing.T) {
			t.Parallel()
			dir, out, a, p, _ := setup(t, "change")
			run := p.ask(t, "close", dir, nil)
			eventually(t, "slow starts", func() bool { return slices.Contains(entries(out+"/ran"), "slow") })
			change(t, a, dir)
			write(t, out, map[string]string{"go": ""})
			run = p.ask(t, "wait", dir, map[string]any{"run": run.ID})
			if run.State != "done" || run.ExitCode != 1 || !strings.Contains(string(run.Result), " changed") {
				t.Fatalf("%+v %s", run, run.Result)
			}
		})
	}
	for name, sig := range map[string]syscall.Signal{"told to stop": syscall.SIGTERM, "killed": syscall.SIGKILL} {
		t.Run("the process is "+name+" while they run", func(t *testing.T) {
			t.Parallel()
			dir, out, a, p, data := setup(t, "change")
			run := p.ask(t, "close", dir, nil)
			eventually(t, "slow starts", func() bool { return slices.Contains(entries(out+"/ran"), "slow") })
			p.end(t, sig, true)
			p = startProcess(t, a, data)
			eventually(t, "slow starts again", func() bool { return len(entries(out+"/ran")) == 4 })
			write(t, out, map[string]string{"go": ""})
			id := run.ID
			run = p.ask(t, "wait", dir, map[string]any{"run": id})
			if run.ID != id || run.State != "done" || run.ExitCode != 0 || asked(a) != 1 {
				t.Fatalf("%+v %s, %d reviews", run, run.Result, asked(a))
			}
			ran(t, out, "quick", "late", "slow", "slow")
			if left := entriesOf(filepath.Join(data, "running")); len(left) != 0 {
				t.Fatalf("records left: %v", left)
			}
		})
	}
}

func count(all []string, one string) (n int) {
	for _, s := range all {
		if s == one {
			n++
		}
	}
	return n
}

func TestTheBoardNamesWhatWaits(t *testing.T) {
	for name, c := range map[string]struct {
		result string
		code   int
		want   state
	}{
		"some passed":     {`{"checks":[{"name":"quick","ok":true}],"waiting":["late","slow"]}`, 1, state{Is: "owed", Text: "Not run · late, slow", Title: "Passed 1 of 3. The rest run once the review passes."}},
		"all wait":        {`{"checks":[],"waiting":["slow"]}`, 1, state{Is: "owed", Text: "Not run · slow", Title: "Passed 0 of 1. The rest run once the review passes."}},
		"a quick failure": {`{"checks":[{"name":"quick","ok":false}],"waiting":["slow"]}`, 1, state{Is: "failed", Text: "Failed · quick"}},
		"cut after it":    {`{"checks":[{"name":"quick","ok":true}],"waiting":["slow"],"review":{"id":"review_1","verdict":"PASS"}}`, 1, state{Is: "owed", Text: "Not run · slow", Title: "Passed 1 of 2. The rest were cut short after the review passed. Close again."}},
		"after a FIX":     {`{"checks":[{"name":"quick","ok":true}],"waiting":["slow"],"review":{"id":"review_1","verdict":"FIX"}}`, 1, state{Is: "owed", Text: "Not run · slow", Title: "Passed 1 of 2. The rest run once the review passes."}},
		"refused":         {`{"checks":[],"refused":"dirty"}`, 1, state{Is: "none", Text: "No checks ran"}},
		"all ran":         {`{"checks":[{"name":"quick","ok":true},{"name":"slow","ok":true}]}`, 0, state{Is: "passed", Text: "Passed 2 of 2"}},
	} {
		if got := checkState(&Run{Kind: "close", State: "done", ExitCode: c.code, Result: json.RawMessage(c.result)}); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

// In a terminal the second half of a close would read as a whole one, also when
// somebody names their shell as the background process.
func TestAfterReviewIsNotForATerminal(t *testing.T) {
	exe, _ := os.Executable()
	dir := branch(t, `{"flow":1,"checks":{"go":{"run":"false","when":["change"]}}}`, nil)
	for _, script := range []string{`"$0" close --after-review; exit $?`, `FLOW_SERVER_PID=$$ "$0" close --after-review; exit $?`} {
		cmd := exec.Command("/bin/sh", "-c", script, exe)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "FLOW_TEST_AS_CLI=1")
		b, err := cmd.CombinedOutput()
		if err == nil || strings.Contains(string(b), "✓") || !strings.Contains(string(b), "only for Dev flow's background process") {
			t.Fatalf("%s: %v: %s", script, err, b)
		}
	}
}

// The time limit of the full gate reaches its command, and no other check's.
func TestTheFullGateHasItsTimeLimit(t *testing.T) {
	unit := minute
	minute = 300 * time.Millisecond
	defer func() { minute = unit }()
	for limit, want := range map[string]bool{`"fullTimeoutMin":1,`: true, "": false} {
		dir := branch(t, `{"flow":1,`+limit+`"full":"sleep 1","checks":{"go":{"run":"sleep 1"}}}`, nil)
		s, err := openSessionIn(dir, false, "")
		if err != nil {
			t.Fatal(err)
		}
		got := s.runChecks([]string{"full", "go"}, false, nil)
		if len(got) != 2 || got[0].TimedOut != want || got[0].OK == want || !got[1].OK {
			t.Errorf("%q: %+v", limit, got)
		}
	}
}
