package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// What the app's status bar says this computer runs: the rows of each line that
// a trusted contract names (workLine), and Dev flow's own runs in the projects
// that name none.

const (
	workBusy   = 12 * time.Second // between two looks while something runs or waits: up to 0.1 s of processor each
	workIdle   = 15 * time.Second // while nothing does
	workRepeat = 25 * time.Second // the app drops rows it has not heard of for 90 s
	workFind   = time.Minute      // between two looks at which projects name a line
	workLimit  = 2 * time.Second  // for the project's command
	workMost   = 50               // the app refuses more rows
	workBytes  = 32 << 10         // and a longer request
	workOutput = 1 << 20          // of the project's command
)

type workLine struct{ root, command, project string }

type work struct {
	s     *server
	host  *hostapi.Client
	lines []workLine
	named map[string]string // workspace -> project name, for Dev flow's own runs
	owned map[string]bool   // workspaces whose line shows their runs
	found time.Time
	told  map[string]string // what was already logged, by subject
	sent  string            // "" when it is not known what the app has
	at    time.Time
}

func newWork(s *server, host *hostapi.Client) *work {
	return &work{s: s, host: host, told: map[string]string{}}
}

func (w *work) show(ctx context.Context) {
	for {
		pause := workIdle
		if w.look(ctx, time.Now()) > 0 {
			pause = workBusy
		}
		select {
		case <-time.After(pause):
		case <-w.s.workNews:
		case <-ctx.Done():
			return
		}
	}
}

// look reads the rows and tells the app when they changed, or in time to keep
// them. Lines are read one after the other.
func (w *work) look(ctx context.Context, now time.Time) int {
	if w.found.IsZero() || now.Sub(w.found) >= workFind {
		w.find()
		w.found = now
	}
	rows := w.ownRows(now)
	for _, line := range w.lines {
		got, err := readWorkLine(ctx, line, now)
		if ctx.Err() != nil {
			return 0
		}
		w.tell("the line of "+line.root, err)
		rows = append(rows, got...)
	}
	// What runs is never what the limit leaves out.
	slices.SortStableFunc(rows, func(a, b hostapi.WorkRow) int {
		if a.State != b.State {
			return cmp.Compare(a.State, b.State) // running, waiting
		}
		return cmp.Compare(cmp.Or(a.Place, 1000), cmp.Or(b.Place, 1000))
	})
	rows = rows[:min(len(rows), workMost)]
	body, _ := json.Marshal(rows)
	for len(body)+len(`{"rows":}`) > workBytes {
		rows = rows[:len(rows)-1]
		body, _ = json.Marshal(rows)
	}
	if string(body) == w.sent && (len(rows) == 0 || now.Sub(w.at) < workRepeat) {
		return len(rows)
	}
	err := w.host.ShowWork(ctx, rows)
	w.tell("show the work in the status bar", err)
	if err == nil {
		w.sent, w.at = string(body), now
		return len(rows)
	}
	// The app may have taken the list although its answer was lost, so the next
	// look sends again. A list it refused leaves nothing old on the screen.
	w.sent = ""
	var refused hostapi.ErrStatus
	if errors.As(err, &refused) && len(rows) > 0 {
		_ = w.host.ShowWork(ctx, nil)
	}
	return len(rows)
}

// tell logs a failure once, until it is another one or over.
func (w *work) tell(what string, err error) {
	said := ""
	if err != nil {
		said = err.Error()
	}
	if said != "" && said != w.told[what] {
		log.Printf("%s: %s", what, said)
	}
	w.told[what] = said
}

// find asks which projects name a line. Workspaces of one repository with the
// same command share it. What could not be read stays as it was.
func (w *work) find() {
	spaces, err := w.host.Workspaces()
	w.tell("read the workspaces", err)
	if err != nil {
		return
	}
	var lines []workLine
	named, owned, seen := map[string]string{}, map[string]bool{}, map[workLine]bool{}
	for _, space := range spaces {
		if !space.ExtensionOn || space.Path == "" {
			continue
		}
		named[space.ID] = space.Name
		project, err := w.host.Project(space.ID, "")
		w.tell("read the contract of "+space.Name, err)
		if err != nil {
			return
		}
		if !project.Trusted {
			continue
		}
		c, err := contract.Parse(project.Section)
		if err != nil || c.WorkLine == "" {
			continue
		}
		owned[space.ID] = true
		root := space.Path
		if trees := worktrees(space.Path); len(trees) > 0 {
			root = trees[0].Path
		}
		if key := (workLine{root: filepath.Clean(root), command: c.WorkLine}); !seen[key] {
			seen[key] = true
			key.project = space.Name
			lines = append(lines, key)
		}
	}
	w.lines, w.named, w.owned = lines, named, owned
}

// ownRows are Dev flow's runs in the projects without a line of their own.
func (w *work) ownRows(now time.Time) []hostapi.WorkRow {
	rows := []hostapi.WorkRow{}
	lent := map[string]bool{} // it only waits in the project's own line: see lend
	w.s.mu.Lock()
	for id, a := range w.s.active {
		lent[id] = a.lent
	}
	w.s.mu.Unlock()
	for _, run := range w.s.allRuns() {
		if run.State != "running" || w.owned[run.Workspace] {
			continue
		}
		row := hostapi.WorkRow{ID: workID("run", run.ID), Kind: run.Kind, State: "running", Name: plain(cmp.Or(run.Branch, filepath.Base(run.WorkDir)), 64),
			Project: plain(w.named[run.Workspace], 64), Since: since(run.StartedAt, now)}
		if run.Kind == "check" {
			row.Kind, row.Label = "other", "checks"
		}
		switch {
		case run.waits():
			row.State, row.Why, row.Place = "waiting", "slot", run.Position
		case lent[run.ID]:
			row.State, row.Why = "waiting", "slot"
		case run.Kind == "land" && run.Position > 1:
			row.State, row.Why = "waiting", "land"
		}
		rows = append(rows, row)
	}
	return rows
}

// readWorkLine runs the project's command in its main checkout. Any failure is
// no rows: an old list would say that work runs which has ended.
func readWorkLine(ctx context.Context, line workLine, now time.Time) ([]hostapi.WorkRow, error) {
	ctx, cancel := context.WithTimeout(ctx, workLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", line.command)
	cmd.Dir, cmd.Env = line.root, childenv.Project()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out := &capped{}
	cmd.Stdout = out
	err := cmd.Run()
	if cmd.Process != nil { // what it left behind would be one more at each look
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("workLine took more than %s", workLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("workLine failed: %w", err)
	}
	type job struct {
		ID, Tree, Kind, Label, Why string
		Since                      time.Time
		Place                      int
		Quiet                      bool
	}
	var list struct {
		V                int
		Running, Waiting []job
	}
	if err := json.Unmarshal(out.buf.Bytes(), &list); err != nil || list.V != 1 {
		return nil, errors.New(`workLine did not print {"v":1,"running":[...],"waiting":[...]}`)
	}
	rows, seen := []hostapi.WorkRow{}, map[string]bool{}
	add := func(jobs []job, state string) error {
		for _, j := range jobs {
			if j.ID == "" || j.Since.IsZero() || plain(j.Tree, 64) == "" {
				return errors.New("workLine printed a row without id, tree or since")
			}
			// A job that starts can be in both lists: it runs.
			id := workID(line.root+"\x00"+line.command, j.ID)
			if seen[id] {
				continue
			}
			seen[id] = true
			row := hostapi.WorkRow{ID: id, Kind: "other", State: state, Name: plain(j.Tree, 64), Label: plain(j.Label, 80), Project: plain(line.project, 64), Since: since(j.Since, now)}
			if j.Kind == "land" || j.Kind == "close" || j.Kind == "release" {
				row.Kind = j.Kind
			}
			if state == "waiting" {
				row.Why, row.Quiet = plain(j.Why, 40), j.Quiet
				if j.Place >= 1 && j.Place <= 999 {
					row.Place = j.Place
				}
			}
			rows = append(rows, row)
		}
		return nil
	}
	if err := cmp.Or(add(list.Running, "running"), add(list.Waiting, "waiting")); err != nil {
		return nil, err
	}
	return rows, nil
}

// capped is the output of a command, up to workOutput.
type capped struct{ buf bytes.Buffer } // not embedded: io.Copy would go round Write

func (c *capped) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > workOutput {
		return 0, fmt.Errorf("it printed more than %d bytes", workOutput)
	}
	return c.buf.Write(p)
}

// since is never ahead of now: the app refuses the whole list for that, and a
// clock that was set back, or a local time that says it is UTC, is enough.
func since(at, now time.Time) string {
	if at.After(now) {
		at = now
	}
	return at.UTC().Format(time.RFC3339)
}

// workID keeps the ids of two lines apart, and short.
func workID(from, id string) string {
	sum := sha256.Sum256([]byte(from + "\x00" + id))
	return hex.EncodeToString(sum[:12])
}

// plain is text the app takes: one line, nothing hidden, not too long.
func plain(s string, most int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "")))
	if r := []rune(s); len(r) > most {
		return string(r[:most-1]) + "…"
	}
	return s
}

// tellWork wakes the rows after a run started, moved or ended.
func (s *server) tellWork() {
	select {
	case s.workNews <- struct{}{}:
	default:
	}
}
