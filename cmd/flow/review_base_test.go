package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// What changes in the folder while a close runs, and when. Seen on 2027-01-01:
// three closes of stacked branches ended after 10 to 24 minutes because the
// branch below landed.
//
//	# | what changes                     | when                   | outcome
//	1 | the branch below landed          | before the request     | passes; the review is of what is left
//	2 | the same                         | as the app is asked    | the same
//	3 | the same                         | while the review runs  | passes; the review saw more
//	4 | the same                         | after the PASS, then the same commit is closed again | that review is read again, none is asked for
//	5 | the same                         | while the checks after a restart ran | the review asked for before it is read
//	6 | main goes back                   | before, or while it runs | stops: main was rewritten
//	7 | a new commit                     | the same               | stops, and names it
//	8 | an uncommitted file              | the same               | stops, and names it
//	9 | another branch                   | the same               | stops, and names both
//	10| the review settings              | the same               | stops, and says so
func TestReviewWhileTheFolderChanges(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	t.Setenv("PICODE_EXT_TOKEN", "test")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	landed := func(t *testing.T, dir string) { git(t, dir, "update-ref", "refs/heads/main", "below") }
	for _, r := range []struct {
		name   string
		when   string // "before", "asked", "runs", "again", "restart"
		change func(t *testing.T, dir string)
		says   string // "" passes
		from   string // where the review starts
	}{
		{"1 landed", "before", landed, "", "below"},
		{"2 landed", "asked", landed, "", "below"},
		{"3 landed", "runs", landed, "", "start"},
		{"4 landed", "again", landed, "", "start"},
		{"5 landed", "restart", landed, "", "start"},
		{"6 main goes back", "before", func(t *testing.T, dir string) { git(t, dir, "update-ref", "refs/heads/main", "start~1") }, "main was rewritten", ""},
		{"6 main goes back", "runs", func(t *testing.T, dir string) { git(t, dir, "update-ref", "refs/heads/main", "start~1") }, "main was rewritten", ""},
		{"7 a new commit", "runs", func(t *testing.T, dir string) { git(t, dir, "commit", "--allow-empty", "-qm", "more") }, "A new commit, ", ""},
		{"8 an uncommitted file", "runs", func(t *testing.T, dir string) { write(t, dir, map[string]string{"change": "again"}) }, "uncommitted files: change.", ""},
		{"9 another branch", "before", func(t *testing.T, dir string) { git(t, dir, "switch", "-qc", "other") }, "The folder is on other now, not on feature.", ""},
		{"10 the settings", "runs", func(t *testing.T, dir string) {
			write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + strings.Replace(reviewSection, `"require":"PASS"`, `"require":"PASS","blockOn":["P0","P1","P2","P3"]`, 1) + `}}`})
		}, "The review settings or the main branch in .picode.json changed", ""},
	} {
		t.Run(r.name+", "+r.when, func(t *testing.T) {
			dir := repo(t)
			git(t, dir, "commit", "--allow-empty", "-qm", "start")
			git(t, dir, "tag", "start")
			git(t, dir, "switch", "-qc", "below")
			git(t, dir, "commit", "--allow-empty", "-qm", "below")
			git(t, dir, "switch", "-qc", "feature")
			write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + reviewSection + `}}`, "change": "test"})
			git(t, dir, "add", "--", ".picode.json", "change")
			git(t, dir, "commit", "-qm", "change")
			head, asked, lists, version := git(t, dir, "rev-parse", "HEAD"), 0, 0, ""
			change := func(when string) {
				if when == r.when && r.change != nil {
					r.change(t, dir)
					r.when = ""
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				record := func() {
					writeJSON(w, map[string]any{"run": map[string]any{"id": "review_123", "revision": head, "provider": "review", "state": "done", "verdict": "PASS",
						"subject": map[string]string{"kind": "git", "ref": "feature", "version": version}}})
				}
				switch strings.TrimPrefix(q.URL.Path, "/api/ext/v1/") {
				case "workspaces/w1/project":
					writeJSON(w, hostapi.Project{Found: true, Trusted: true, Digest: "known", Section: json.RawMessage(reviewSection)})
				case "workspaces":
					writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}}})
				case "agents":
					writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "a1", WorkDir: dir}}})
				case "checks":
					if lists++; lists == 1 {
						change("before")
					}
					writeJSON(w, map[string]any{"providers": []string{"review"}})
				case "checks/review/runs":
					change("asked")
					asked++
					version = git(t, dir, "merge-base", "main", head) + ".." + head
					w.WriteHeader(201)
					record()
				case "checks/review/runs/review_123":
					change("runs")
					record()
				default:
					w.WriteHeader(204)
				}
			}))
			defer srv.Close()
			t.Setenv("PICODE_URL", srv.URL)
			s := &server{exe: exe, data: t.TempDir(), runs: map[string]*Run{}}
			closing := func(id string, before *resume) (*Run, closeOut) {
				run := &Run{ID: id, Kind: "close", State: "running", WorkDir: dir, Workspace: "w1", Agent: "a1", Branch: "feature", resume: before}
				s.runs[id] = run
				s.runCommand(run, startReq{Kind: "close", Agent: "a1", WorkDir: dir, Workspace: "w1", RequestID: "signed"})
				var out closeOut
				if err := json.Unmarshal(run.Result, &out); err != nil {
					t.Fatalf("%v: %s %s", err, run.Result, run.Stderr)
				}
				run.State, run.resume = "done", nil
				return run, out
			}
			if r.when == "restart" {
				asked, version = 1, git(t, dir, "rev-parse", "start")+".."+head
				review := &askedReview{ID: "review_123", Provider: "review", Builder: "a1", Base: git(t, dir, "rev-parse", "start"), Head: head}
				change("restart")
				if run, out := closing("run1", &resume{Review: review}); run.ExitCode != 0 || out.Base != review.Base || asked != 1 {
					t.Fatalf("%d, from %s, %d reviews: %s", run.ExitCode, out.Base, asked, run.Result)
				}
				return
			}
			run, out := closing("run1", nil)
			if r.when == "again" {
				change("again")
				run, out = closing("run2", nil)
			}
			if r.says != "" {
				if run.ExitCode == 0 || len(out.Findings) == 0 || !strings.Contains(out.Findings[len(out.Findings)-1].Message, r.says) {
					t.Fatalf("%d, want %q: %s", run.ExitCode, r.says, run.Result)
				}
				return
			}
			if run.ExitCode != 0 || !out.OK || out.Base != git(t, dir, "rev-parse", r.from) || asked != 1 {
				t.Fatalf("%d, from %s, %d reviews: %s", run.ExitCode, out.Base, asked, run.Result)
			}
		})
	}
}
