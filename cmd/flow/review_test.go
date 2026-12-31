package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const reviewSection = `{"flow":1,"full":"true","review":{"provider":"review","on":"close","require":"PASS"}}`

func reviewBranch(t *testing.T, section string) string {
	t.Helper()
	dir := repo(t)
	git(t, dir, "switch", "-qc", "feature")
	write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + section + `}}`, "change": "test"})
	git(t, dir, "add", "--", ".picode.json", "change")
	git(t, dir, "commit", "-qm", "change")
	return dir
}

// The package declares what the host needs to let Dev flow give the review
// it also asks for, and nothing that would let it report a verdict alone.
func TestReviewManifest(t *testing.T) {
	var m struct {
		Version       string
		APIVersion    int
		Permissions   []string
		Settings      []struct{ Key string }
		CheckProvider struct {
			ID                          string
			Subjects, Reviewers         []string
			SealedLaunch, AgentRequests bool
			Paths                       struct{ Start, Cancel string }
		}
		Agent struct {
			Capabilities []struct {
				ID    string
				Tools []struct {
					ID, Description string
					InputSchema     struct {
						Properties struct {
							Subject struct {
								Properties struct{ Kind struct{ Enum []string } }
							}
						}
					}
				}
			}
		}
	}
	b, err := os.ReadFile("../../picode-extension.json")
	if err != nil || json.Unmarshal(b, &m) != nil {
		t.Fatal("cannot read the manifest", err)
	}
	version, _ := os.ReadFile("../../VERSION")
	if m.Version != strings.TrimSpace(string(version)) || m.APIVersion < 40 {
		t.Errorf("version %s (VERSION %s) api %d", m.Version, version, m.APIVersion)
	}
	var checks []string
	for _, p := range m.Permissions {
		if strings.HasPrefix(p, "checks:") {
			checks = append(checks, p)
		}
	}
	slices.Sort(checks)
	if !slices.Equal(checks, []string{"checks:provide", "checks:report", "checks:request"}) {
		t.Error(checks)
	}
	kinds := []string{"git", "artifact", "file", "text"}
	p := m.CheckProvider
	if p.ID != "review" || !p.SealedLaunch || !p.AgentRequests || !slices.Equal(p.Subjects, kinds) || p.Paths.Start != "/check/start" || p.Paths.Cancel != "/check/cancel" {
		t.Errorf("%+v", p)
	}
	if len(reviewBriefs) != len(kinds) {
		t.Errorf("%d briefs", len(reviewBriefs))
	}
	for _, k := range kinds {
		if reviewBriefs[k] == "" {
			t.Errorf("no brief for %s", k)
		}
	}
	for _, r := range p.Reviewers {
		for _, field := range []string{"_cli", "_model", "_effort"} {
			if !slices.ContainsFunc(m.Settings, func(s struct{ Key string }) bool { return s.Key == r+field }) {
				t.Errorf("no setting %s%s", r, field)
			}
		}
	}
	theirs := 0
	for _, field := range m.Settings {
		if strings.HasPrefix(field.Key, "reviewer") {
			theirs++
		}
	}
	if len(p.Reviewers) != 2 || theirs != 6 {
		t.Errorf("%d reviewers, %d settings of theirs", len(p.Reviewers), theirs)
	}
	for _, c := range m.Agent.Capabilities {
		if c.ID != "review" {
			continue
		}
		// Core caps capability tool descriptions at 1,000 bytes.
		if len(c.Tools) != 1 || c.Tools[0].ID != "request-review" || len(c.Tools[0].Description) > 1000 || !slices.Equal(c.Tools[0].InputSchema.Properties.Subject.Properties.Kind.Enum, kinds) {
			t.Errorf("%+v", c)
		}
		return
	}
	t.Error("no review capability")
}

func TestReviewStandalone(t *testing.T) {
	dir := reviewBranch(t, reviewSection)
	code, text := flow(t, dir, "close", "--json")
	var out closeOut
	if code == 0 || json.Unmarshal([]byte(text), &out) != nil || out.OK || !strings.Contains(out.Next, "COGNIX[WS]") {
		t.Fatalf("%d %s", code, text)
	}
}

// What the app answers when another branch's Hold stops this one.
const heldElsewhere = `the 3 sealed attempts are used up: branch "feat/original"; on hold since review_ABCDEFGHIJKLMNOPQRSTUVWXYZ: the lead who held it (picode review limit review_ABCDEFGHIJKLMNOPQRSTUVWXYZ extra or waiver) or the owner decides`

func TestReviewClose(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PICODE_EXT_TOKEN", "test")
	for _, kind := range []string{"strict", "strictMismatch", "waiver", "movedWaiver", "attempts", "stacked", "noRubric", "third", "pass", "page", "fix", "fail", "wrongRun", "wrongVersion", "wrongProvider", "wrongBranch", "missing", "otherAnswers", "multiple", "noGrant", "wrongAgent", "sharedPage", "unsigned", "changedHead", "revoked", "trustLost", "branchRemoval", "branchAddition", "checksFailed", "empty", "restart", "refused", "refusedBare"} {
		t.Run(kind, func(t *testing.T) {
			section := reviewSection
			if strings.HasPrefix(kind, "strict") {
				section = strings.Replace(section, `"require":"PASS"`, `"require":"PASS","blockOn":["P0","P1","P2","P3"]`, 1)
			}
			if kind == "branchRemoval" {
				section = `{"flow":1,"full":"true"}`
			}
			if kind == "checksFailed" {
				section = strings.ReplaceAll(section, "true", "false")
			}
			dir := reviewBranch(t, section)
			base, head := git(t, dir, "rev-parse", "main"), git(t, dir, "rev-parse", "HEAD")
			var requests, reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-PiCode-Extension-Token") != "test" {
					t.Error("missing host auth")
				}
				record := map[string]any{"id": "review_123", "revision": head, "provider": "review", "state": "done", "verdict": "PASS", "subject": map[string]string{"kind": "git", "ref": "feature", "version": base + ".." + head}}
				switch r.URL.Path {
				case "/api/ext/v1/workspaces/w1/project":
					trusted := kind != "trustLost" || reads.Load() == 0
					sec := reviewSection
					if kind == "strict" {
						sec = section
					}
					if kind == "branchAddition" {
						sec = `{"flow":1,"full":"true"}`
					}
					if kind == "checksFailed" {
						sec = section
					}
					writeJSON(w, hostapi.Project{Found: true, Trusted: trusted, Digest: "known", Section: json.RawMessage(sec)})
				case "/api/ext/v1/workspaces":
					writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: dir, ExtensionOn: true}}})
				case "/api/ext/v1/agents":
					if r.URL.Query().Get("workspace") != "w1" {
						t.Error("wrong workspace")
					}
					agents := []hostapi.Agent{{ID: "a1", WorkDir: dir}}
					if kind == "sharedPage" {
						agents = append(agents, hostapi.Agent{ID: "a2", WorkDir: dir})
					}
					writeJSON(w, map[string]any{"agents": agents})
				case "/api/ext/v1/checks":
					if r.URL.Query().Get("workspace") != "w1" {
						t.Error("no workspace")
					}
					providers := []string{"review"}
					if kind == "missing" || kind == "revoked" && reads.Load() > 0 {
						providers = nil
					}
					if kind == "otherAnswers" {
						providers = []string{"checker"}
					}
					if kind == "multiple" {
						providers = append(providers, "other")
					}
					if kind == "noGrant" {
						w.WriteHeader(403)
						return
					}
					writeJSON(w, map[string]any{"providers": providers})
				case "/api/ext/v1/checks/review/runs":
					requests.Add(1)
					if kind == "stacked" {
						w.WriteHeader(429)
						writeJSON(w, map[string]string{"error": heldElsewhere + "\n"})
						return
					}
					if kind == "attempts" {
						w.WriteHeader(429)
						return
					}
					if kind == "refused" {
						w.WriteHeader(409)
						writeJSON(w, map[string]string{"error": "No eligible reviewer from another\x1b[31m vendor is available.\n"})
						return
					}
					if kind == "refusedBare" {
						w.WriteHeader(502)
						return
					}
					var body map[string]any
					fields := 2
					if kind == "strict" {
						fields++
						record["blockP3"] = true
					}
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body["agentId"] != "a1" || body["revision"] != head || len(body) != fields || kind == "strict" && body["blockP3"] != true {
						t.Error("wrong assignment", body)
					}
					// Even an immediate PASS on POST must be checked against the record.
					w.WriteHeader(201)
					writeJSON(w, map[string]any{"run": record})
				case "/api/ext/v1/checks/review/runs/review_123":
					if r.Method != "GET" {
						t.Error("expected read")
					}
					n := reads.Add(1)
					switch kind {
					case "strict":
						record["blockP3"] = true
					case "noRubric":
						record["noTargetRubric"] = true
					case "third":
						record["verdict"] = "FIX"
						record["attemptsUsed"] = true
					case "waiver", "movedWaiver":
						record["verdict"] = "FIX"
						record["ownerWaiver"] = true
						if kind == "movedWaiver" {
							git(t, dir, "commit", "--allow-empty", "-qm", "changed")
						}
					case "pass":
						if n == 1 {
							record["state"] = "running"
							delete(record, "verdict")
						}
					case "fix":
						record["verdict"] = "FIX"
					case "fail":
						record["verdict"] = "FAIL"
					case "wrongRun":
						record["id"] = "review_other"
					case "wrongProvider":
						record["provider"] = "other"
					case "wrongVersion":
						record["subject"].(map[string]string)["version"] = head + ".." + head
					case "wrongBranch":
						record["subject"].(map[string]string)["ref"] = "other"
					case "empty":
						delete(record, "verdict")
					case "restart":
						w.WriteHeader(503)
						return
					case "changedHead":
						git(t, dir, "commit", "--allow-empty", "-qm", "new head")
					}
					writeJSON(w, map[string]any{"run": record})
				default:
					t.Error("unexpected request", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			t.Setenv("PICODE_URL", srv.URL)
			req := startReq{Kind: "close", Agent: "a1", WorkDir: dir, Workspace: "w1", RequestID: "signed"}
			if kind == "page" || kind == "sharedPage" {
				req.person = true
				req.Agent = ""
				req.RequestID = ""
			}
			if kind == "unsigned" {
				req.RequestID = ""
				req.Agent = ""
			}
			if kind == "wrongAgent" {
				req.Agent = "a2"
			}
			run := Run{Kind: "close", WorkDir: dir, Workspace: "w1", Agent: req.Agent, Branch: "feature"}
			(&server{exe: exe}).runCommand(&run, req)
			if kind == "noRubric" {
				var out closeOut
				if err := json.Unmarshal(run.Result, &out); err != nil {
					t.Fatal(err)
				}
				var text strings.Builder
				if err := finishClose(&text, out, false, run.ExitCode); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(run.Result), "no target rubric") || !strings.Contains(text.String(), "no target rubric") {
					t.Fatalf("missing note in close %s %s", run.Result, text.String())
				}
				status, _ := json.Marshal(closeState(&run))
				if !strings.Contains(string(status), "no target rubric") {
					t.Errorf("Board result: %s", status)
				}
			}
			success := kind == "noRubric" || kind == "pass" || kind == "page" || kind == "waiver" || kind == "strict"
			if kind == "waiver" && strings.Contains(string(run.Result), "message to the builder") {
				t.Fatalf("a waiver has no review text to read: %s", run.Result)
			}
			if kind == "waiver" && !strings.Contains(string(run.Result), "owner waiver") {
				t.Fatal(string(run.Result))
			}
			if want := map[string]string{
				"otherAnswers": "The \"checker\" extension reviews Git changes in this workspace, but the contract asks for \"review\". Turn it off in Extensions, or name it as review.provider in the contract.",
				"multiple":     "More than one extension reviews Git changes in this workspace: review, other. The contract names \"review\": keep it on and turn off the rest in Extensions.",
				"refused":      "Review could not start (host 409): No eligible reviewer from another [31m vendor is available.",
				"stacked":      heldElsewhere,
				"attempts":     "The Review did not run because no attempt was left when Close began: no reviewer read this commit. " + hostapi.ErrAttempts.Error(),
				"refusedBare":  "Review could not start (host 502): check unavailable",
			}[kind]; want != "" {
				var out closeOut
				if json.Unmarshal(run.Result, &out) != nil || len(out.Findings) == 0 || out.Findings[len(out.Findings)-1].Message != want {
					t.Fatalf("want the host's reason %q, got %s", want, run.Result)
				}
			}
			if (kind == "attempts" || kind == "third") && !strings.Contains(string(run.Result), hostapi.ErrAttempts.Error()) {
				t.Fatal(string(run.Result))
			}
			var result closeOut
			if (run.ExitCode == 0) != success || success && (json.Unmarshal(run.Result, &result) != nil || !result.OK || reads.Load() == 0 || closeState(&run).Is != "closed") || !success && closeState(&run).Is == "closed" {
				t.Fatalf("code=%d result=%s error=%s", run.ExitCode, run.Result, run.Stderr)
			}
			want := int32(1)
			switch kind {
			case "strictMismatch", "missing", "otherAnswers", "multiple", "noGrant", "wrongAgent", "sharedPage", "unsigned", "branchRemoval", "branchAddition", "checksFailed":
				want = 0
			}
			if requests.Load() != want {
				t.Fatalf("requests=%d want %d result=%s error=%s", requests.Load(), want, run.Result, run.Stderr)
			}
		})
	}
}

type attemptsHost struct {
	t               *testing.T
	dir, base, head string
	record          map[string]any
	refuse          string
	posts, reads    atomic.Int32
}

func (h *attemptsHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	record := func() map[string]any {
		rec := map[string]any{"id": "review_123", "revision": h.head, "provider": "review", "state": "done", "verdict": "FIX", "attemptsUsed": true, "subject": map[string]string{"kind": "git", "ref": "feature", "version": h.base + ".." + h.head}}
		for k, v := range h.record {
			rec[k] = v
		}
		return rec
	}
	switch r.URL.Path {
	case "/api/ext/v1/workspaces/w1/project":
		writeJSON(w, hostapi.Project{Found: true, Trusted: true, Digest: "known", Section: json.RawMessage(reviewSection)})
	case "/api/ext/v1/workspaces":
		writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{{ID: "w1", Path: h.dir, ExtensionOn: true}}})
	case "/api/ext/v1/agents":
		writeJSON(w, map[string]any{"agents": []hostapi.Agent{{ID: "a1", WorkDir: h.dir}}})
	case "/api/ext/v1/checks":
		writeJSON(w, map[string]any{"providers": []string{"review"}})
	case "/api/ext/v1/checks/review/runs":
		h.posts.Add(1)
		if h.refuse != "" {
			w.WriteHeader(429)
			if h.refuse != "-" {
				writeJSON(w, map[string]string{"error": h.refuse})
			}
			return
		}
		w.WriteHeader(201)
		writeJSON(w, map[string]any{"run": record()})
	case "/api/ext/v1/checks/review/runs/review_123":
		h.reads.Add(1)
		writeJSON(w, map[string]any{"run": record()})
	default:
		h.t.Error("unexpected request", r.URL)
		w.WriteHeader(404)
	}
}

// A review that ended FIX on the last attempt names the review and says not
// to close that commit again. A close refused because no attempt was left
// when it began says no reviewer read this commit, with the last review.
func TestReviewAttemptsText(t *testing.T) {
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_CA_FILE", "")
	newCase := func(t *testing.T) (*attemptsHost, *server) {
		t.Helper()
		dir := reviewBranch(t, reviewSection)
		base, head := git(t, dir, "rev-parse", "main"), git(t, dir, "rev-parse", "HEAD")
		h := &attemptsHost{t: t, dir: dir, base: base, head: head}
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		t.Setenv("PICODE_URL", srv.URL)
		return h, &server{exe: exe, runs: map[string]*Run{}}
	}
	req := func(h *attemptsHost) startReq {
		return startReq{Kind: "close", Agent: "a1", WorkDir: h.dir, Workspace: "w1", RequestID: "signed"}
	}
	run := func(h *attemptsHost, id string) Run {
		return Run{ID: id, Kind: "close", WorkDir: h.dir, Workspace: "w1", Agent: "a1", Branch: "feature"}
	}
	text := func(t *testing.T, r Run) (closeOut, string) {
		t.Helper()
		var out closeOut
		if err := json.Unmarshal(r.Result, &out); err != nil {
			t.Fatalf("result %s: %v", r.Result, err)
		}
		var b strings.Builder
		if err := finishClose(&b, out, false, r.ExitCode); err != nil && r.ExitCode == 0 {
			t.Fatal(err)
		}
		return out, b.String()
	}
	ordinaryFix := "Review returned FIX. Check the findings sent to the builder."
	finalFix := hostapi.ErrAttempts.Error() + ". The same commit must not be closed again: repair first, then ask for one more attempt with review review_123."
	const nextFix = "Repair first, then ask for one more attempt with review review_123."
	checkFix := func(t *testing.T, h *attemptsHost, r Run) {
		t.Helper()
		if r.ExitCode != 1 || h.posts.Load() == 0 {
			t.Fatalf("code %d, %d requests: %s %s", r.ExitCode, h.posts.Load(), r.Result, r.Stderr)
		}
		out, said := text(t, r)
		if out.Review == nil || out.Review.ID != "review_123" || out.Review.Verdict != "FIX" || !out.Review.AttemptsUsed {
			t.Fatalf("review %+v", out.Review)
		}
		if n := len(out.Findings); n < 2 || out.Findings[n-2].Message != ordinaryFix || out.Findings[n-1].Message != finalFix {
			t.Fatalf("findings %+v", out.Findings)
		}
		if out.Next != nextFix {
			t.Fatalf("next %q", out.Next)
		}
		first := "Review review_123: FIX on " + short(h.head) + "\n"
		if !strings.Contains(said, first) || !strings.Contains(said, "✗ "+ordinaryFix+"\n") || !strings.Contains(said, "✗ "+finalFix+"\n") ||
			!strings.Contains(said, "Next: "+nextFix+"\n") || strings.Contains(said, "no reviewer read this commit") || strings.Contains(said, "Review review_123 · FIX") {
			t.Fatalf("text\n%s", said)
		}
	}

	t.Run("final FIX", func(t *testing.T) {
		h, s := newCase(t)
		r := run(h, "close1")
		s.runCommand(&r, req(h))
		if h.posts.Load() != 1 || h.reads.Load() == 0 {
			t.Fatalf("%d posts, %d reads", h.posts.Load(), h.reads.Load())
		}
		checkFix(t, h, r)
	})

	t.Run("same commit again", func(t *testing.T) {
		h, s := newCase(t)
		first := run(h, "close1")
		s.runCommand(&first, req(h))
		checkFix(t, h, first)
		first.State = "done"
		s.runs[first.ID] = &first
		h.refuse = `the 3 sealed attempts are used up: branch "feature"; the owner decides`
		second := run(h, "close2")
		s.runCommand(&second, req(h))
		if h.posts.Load() != 2 {
			t.Fatalf("%d posts", h.posts.Load())
		}
		checkFix(t, h, second)
	})

	t.Run("no attempt left at start", func(t *testing.T) {
		h, s := newCase(t)
		old := Run{ID: "old", Kind: "close", WorkDir: h.dir, Workspace: "w1", Branch: "feature", State: "done", StartedAt: time.Now().Add(-time.Minute),
			Result: json.RawMessage(`{"head":"` + h.base + `","base":"` + h.base + `","branch":"feature","review":{"id":"review_old1","provider":"review","verdict":"FIX"}}`)}
		s.runs[old.ID] = &old
		h.refuse = `the 3 sealed attempts are used up: branch "feature"; the owner decides`
		r := run(h, "close3")
		s.runCommand(&r, req(h))
		if r.ExitCode != 1 || h.posts.Load() != 1 || h.reads.Load() != 0 {
			t.Fatalf("code %d, %d posts, %d reads: %s %s", r.ExitCode, h.posts.Load(), h.reads.Load(), r.Result, r.Stderr)
		}
		out, said := text(t, r)
		want := `The Review did not run because no attempt was left when Close began: no reviewer read this commit. The last review is review_old1. the 3 sealed attempts are used up: branch "feature"; the owner decides`
		if out.Review == nil || out.Review.ID != "" || out.Review.Verdict != "" || out.Review.AttemptsUsed {
			t.Fatalf("review %+v", out.Review)
		}
		if len(out.Findings) == 0 || out.Findings[len(out.Findings)-1].Message != want || out.Next != "Wait for that decision." {
			t.Fatalf("findings %+v next %q", out.Findings, out.Next)
		}
		if !strings.Contains(said, "✗ "+want+"\n") || strings.Contains(said, "Review review_old1") {
			t.Fatalf("text\n%s", said)
		}
	})
}

// Status replaces only its Next line for the branch while HEAD is the commit
// whose last close ended FIX with no attempt left.
func TestReviewStatusNext(t *testing.T) {
	dir := reviewBranch(t, reviewSection)
	head := git(t, dir, "rev-parse", "HEAD")
	run := Run{ID: "c1", Kind: "close", WorkDir: dir, Workspace: "w1", Branch: "feature", State: "done", StartedAt: time.Now().UTC(),
		Result: json.RawMessage(`{"head":"` + head + `","branch":"feature","review":{"id":"review_123","provider":"review","verdict":"FIX","attemptsUsed":true}}`)}
	s := &server{runs: map[string]*Run{run.ID: &run}}
	req := startReq{WorkDir: dir, Workspace: "w1"}
	want := "Review review_123 ended FIX on " + short(head) + "; no attempt left. Repair, commit, then ask for one more."
	if got := s.statusNext(req); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	result := toolResult{Content: []toolContent{{Type: "text", Text: "Dev flow · feature · worktree · 1 ahead, 0 behind main · 0 uncommitted\nChecks this change needs: none\nNext: close the change; then write what it is owed, commit, and land"}}, StructuredContent: map[string]any{"next": "close the change"}}
	got := describeStatus(result, &Run{StatusNext: want})
	if got.Content[0].Text != "Dev flow · feature · worktree · 1 ahead, 0 behind main · 0 uncommitted\nChecks this change needs: none\nNext: "+want || got.StructuredContent["next"] != want {
		t.Fatalf("status\n%s\n%v", got.Content[0].Text, got.StructuredContent)
	}
	git(t, dir, "commit", "--allow-empty", "-qm", "moved")
	if got := s.statusNext(req); got != "" {
		t.Fatalf("still says %q after HEAD moved", got)
	}
	// A newer close of the same commit replaces the old FIX advice.
	run2 := run
	run2.ID, run2.StartedAt = "c2", time.Now().UTC().Add(time.Minute)
	run2.Result = json.RawMessage(`{"head":"` + head + `","branch":"feature","review":{"id":"review_123","provider":"review","verdict":"PASS"}}`)
	s.runs[run2.ID] = &run2
	git(t, dir, "reset", "--hard", head)
	if got := s.statusNext(req); got != "" {
		t.Fatalf("old FIX stays after a newer close: %q", got)
	}
}

func TestReviewPolicyChange(t *testing.T) {
	plain := hostapi.Project{Found: true, Trusted: true, Digest: "plain", Section: json.RawMessage(`{"flow":1}`)}
	enabled := hostapi.Project{Found: true, Trusted: true, Digest: "enabled", Section: json.RawMessage(reviewSection)}
	for _, tc := range []struct {
		name                 string
		admit, before, after hostapi.Project
		ok                   bool
	}{
		{"ordinary", plain, plain, plain, true}, {"lostQueued", enabled, hostapi.Project{}, hostapi.Project{}, false},
		{"enabledDuringChecks", plain, plain, enabled, false}, {"removedDuringChecks", enabled, enabled, plain, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, tc.after) }))
			defer host.Close()
			t.Setenv("PICODE_URL", host.URL)
			t.Setenv("PICODE_EXT_TOKEN", "test")
			run := Run{Kind: "close", Workspace: "w1", Result: json.RawMessage(`{"ok":true}`)}
			(&server{}).checkReview(&run, startReq{admitted: &tc.admit}, tc.before, nil)
			if (run.ExitCode == 0) != tc.ok {
				t.Fatalf("close %+v", run)
			}
		})
	}
}

func TestBoardReviewHead(t *testing.T) {
	dir := reviewBranch(t, reviewSection)
	head := git(t, dir, "rev-parse", "HEAD")
	t.Setenv("PICODE_EXT_TOKEN", "test")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/project") {
			writeJSON(w, hostapi.Project{Found: true, Trusted: true, Section: json.RawMessage(reviewSection)})
			return
		}
		writeJSON(w, map[string]any{})
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	ws := pageWorkspace{Workspace: hostapi.Workspace{ID: "w1", Path: dir}, host: hostapi.FromEnv()}
	s := &server{runs: map[string]*Run{}}
	result := closeOut{Branch: "feature", Head: head, OK: true, Review: &closeReview{ID: "review_123", Provider: "review", Verdict: "PASS"}}
	run := &Run{ID: "close", Kind: "close", Branch: "feature", WorkDir: dir, Workspace: "w1", State: "done"}
	s.runs["close"] = run
	check := func(closed bool) {
		t.Helper()
		run.Result, _ = json.Marshal(result)
		w := httptest.NewRecorder()
		s.pageBoard(w, httptest.NewRequest("GET", "/page/board", nil), ws)
		var b boardOut
		if json.Unmarshal(w.Body.Bytes(), &b) != nil || len(b.InFlight) != 1 || (b.InFlight[0].Close.Is == "closed") != closed {
			t.Fatalf("expected closed %v, got %s", closed, w.Body)
		}
	}
	check(true)
	result.Review.BlockP3 = true
	check(false)
	result.Review.BlockP3 = false
	result.Review.Verdict = "owner waiver"
	check(true)
	result.Review = nil
	check(false)
	result.Review = &closeReview{ID: "review_123", Provider: "other", Verdict: "PASS"}
	check(false)
	result.Review.Provider = "review"
	run.Workspace = "w2"
	check(false)
	run.Workspace = "w1"
	run.State = "interrupted"
	check(false)
	run.State = "done"
	git(t, dir, "commit", "--allow-empty", "-qm", "B")
	check(false)
}

// A contract may name another extension's review: only that name matters, and
// each refusal says what to change.
func TestProviderRefusal(t *testing.T) {
	several := "More than one extension reviews Git changes in this workspace: one, other. "
	for _, tc := range []struct {
		name, want string
		on         []string
		says       string
	}{
		// "checker" can be off, misspelled, not installed, or review only
		// texts: the list tells none of these apart.
		{"another, Dev flow reviews", "checker", []string{"review"}, `The contract asks for a review by "checker", but Dev flow reviews Git changes in this workspace. Set review.provider to "review" in the contract. To use "checker", check in Extensions that it is installed, reviews Git changes and is on.`},
		{"another, a third one reviews", "checker", []string{"other"}, `The contract asks for a review by "checker", but the "other" extension reviews Git changes in this workspace. Set review.provider to "other" in the contract. To use "checker", check in Extensions that it is installed, reviews Git changes and is on, and turn "other" off.`},
		{"another, nobody reviews", "checker", nil, `The contract asks for a review by "checker", but no extension reviews Git changes in this workspace now. Check in Extensions that "checker" is installed, reviews Git changes and is on.`},
		{"several, one is named", "other", []string{"one", "other"}, several + `The contract names "other": keep it on and turn off the rest in Extensions.`},
		{"several, none is named", "checker", []string{"one", "other"}, several + `The contract names "checker", which is not one of them. Keep one on, turn off the rest in Extensions, and set review.provider to the one you keep.`},
		{"several, Dev flow is named", "review", []string{"one", "other"}, several + `The contract asks for Dev flow's review, "review", which needs all of them off. Turn them off in Extensions, or keep one on and set review.provider to it.`},
		{"Dev flow, not available", "review", nil, "Dev flow's review is not available in this workspace now. Check that Dev flow is on in Extensions, then close again."},
		{"Dev flow, another reviews", "review", []string{"checker"}, `The "checker" extension reviews Git changes in this workspace, but the contract asks for "review". Turn it off in Extensions, or name it as review.provider in the contract.`},
	} {
		if got := providerRefusal(tc.want, tc.on).Error(); got != tc.says {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.says)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "deadline" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestReviewStartError(t *testing.T) {
	for _, row := range []struct {
		err  error
		want string
	}{
		{hostapi.ErrStatus{Code: 403, Msg: "Checks require a local builder."}, "Review could not start (host 403): Checks require a local builder."},
		{fmt.Errorf("post: %w", timeoutErr{}), "Review could not start: the host did not answer within 50 seconds. Close again; if it repeats, check the daemon."},
		{errors.New("invalid check record"), "Review could not start: invalid check record"},
	} {
		if got := reviewStartError(row.err).Error(); got != row.want {
			t.Errorf("%v: got %q", row.err, got)
		}
	}
}
