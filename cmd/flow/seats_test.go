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
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// The person's choice reaches the list, and nothing but a choice does.
func TestThePersonChoosesThePlaces(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		waits        string
	}{
		{"one", `{"values":{"parallel":"1"}}`, "b c d"},
		{"four", `{"values":{"parallel":"4"}}`, ""},
		{"three", `{"values":{"parallel":"3","reviewer1_cli":"codex"}}`, "d"},
		{"never chosen", `{"values":{}}`, "c d"},
		{"too many", `{"values":{"parallel":"40"}}`, "c d"},
		{"none", `{"values":{"parallel":"0"}}`, "c d"},
		{"not a number", `{"values":{"parallel":"many"}}`, "c d"},
		{"of another type", `{"values":{"parallel":4}}`, "c d"},
		{"refused", "", "c d"},
	} {
		host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/ext/v1/settings" {
				return // an announcement
			}
			if tc.answer == "" {
				http.Error(w, `{"error":"no"}`, http.StatusForbidden)
				return
			}
			fmt.Fprint(w, tc.answer)
		}))
		t.Setenv("PICODE_URL", host.URL)
		t.Setenv("PICODE_EXT_TOKEN", "test")
		t.Setenv("PICODE_CA_FILE", "")
		s := held(t, 1, &Run{ID: "a", Kind: "close"}, &Run{ID: "b", Kind: "check"}, &Run{ID: "c", Kind: "close"}, &Run{ID: "d", Kind: "close"})
		if got := s.line(t); got != "b c d" {
			t.Fatalf("%s: before the app answers %q waits", tc.name, got)
		}
		s.askPlaces(hostapi.FromEnv())
		if got := s.line(t); got != tc.waits {
			t.Errorf("%s: %q waits, not %q", tc.name, got, tc.waits)
		}
		host.Close()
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
	if got := describeTrustChanges(changed, old); !strings.Contains(got, "will keep its place while it only waits") {
		t.Error(got)
	}
}

// With one place, a check that waits in the project's line lets the next one
// run, and goes on beside it when its turn comes. Without the words in the
// contract it keeps the place.
func TestACheckThatWaitsLetsTheNextOneRun(t *testing.T) {
	t.Parallel()
	for _, words := range []string{": waiting", ""} {
		out, data := t.TempDir(), t.TempDir()
		until := func(file string) string {
			return fmt.Sprintf(`while [ -d %[1]s ] && [ ! -e %[1]s/%[2]s ]; do sleep 0.02; done`, out, file)
		}
		slow := `echo 'gate: waiting for a slot, 2nd of 3 in line'; ` + until("turn") + `; echo 'gate: go'; ` + until("end")
		next := fmt.Sprintf(`echo x >> %s/next; `, out) + until("next-end")
		section := fmt.Sprintf(`{"flow":1,"waitLine":%q,"checks":{"slow":{"run":%q},"next":{"run":%q},"last":{"run":"true"}}}`, words, slow, next)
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
		third := p.ask(t, "check", dir, map[string]any{"only": "last"})
		touch("turn")
		eventually(t, "slow goes on", func() bool {
			at := where(first.ID)
			return at != nil && at.Now != nil && at.Now.Line == "gate: go"
		})
		time.Sleep(2 * waitLook) // it has its place again
		touch("next-end")
		if got := p.ask(t, "wait", dir, map[string]any{"run": second.ID}); got.ExitCode != 0 {
			t.Fatalf("%+v", got)
		}
		if at := where(third.ID); at == nil || at.Position != 1 {
			t.Fatalf("a third one runs beside the first, which has the only place again: %+v", at)
		}
		touch("end")
		for _, run := range []*Run{first, second, third} {
			if got := p.ask(t, "wait", dir, map[string]any{"run": run.ID}); got.ExitCode != 0 {
				t.Fatalf("%+v", got)
			}
		}
	}
}
