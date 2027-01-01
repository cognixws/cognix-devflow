package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
	"github.com/cognixws/cognix-devflow/internal/reuse"
)

// When the folder leaves the change a land is about. Seen on 2027-01-01: the
// agent changed branches 10 seconds after asking, the checks that had passed a
// moment before ran again for 13 minutes on the other branch, and nothing was
// ever asked of the Merge.
//
//	# | what happens                            | outcome
//	1 | nothing; the close passed this commit   | the checks are not run again; asked at once
//	2 | nothing; no check passed yet            | they run, then it is asked
//	3 | another branch, while a check runs      | the check is stopped; nothing is asked; says where the folder went
//	4 | a new commit, while a check runs        | the same; says which commit
//	5 | another branch, once it is asked        | goes on: the Merge has the request
//	6 | another branch, in the moment of asking | says what the Merge took
func TestLandKeepsToItsChange(t *testing.T) {
	old := folderLook
	folderLook = 20 * time.Millisecond
	defer func() { folderLook = old }()
	t.Setenv("PICODE_EXT_TOKEN", "test")
	other := func(t *testing.T, dir string) { git(t, dir, "switch", "-qc", "other") }
	commit := func(t *testing.T, dir string) { git(t, dir, "commit", "--allow-empty", "-qm", "more") }
	for _, r := range []struct {
		name, when string // "check", "asking", "asked"
		passed     bool
		change     func(t *testing.T, dir string)
		ran, asked bool
		says       string
	}{
		{name: "1 the close passed", passed: true, asked: true, says: "landed: feature is on main"},
		{name: "2 nothing passed yet", ran: true, asked: true, says: "landed: feature is on main"},
		{name: "3 another branch", when: "check", change: other, ran: true, says: "the folder went from feature to other"},
		{name: "4 a new commit", when: "check", change: commit, ran: true, says: "the folder moved from "},
		{name: "5 another branch once asked", when: "asked", change: other, passed: true, asked: true, says: "landed: feature is on main"},
		{name: "6 another branch in the moment of asking", when: "asking", change: other, passed: true, asked: true, says: "it took other at "},
	} {
		t.Run(r.name, func(t *testing.T) {
			dir, marks := repo(t), t.TempDir()
			ran, done := filepath.Join(marks, "ran"), filepath.Join(marks, "done")
			wait := ""
			if r.when == "check" {
				wait = " && sleep 20"
			}
			section, err := json.Marshal(map[string]any{"flow": 1, "land": "agent", "checks": map[string]any{
				"slow": map[string]any{"run": "touch '" + ran + "'" + wait + " && touch '" + done + "'", "when": []string{"**"}}}})
			if err != nil {
				t.Fatal(err)
			}
			// The file has && as a person writes it; the app hands it escaped.
			plain := strings.ReplaceAll(string(section), `\u0026`, "&")
			if plain == string(section) {
				t.Fatal("nothing was escaped")
			}
			git(t, dir, "switch", "-qc", "feature")
			write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + plain + `}}`, "change": "x"})
			git(t, dir, "add", "--", ".picode.json", "change")
			git(t, dir, "commit", "-qm", "change")
			head := git(t, dir, "rev-parse", "HEAD")
			if r.passed {
				s, err := openSessionIn(dir, false, "main")
				if err != nil {
					t.Fatal(err)
				}
				c, err := contract.FromProjectFile([]byte(`{"extensions":{"devflow":` + plain + `}}`))
				if err != nil {
					t.Fatal(err)
				}
				content, err := s.repo.ContentKey(s.head, []string{"**"})
				if err != nil {
					t.Fatal(err)
				}
				if err := reuse.Open(s.repo.CommonDir).Record(reuse.Stamp{Key: reuse.Key("slow", c.Checks["slow"].Run, c.Digest(), content), Check: "slow", Rev: head, At: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			asked := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				entry := map[string]any{"id": "m1", "state": "running", "target": "main", "branch": "feature", "revision": head}
				switch {
				case strings.HasSuffix(q.URL.Path, "/project"):
					writeJSON(w, hostapi.Project{Found: true, Trusted: true, Digest: "known", Section: section})
				case strings.HasSuffix(q.URL.Path, "/merge") && q.Method == "POST":
					asked = true
					if r.when == "asking" {
						r.change(t, dir)
						entry["branch"] = git(t, dir, "branch", "--show-current")
					}
					if r.when == "asked" {
						defer r.change(t, dir)
					}
					writeJSON(w, map[string]any{"entry": entry})
				case strings.HasSuffix(q.URL.Path, "/merge"):
					entry["state"] = "done"
					writeJSON(w, map[string]any{"entry": entry})
				default:
					w.WriteHeader(204)
				}
			}))
			defer srv.Close()
			t.Setenv("PICODE_URL", srv.URL)
			if r.when == "check" {
				go func() {
					for range 500 {
						if _, err := os.Stat(ran); err == nil {
							r.change(t, dir)
							return
						}
						time.Sleep(20 * time.Millisecond)
					}
				}()
			}
			var b strings.Builder
			start := time.Now()
			_ = cmdLandIn(dir, "w1", "a1", "", []string{"--json", "--expect-branch=feature", "--target=main"}, &b)
			var out landOut
			if err := json.Unmarshal([]byte(b.String()), &out); err != nil {
				t.Fatalf("%v: %s", err, b.String())
			}
			_, errRan := os.Stat(ran)
			_, errDone := os.Stat(done)
			if asked != r.asked || (errRan == nil) != r.ran || r.when == "check" && (errDone == nil || time.Since(start) > 15*time.Second) ||
				!strings.Contains(out.Next, r.says) || out.OK != strings.HasPrefix(r.says, "landed") {
				t.Fatalf("asked %v, ran %v, ended %v, after %s: %s", asked, errRan == nil, errDone == nil, time.Since(start), b.String())
			}
		})
	}
}

// A land that is at its checks has asked nothing yet, and says so.
func TestLandAtItsChecksSaysSo(t *testing.T) {
	run := &Run{ID: "r1", Kind: "land", State: "running", Position: 1}
	if text := runResult(run).Content[0].Text; !strings.Contains(text, "queued at position 1") {
		t.Fatal(text)
	}
	run.Now = &progress{Check: "guards", Since: time.Now()}
	if text := runResult(run).Content[0].Text; strings.Contains(text, "position") || !strings.Contains(text, "nothing was asked yet") || !strings.Contains(text, "At guards") {
		t.Fatal(text)
	}
}
