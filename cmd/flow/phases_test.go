package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// A Close with checks that wait for the review: "quick" does not, "slow" and
// "late" do. Each says when it ran; slow waits for the file "go" and fails
// while the file "bad" is there.
func TestChecksAfterTheReview(t *testing.T) {
	setup := func(t *testing.T, change string) (dir, out string, a *app, p *process, data string) {
		out, data = t.TempDir(), t.TempDir()
		section := fmt.Sprintf(`{"flow":1,"full":"echo full >> %[1]s/ran","everything":["lock"],"checks":{
"quick":{"run":"echo quick >> %[1]s/ran; [ ! -e %[1]s/wrong ]","when":["change"]},
"slow":{"run":"echo slow >> %[1]s/ran; while [ ! -e %[1]s/go ]; do sleep 0.02; done; [ ! -e %[1]s/bad ]","when":["change"],"after":"review"},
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
		if run.ExitCode != 0 || !got.OK || got.Next != "ready to land" || len(got.Waiting) != 0 || !slices.Equal(names(got.Checks), []string{"quick", "late", "slow"}) {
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
