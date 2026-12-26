package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func TestReadWorkLine(t *testing.T) {
	t.Parallel()
	job := func(id, more string) string {
		return `{"id":"` + id + `","tree":"tree-` + id + `","since":"2026-12-25T10:00:00Z"` + more + `}`
	}
	list := func(running, waiting string) string {
		return `{"v":1,"at":"x","running":[` + running + `],"waiting":[` + waiting + `]}`
	}
	for name, tc := range map[string]struct{ out, want, fails string }{
		"empty":                     {list("", ""), "", ""},
		"runs and waits":            {list(job("1", `,"kind":"land","label":"ci"`), job("2", `,"kind":"close","why":"memory","words":"w","place":1`)), "running land tree-1 ci  0|waiting close tree-2  memory 1", ""},
		"in both lists":             {list(job("1", ""), job("1", `,"place":1`)), "running other tree-1   0", ""},
		"an unknown kind":           {list(job("1", `,"kind":"moon"`), ""), "running other tree-1   0", ""},
		"what the app would refuse": {list(job("1", `,"label":"a\u001b[31m\u202eb\nc","why":"memory","place":4`), job("2", `,"place":4000`)), "running other tree-1 a[31mbc  0|waiting other tree-2   0", ""},
		"not JSON":                  {"nope", "", "did not print"},
		"another version":           {`{"v":2,"running":[],"waiting":[]}`, "", "did not print"},
		"no id":                     {list(job("", ""), ""), "", "without id"},
		"no time":                   {list(`{"id":"1","tree":"a"}`, ""), "", "without id"},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "line.json"), []byte(tc.out), 0o600); err != nil {
			t.Fatal(err)
		}
		rows, err := readWorkLine(context.Background(), workLine{root: dir, command: "cat line.json"}, time.Now())
		got := []string{}
		for _, r := range rows {
			got = append(got, fmt.Sprintf("%s %s %s %s %s %d", r.State, r.Kind, r.Name, r.Label, r.Why, r.Place))
		}
		if strings.Join(got, "|") != tc.want || (err == nil) != (tc.fails == "") || err != nil && !strings.Contains(err.Error(), tc.fails) {
			t.Errorf("%s: %q, %v", name, strings.Join(got, "|"), err)
		}
	}
	// A command that hangs is ended with what it started, in its limit.
	dir := t.TempDir()
	start := time.Now()
	_, err := readWorkLine(context.Background(), workLine{root: dir, command: "(sleep 5; touch late) & sleep 60"}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "more than 2s") || time.Since(start) > workLimit+3*time.Second {
		t.Errorf("a hung command: %v after %s", err, time.Since(start))
	}
	time.Sleep(time.Until(start.Add(6 * time.Second)))
	if exists(filepath.Join(dir, "late")) {
		t.Error("what the hung command started went on")
	}
	if _, err := readWorkLine(context.Background(), workLine{root: dir, command: "exit 3"}, time.Now()); err == nil {
		t.Error("a failed command is no answer")
	}
	if _, err := readWorkLine(context.Background(), workLine{root: dir, command: "yes | head -c 1100000"}, time.Now()); err == nil || !strings.Contains(err.Error(), "more than 1048576 bytes") {
		t.Errorf("too much output: %v", err)
	}
	// What a good command leaves running ends with it.
	if _, err := readWorkLine(context.Background(), workLine{root: dir, command: `(sleep 1; touch left) >/dev/null 2>&1 & echo '{"v":1}'`}, time.Now()); err != nil {
		t.Error(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if exists(filepath.Join(dir, "left")) {
		t.Error("what a good command left running went on")
	}
	if got := plain(strings.Repeat("é", 70), 64); len([]rune(got)) != 64 {
		t.Errorf("a long name: %q", got)
	}
}

// Decision table: whose rows are sent, and when. The app is a stand-in that
// keeps the last list.
func TestWorkLooks(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init", "-q")
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(root, "line.json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var puts [][]hostapi.WorkRow
	trusted, refuse, lose := true, false, false
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch path := strings.TrimPrefix(r.URL.Path, "/api/ext/v1/"); path {
		case "workspaces":
			on := func(id, name string, on bool) hostapi.Workspace {
				return hostapi.Workspace{ID: id, Name: name, Path: root, ExtensionOn: on}
			}
			writeJSON(w, map[string]any{"workspaces": []hostapi.Workspace{on("w1", "Harbor", true), on("w2", "Harbor again", true), on("w3", "Dock", true), on("w4", "Off", false)}})
		case "workspaces/w1/project", "workspaces/w2/project":
			writeJSON(w, hostapi.Project{Found: true, Trusted: trusted, Section: json.RawMessage(`{"flow":1,"workLine":"echo x >> calls; cat line.json"}`)})
		case "workspaces/w3/project":
			writeJSON(w, hostapi.Project{Found: true, Trusted: true, Section: json.RawMessage(`{"flow":1}`)})
		case "heavy-work":
			var body struct{ Rows []hostapi.WorkRow }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Rows == nil {
				t.Error("the app got no list")
			}
			if r.Method != "PUT" || refuse && len(body.Rows) > 0 {
				w.WriteHeader(400)
				return
			}
			for _, row := range body.Rows {
				if at, err := time.Parse(time.RFC3339, row.Since); err != nil || at.After(time.Now().Add(24*time.Hour)) {
					w.WriteHeader(400)
					return
				}
			}
			puts = append(puts, body.Rows)
			if lose {
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
				return
			}
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected call: %s", path)
		}
	}))
	t.Cleanup(app.Close)
	s := &server{runs: map[string]*Run{}, workNews: make(chan struct{}, 1)}
	t.Setenv("PICODE_URL", app.URL)
	t.Setenv("PICODE_EXT_TOKEN", "x")
	t.Setenv("PICODE_CA_FILE", "")
	w := newWork(s, hostapi.FromEnv())
	now := time.Now()
	look := func(after time.Duration) string {
		now = now.Add(after)
		mu.Lock()
		before := len(puts)
		mu.Unlock()
		w.look(context.Background(), now)
		mu.Lock()
		defer mu.Unlock()
		if len(puts) == before {
			return "nothing sent"
		}
		out := []string{}
		for _, r := range puts[len(puts)-1] {
			out = append(out, r.State+" "+r.Kind+" "+r.Name+" @"+r.Project)
		}
		return strings.Join(out, "|")
	}
	want := func(when, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	one := `{"v":1,"running":[{"id":"1","tree":"login","kind":"close","since":"2026-12-25T10:00:00Z"}],"waiting":[]}`
	write(one)
	want("the first look", look(0), "running close login @Harbor")
	if calls, _ := os.ReadFile(filepath.Join(root, "calls")); strings.Count(string(calls), "x") != 1 {
		t.Errorf("two workspaces of one repository ran the command %q", calls)
	}
	want("the same again", look(workBusy), "nothing sent")
	want("in time to keep it", look(workRepeat), "running close login @Harbor")

	begun := time.Now()
	s.runs["r1"] = &Run{ID: "r1", Kind: "close", State: "running", Workspace: "w1", Branch: "in-the-line", StartedAt: begun}
	s.runs["r2"] = &Run{ID: "r2", Kind: "check", State: "running", Workspace: "w3", WorkDir: "/x/docs", StartedAt: begun}
	s.runs["r3"] = &Run{ID: "r3", Kind: "check", State: "running", Position: 1, Workspace: "w3", Branch: "next", StartedAt: begun}
	s.runs["r4"] = &Run{ID: "r4", Kind: "close", State: "done", Workspace: "w3", Branch: "ended", StartedAt: begun}
	want("Dev flow's own runs, only where no line has them", look(workBusy), "running other docs @Dock|running close login @Harbor|waiting other next @Dock")
	s.active = map[string]*active{"r2": {lent: true}}
	want("one that waits in the project's line", look(workBusy), "running close login @Harbor|waiting other next @Dock|waiting other docs @Dock")
	delete(s.runs, "r1")
	delete(s.runs, "r2")
	delete(s.runs, "r3")

	write("broken")
	want("a list that cannot be read", look(workBusy), "")
	want("empty is not repeated", look(workRepeat), "nothing sent")
	refuse = true
	write(one)
	want("a list the app refuses leaves nothing", look(workBusy), "")
	refuse = false
	want("and is asked again", look(workBusy), "running close login @Harbor")

	// Its answer is lost: what the app has is not known, so it is sent again.
	lose = true
	write(`{"v":1,"running":[],"waiting":[]}`)
	want("an answer that is lost", look(workBusy), "")
	lose = false
	write(one)
	want("then the list from before", look(workBusy), "running close login @Harbor")

	// A clock that was set back, or a local time that says it is UTC.
	write(strings.Replace(one, "2026-12-25", "2099-12-25", 1))
	s.runs["r5"] = &Run{ID: "r5", Kind: "close", State: "running", Workspace: "w3", Branch: "ahead", StartedAt: now.AddDate(1, 0, 0)}
	want("times ahead of now", look(workBusy), "running close ahead @Dock|running close login @Harbor")
	mu.Lock()
	for _, row := range puts[len(puts)-1] {
		if row.Since != now.UTC().Format(time.RFC3339) {
			t.Errorf("%s since %s", row.Name, row.Since)
		}
	}
	mu.Unlock()
	delete(s.runs, "r5")

	wide := []string{}
	for i := range 50 {
		wide = append(wide, fmt.Sprintf(`{"id":"w%d","tree":%q,"label":%q,"since":"2026-12-25T10:00:00Z"}`, i, strings.Repeat("\U0001F600", 64), strings.Repeat("\U0001F600", 80)))
	}
	write(`{"v":1,"running":[` + strings.Join(wide, ",") + `],"waiting":[]}`)
	look(workBusy)
	mu.Lock()
	if body, _ := json.Marshal(map[string]any{"rows": puts[len(puts)-1]}); len(body) > workBytes || len(body) < workBytes-1000 {
		t.Errorf("wide rows: %d bytes", len(body))
	}
	mu.Unlock()

	many := []string{}
	for i := range 60 {
		many = append(many, fmt.Sprintf(`{"id":"w%d","tree":"w%d","since":"2026-12-25T10:00:00Z","place":%d}`, i, i, i+1))
	}
	write(`{"v":1,"running":[{"id":"1","tree":"login","since":"2026-12-25T10:00:00Z"}],"waiting":[` + strings.Join(many, ",") + `]}`)
	got := look(workBusy)
	if rows := strings.Split(got, "|"); len(rows) != workMost || !strings.HasPrefix(rows[0], "running") || !strings.Contains(rows[49], "w48") {
		t.Errorf("61 rows: %d sent, %q ... %q", len(rows), rows[0], rows[len(rows)-1])
	}

	mu.Lock()
	trusted = false
	mu.Unlock()
	want("no longer trusted", look(workFind), "")
}
