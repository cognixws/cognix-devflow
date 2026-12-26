package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// The person's choice reaches the list, and nothing but a choice does. Until
// the app answers one run goes at a time, however often it has to be asked.
func TestThePersonChoosesThePlaces(t *testing.T) {
	for _, tc := range []struct {
		name, waits string
		answers     []string // "" is a refusal
	}{
		{"one", "b c d", []string{`{"values":{"parallel":"1"}}`}},
		{"four", "", []string{`{"values":{"parallel":"4"}}`}},
		{"three", "d", []string{`{"values":{"parallel":"3","reviewer1_cli":"codex"}}`}},
		{"never chosen", "c d", []string{`{"values":{}}`}},
		{"too many", "c d", []string{`{"values":{"parallel":"40"}}`}},
		{"none", "c d", []string{`{"values":{"parallel":"0"}}`}},
		{"not a number", "c d", []string{`{"values":{"parallel":"many"}}`}},
		{"of another type", "c d", []string{`{"values":{"parallel":4}}`}},
		{"refused twice", "d", []string{"", "", `{"values":{"parallel":"3"}}`}},
	} {
		var s *server
		asked := 0
		host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/ext/v1/settings" {
				return // an announcement
			}
			s.mu.Lock()
			got := s.line(t)
			s.mu.Unlock()
			if got != "b c d" {
				t.Errorf("%s: before the app answers %q waits", tc.name, got)
			}
			answer := tc.answers[min(asked, len(tc.answers)-1)]
			asked++
			if answer == "" {
				http.Error(w, `{"error":"no"}`, http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, answer)
		}))
		t.Setenv("PICODE_URL", host.URL)
		t.Setenv("PICODE_EXT_TOKEN", "test")
		t.Setenv("PICODE_CA_FILE", "")
		s = held(t, 1, &Run{ID: "a", Kind: "close"}, &Run{ID: "b", Kind: "check"}, &Run{ID: "c", Kind: "close"}, &Run{ID: "d", Kind: "close"})
		s.askPause = time.Millisecond
		s.askPlaces(hostapi.FromEnv())
		if got := s.line(t); got != tc.waits || asked != len(tc.answers) {
			t.Errorf("%s: %q waits, not %q, and the app was asked %d times", tc.name, got, tc.waits, asked)
		}
		host.Close()
	}
}

// The process that COGNIX[WS] starts reads the choice by itself.
func TestTheProcessReadsThePlaces(t *testing.T) {
	t.Parallel()
	out, answer := t.TempDir(), make(chan struct{})
	run := fmt.Sprintf(`while [ -d %[1]s ] && [ ! -e %[1]s/end ]; do sleep 0.02; done`, out)
	section := fmt.Sprintf(`{"flow":1,"checks":{"a":{"run":%[1]q},"b":{"run":%[1]q},"c":{"run":%[1]q}}}`, run)
	dir := branch(t, section, nil)
	a := newApp(t, dir, section)
	a.set(func() {
		a.settings = func(w http.ResponseWriter) { <-answer; fmt.Fprint(w, `{"values":{"parallel":"3"}}`) }
	})
	answered := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(answered) // or a failure below waits for the app, which waits for it
	p := startProcess(t, a, t.TempDir())
	var runs []*Run
	for i, name := range []string{"a", "b", "c"} {
		runs = append(runs, p.ask(t, "check", dir, map[string]any{"only": name}))
		if runs[i].Position != i {
			t.Errorf("before the app answers %s is %d in the list, not %d", name, runs[i].Position, i)
		}
	}
	answered()
	eventually(t, "three run at once", func() bool {
		status := p.ask(t, "status", dir, nil)
		for _, line := range status.Runs {
			if line.Position != 0 {
				return false
			}
		}
		return len(status.Runs) == 3
	})
	if err := os.WriteFile(out+"/end", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 {
			t.Fatalf("%+v", got)
		}
	}
}

// The form offers what the process accepts.
func TestTheSettingOffersThePlaces(t *testing.T) {
	b, err := os.ReadFile("../../picode-extension.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Settings []struct {
			Key, Type, Default string
			Options            []string
		}
	}
	if err := json.Unmarshal(b, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, field := range manifest.Settings {
		if field.Key != placesSetting {
			continue
		}
		if field.Type != "select" || field.Default != strconv.Itoa(defaultPlaces) || len(field.Options) != mostPlaces {
			t.Fatalf("%+v", field)
		}
		for i, option := range field.Options {
			if got := placesIn(map[string]any{placesSetting: option}); got != i+1 {
				t.Errorf("%s gives %d places", option, got)
			}
		}
		return
	}
	t.Fatal("no such setting")
}

// A run that only waits lends its place. When it goes on it does not wait
// again, and until fewer run than there are places nobody else starts.
func TestAWaitingRunLendsItsPlace(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	list := func() *server {
		return held(t, 2, &Run{ID: "a", Kind: "close"}, &Run{ID: "b", Kind: "close"}, &Run{ID: "c", Kind: "close"}, &Run{ID: "d", Kind: "close"}, &Run{ID: "e", Kind: "close"})
	}
	is := func(s *server, what string, taken int, waits string) {
		t.Helper()
		if s.taken != taken || s.line(t) != waits {
			t.Fatalf("%s: %d places taken and %q waits, not %d and %q", what, s.taken, s.line(t), taken, waits)
		}
	}
	s := list()
	is(s, "at first", 2, "c d e")
	s.lend("a", false)
	is(s, "one that never waited goes on", 2, "c d e")
	s.lend("a", true)
	is(s, "a waits", 2, "d e")
	s.lend("a", true)
	is(s, "a still waits", 2, "d e")
	s.lend("a", false)
	is(s, "a goes on", 3, "d e")
	s.leave("b")
	is(s, "b ends", 2, "d e")
	s.leave("a")
	is(s, "a ends", 2, "e")
	s.lend("a", true)
	s.lend("e", true)
	is(s, "neither one that ended nor one in the list has a place to give", 2, "e")

	s = list()
	s.lend("a", true)
	s.leave("a")
	is(s, "one that ends while it waits gives nothing twice", 2, "d e")

	s = list()
	s.lend("a", true)
	if _, err := s.cancel("a", actor{person: true}); err != nil {
		t.Fatal(err)
	}
	s.lend("a", false)
	s.leave("a")
	is(s, "nor one that is cancelled while it waits", 2, "d e")

	s = list()
	s.active["a"].cancelled = true // and its command is still ending
	s.lend("a", true)
	is(s, "a cancelled one keeps its place until nothing of it is left", 2, "c d e")
	s.leave("a")
	is(s, "then the next one has it", 2, "d e")
}

// Words that are in every line lend every place, so there is an end to it.
func TestOnlySoManyLendTheirPlace(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	runs := make([]*Run, mostLent+4)
	for i := range runs {
		runs[i] = &Run{ID: fmt.Sprintf("r%02d", i), Kind: "check"}
	}
	s := held(t, 1, runs...)
	for _, run := range runs {
		s.lend(run.ID, true)
	}
	if s.taken != 1 || len(s.waiting) != 3 {
		t.Fatalf("%d places taken and %d wait, not 1 and 3", s.taken, len(s.waiting))
	}
	s.leave("r00")
	s.lend(runs[mostLent].ID, true)
	if s.taken != 1 || len(s.waiting) != 2 {
		t.Fatalf("after one ended: %d places taken and %d wait, not 1 and 2", s.taken, len(s.waiting))
	}
}

func TestOnlyTheTrustedContractSaysHowAWaitLooks(t *testing.T) {
	section := json.RawMessage(`{"flow":1,"waitLine":": waiting"}`)
	for _, tc := range []struct {
		project hostapi.Project
		want    string
	}{
		{hostapi.Project{Found: true, Trusted: true, Section: section}, ": waiting"},
		{hostapi.Project{Found: true, Section: section}, ""},
		{hostapi.Project{Found: true, Trusted: true, Section: json.RawMessage(`{"flow":1}`)}, ""},
		{hostapi.Project{Found: true, Trusted: true, Section: json.RawMessage(`{"flow":9,"waitLine":"x"}`)}, ""},
		{hostapi.Project{}, ""},
	} {
		if got := waitLine(tc.project); got != tc.want {
			t.Errorf("%s: %q", tc.project.Section, got)
		}
	}
	old, changed := &contract.Contract{}, &contract.Contract{WaitLine: ": waiting"}
	if got := describeTrustChanges(old, changed); !strings.Contains(got, `has ": waiting" in it`) {
		t.Error(got)
	}
	if got := describeTrustChanges(old, &contract.Contract{WorkLine: "node line.mjs"}); !strings.Contains(got, "Command that lists the project's line") || !strings.Contains(got, "node line.mjs") {
		t.Error(got)
	}
	if got := describeTrustChanges(changed, old); !strings.Contains(got, "will keep its place while it only waits") {
		t.Error(got)
	}
}

// The last line of the check decides, line by line.
func TestTheLastLineDecides(t *testing.T) {
	t.Setenv("PICODE_URL", "")
	a, b := &Run{ID: "a", Kind: "close"}, &Run{ID: "b", Kind: "close"}
	s := held(t, 1, a, b, &Run{ID: "c", Kind: "close"})
	log := filepath.Join(t.TempDir(), "gate.log")
	add := func(line string) {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintln(f, line)
	}
	until := func(what string, taken int, waits string) {
		t.Helper()
		eventually(t, what, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.taken == taken && s.line(t) == waits
		})
	}
	add("$ make gate")
	s.info(a).at("gate", log)
	end := s.follow(&Run{ID: "a", Kind: "close", State: "running"}, ": waiting")
	add("gate: waiting for a slot, 2nd of 3 in line")
	until("b has the place of a", 1, "c")
	add("gate: go")
	until("a goes on beside b", 2, "c")
	add("gate: behind " + strings.Repeat("a-long-name ", 30) + ": waiting")
	until("a waits again, and says so past what an answer shows of a line", 1, "c")
	end()
	if s.taken != 2 || s.line(t) != "c" {
		t.Fatalf("a command that ended while it waited leaves its run without a place: %d taken, %q waits", s.taken, s.line(t))
	}
}

// With one place, a check that waits in the project's line lets the next one
// run. Without the words in the contract it keeps the place.
func TestACheckThatWaitsLetsTheNextOneRun(t *testing.T) {
	t.Parallel()
	for _, words := range []string{": waiting", ""} {
		out, data := t.TempDir(), t.TempDir()
		until := func(file string) string {
			return fmt.Sprintf(`while [ -d %[1]s ] && [ ! -e %[1]s/%[2]s ]; do sleep 0.02; done`, out, file)
		}
		slow := `echo 'gate: waiting for a slot, 2nd of 3 in line'; ` + until("turn") + `; echo 'gate: go'; ` + until("end")
		next := fmt.Sprintf(`echo x >> %s/next; `, out) + until("next-end")
		section := fmt.Sprintf(`{"flow":1,"waitLine":%q,"checks":{"slow":{"run":%q},"next":{"run":%q}}}`, words, slow, next)
		dir := branch(t, section, nil)
		p := startProcess(t, newApp(t, dir, section), data, "--parallel=1")
		touch := func(name string) {
			if err := os.WriteFile(filepath.Join(out, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		where := func(id string) *runLine {
			status := p.ask(t, "status", dir, nil)
			for i := range status.Runs {
				if status.Runs[i].ID == id {
					return &status.Runs[i]
				}
			}
			return nil
		}
		first := p.ask(t, "check", dir, map[string]any{"only": "slow"})
		second := p.ask(t, "check", dir, map[string]any{"only": "next"})
		if words == "" {
			eventually(t, "slow waits", func() bool {
				at := where(first.ID)
				return at != nil && at.Now != nil && strings.Contains(at.Now.Line, "waiting")
			})
			time.Sleep(2 * waitLook)
			if at := where(second.ID); at == nil || at.Position != 1 || exists(out+"/next") {
				t.Fatalf("it gave its place back, and the contract does not say how a wait looks: %+v", at)
			}
			touch("turn")
			touch("end")
			touch("next-end")
			for _, run := range []*Run{first, second} {
				if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 {
					t.Fatalf("%+v", got)
				}
			}
			continue
		}
		eventually(t, "the next one runs beside the one that waits", func() bool { return exists(out + "/next") })
		touch("turn")
		touch("next-end")
		touch("end")
		for _, run := range []*Run{first, second} {
			if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 {
				t.Fatalf("%+v", got)
			}
		}
	}
}

// A kill of everything leaves what the check printed last. The run that goes
// on after it is not waiting while it finds out what to run.
func TestAKilledWaitIsOver(t *testing.T) {
	t.Parallel()
	out, data := t.TempDir(), t.TempDir()
	until := func(file string) string {
		return fmt.Sprintf(`while [ -d %[1]s ] && [ ! -e %[1]s/%[2]s ]; do sleep 0.02; done`, out, file)
	}
	affected := fmt.Sprintf(`echo x >> %s/affected; [ "$(wc -l < %[1]s/affected)" -lt 2 ] || { %s; }`, out, until("found"))
	slow := fmt.Sprintf(`echo 'gate: waiting for a slot'; echo x >> %s/slow; `, out) + until("end") + ` # {affected}`
	section := fmt.Sprintf(`{"flow":1,"waitLine":": waiting","checks":{"slow":{"run":%q,"affected":%q},"next":{"run":%q}}}`, slow, affected, "echo x >> "+out+"/next")
	dir := branch(t, section, nil)
	a := newApp(t, dir, section)
	p := startProcess(t, a, data, "--parallel=1")
	first := p.ask(t, "check", dir, map[string]any{"only": "slow"})
	eventually(t, "slow waits", func() bool { return len(entries(out+"/slow")) == 1 })
	p.end(t, syscall.SIGKILL, false)
	p = startProcess(t, a, data, "--parallel=1")
	eventually(t, "slow is asked for again", func() bool { return len(entries(out+"/affected")) == 2 })
	second := p.ask(t, "check", dir, map[string]any{"only": "next"})
	time.Sleep(2 * waitLook)
	if exists(out + "/next") {
		t.Error("the next one has the place of a run that is not waiting")
	}
	for _, name := range []string{"found", "end"} {
		if err := os.WriteFile(filepath.Join(out, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, run := range []*Run{first, second} {
		if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 {
			t.Fatalf("%+v", got)
		}
	}
}
