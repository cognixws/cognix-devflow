package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cognixws/cognix-devflow/internal/agentsmd"
	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/goaffected"
	"github.com/cognixws/cognix-devflow/internal/group"
	"github.com/cognixws/cognix-devflow/internal/reuse"
	"github.com/cognixws/cognix-devflow/internal/runner"
	"github.com/cognixws/cognix-devflow/internal/scope"
	"github.com/cognixws/cognix-devflow/internal/validate"
)

// session is one checkout with its contract and its change against main.
type session struct {
	repo     *gitx.Repo
	c        *contract.Contract
	branch   string
	mainRev  string
	base     string
	head     string
	ahead    int
	behind   int
	dirty    []string
	changed  []string // base..head
	selected scope.Selection
	ctx      context.Context // stops the checks when it ends

	changedDuringChecks bool
}

func repoRoot(dir string) (string, error) {
	r, err := gitx.Open(dir)
	if err != nil {
		return "", err
	}
	return r.Root, nil
}

func openSession(withUncommitted bool) (*session, error) {
	return openSessionIn(".", withUncommitted, "")
}

func openSessionIn(dir string, withUncommitted bool, target string) (*session, error) {
	r, err := gitx.Open(dir)
	if err != nil {
		return nil, err
	}
	c, err := contract.Load(r.Root)
	if err != nil {
		return nil, err
	}
	if target != "" {
		c.Main = target
	}
	s := &session{repo: r, c: c, branch: r.Branch(), ctx: context.Background()}
	if s.head, err = r.Head(); err != nil {
		return nil, fmt.Errorf("no commit yet: %w", err)
	}
	if s.mainRev, err = r.Resolve(c.Main); err != nil || s.mainRev == "" {
		return nil, fmt.Errorf("the main branch %q was not found (set \"main\" in the contract)", c.Main)
	}
	if s.base, err = r.MergeBase(s.mainRev, s.head); err != nil {
		return nil, err
	}
	s.ahead, s.behind, _ = r.AheadBehind(s.mainRev, s.head)
	if s.dirty, err = r.Uncommitted(); err != nil {
		return nil, err
	}
	if s.changed, err = r.Changed(s.base, s.head); err != nil {
		return nil, err
	}
	paths := s.changed
	if withUncommitted {
		paths = append(append([]string{}, s.changed...), s.dirty...)
	}
	s.selected = scope.Select(c, paths)
	if len(paths) == 0 {
		// Nothing changed is not a reason to run everything while iterating.
		s.selected = scope.Selection{Checks: []string{}, Reasons: []string{"no change against " + c.Main}}
	}
	return s, nil
}

func (s *session) dataDir() string { return filepath.Join(s.repo.CommonDir, "picode-devflow") }

func (s *session) slug() string {
	if s.branch == "" {
		return "detached"
	}
	return validate.Slug(s.branch)
}

// command resolves a check name ("full" included) to its command line.
func (s *session) command(name string) (contract.Check, bool) {
	if name == "full" && s.c.Full != "" {
		return contract.Check{Run: s.c.Full, TimeoutMin: s.c.FullTimeoutMin}, true
	}
	ch, ok := s.c.Checks[name]
	return ch, ok
}

// minute is the unit of a check's time limit. It is a variable for the tests.
var minute = time.Minute

type checkOut struct {
	runner.Result
	Skipped string `json:"skipped,omitempty"`
}

// Once an attempt saw different content, even a retry that restores the
// files cannot prove the original revision passed. Check may still run on
// a dirty checkout, but it can neither use nor publish a shared pass.
func (s *session) observeCheckout() {
	if len(s.dirty) != 0 || s.changedDuringChecks {
		return
	}
	head, err := s.repo.Head()
	if err != nil || head != s.head || s.repo.Branch() != s.branch {
		s.changedDuringChecks = true
		return
	}
	dirty, err := s.repo.Uncommitted()
	s.changedDuringChecks = err != nil || len(dirty) != 0
}

// runChecks runs names in order. Reuse applies only to a clean checkout.
func (s *session) runChecks(names []string, allowReuse bool, changed []string) []checkOut {
	store := reuse.Open(s.repo.CommonDir)
	quar := map[string]bool{}
	if s.c.Quarantine != "" {
		quar = runner.ParseQuarantine(filepath.Join(s.repo.Root, s.c.Quarantine))
	}
	var runDir string
	var out []checkOut
	for _, name := range names {
		ch, ok := s.command(name)
		if !ok {
			out = append(out, checkOut{Result: runner.Result{Name: name}, Skipped: "not declared"})
			continue
		}
		var key string
		s.observeCheckout()
		if len(s.dirty) == 0 && !s.changedDuringChecks {
			var patterns []string
			if name != "full" {
				patterns = ch.When
			}
			if ck, err := s.repo.ContentKey(s.head, patterns); err == nil {
				key = reuse.Key(name, ch.Run, s.c.Digest(), ck)
			}
		}
		if allowReuse && key != "" {
			if st, ok := store.Find(key); ok {
				out = append(out, checkOut{Result: runner.Result{Name: name, OK: true, Reused: true, Tail: "passed on the same content at " + short(st.Rev) + ", " + st.At.Format(time.RFC3339)}})
				continue
			}
		}
		cmdline, err := s.expand(ch, changed)
		if s.ctx.Err() != nil {
			return out
		}
		if err != nil {
			out = append(out, checkOut{Result: runner.Result{Name: name, Tail: err.Error()}})
			continue
		}
		if runDir == "" {
			runDir, err = s.checkFiles(changed)
			if err != nil {
				return append(out, checkOut{Result: runner.Result{Name: name, Tail: err.Error()}})
			}
		}
		me, log := runIn(s.ctx), filepath.Join(runDir, name+".log")
		me.at(name, log)
		res := runner.Run(s.ctx, runner.Spec{
			Name: name, Command: cmdline, Dir: s.repo.Root, ObserveCheckout: s.observeCheckout,
			LogPath: log,
			JUnit:   ch.JUnit, Timeout: time.Duration(ch.Limit()) * minute, Quarantine: quar,
			Env: append([]string{"FLOW_BASE=" + s.base, "FLOW_HEAD=" + s.head, "FLOW_CHANGED_FILE=" + filepath.Join(runDir, "changed.txt")}, me.env()...),
		})
		me.at("", "")
		s.observeCheckout()
		if s.ctx.Err() != nil {
			// The store is shared by every worktree: a check that was stopped
			// proves nothing, even when it seems to have passed.
			return out
		}
		if res.OK && key != "" && !s.changedDuringChecks {
			_ = store.Record(reuse.Stamp{Key: key, Check: name, Rev: s.head, At: time.Now().UTC()})
		}
		if len(res.Flaky) > 0 {
			s.recordFlakes(name, res.Flaky)
		}
		out = append(out, checkOut{Result: res})
	}
	return out
}

// Concurrent invocations can share a checkout or a branch slug. Their
// logs and changed-path inputs must belong to the same run as the result.
func (s *session) checkFiles(changed []string) (string, error) {
	parent, err := filepath.Abs(filepath.Join(s.dataDir(), "logs", s.slug()))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	dropOldLogs(filepath.Dir(parent), time.Now())
	dir, err := os.MkdirTemp(parent, "run-")
	if err != nil {
		return "", err
	}
	return dir, os.WriteFile(filepath.Join(dir, "changed.txt"), []byte(strings.Join(changed, "\n")+"\n"), 0o600)
}

// logDays is how long the logs of a run are kept. No run lasts that long.
const logDays = 14

// dropOldLogs removes from logs/<branch>/ what checks and lands wrote there more
// than logDays ago. Anything with another name is not this program's. A log that
// cannot be removed is no reason to stop a check.
func dropOldLogs(logs string, now time.Time) {
	for _, pattern := range []string{"run-*", "land-*.log"} {
		found, _ := filepath.Glob(filepath.Join(logs, "*", pattern))
		for _, p := range found {
			if info, err := os.Lstat(p); err == nil && now.Sub(info.ModTime()) > logDays*24*time.Hour {
				_ = os.RemoveAll(p)
			}
		}
	}
}

// expand fills {affected} with the output of the check's affected command,
// which reads the changed paths on stdin; "@go-importers" instead answers
// the changed Go packages and every package of the module importing them.
func (s *session) expand(ch contract.Check, changed []string) (string, error) {
	if !strings.Contains(ch.Run, "{affected}") {
		return ch.Run, nil
	}
	if ch.Affected == "" {
		return strings.ReplaceAll(ch.Run, "{affected}", ""), nil
	}
	if ch.Affected == goaffected.Keyword {
		pkgs, err := goaffected.Packages(s.ctx, s.repo.Root, changed)
		if err != nil {
			return "", fmt.Errorf("affected packages: %w", err)
		}
		return strings.ReplaceAll(ch.Run, "{affected}", strings.Join(pkgs, " ")), nil
	}
	cmd := exec.Command("/bin/sh", "-c", ch.Affected)
	cmd.Dir = s.repo.Root
	cmd.Env = childenv.Project()
	cmd.Stdin = strings.NewReader(strings.Join(changed, "\n") + "\n")
	var list bytes.Buffer
	cmd.Stdout = &list
	if err := group.Run(s.ctx, cmd); err != nil {
		return "", fmt.Errorf("affected command failed: %w", err)
	}
	return strings.ReplaceAll(ch.Run, "{affected}", strings.Join(strings.Fields(list.String()), " ")), nil
}

func (s *session) recordFlakes(check string, tests []string) {
	f, err := os.OpenFile(filepath.Join(s.dataDir(), "flakes.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(map[string]any{"at": time.Now().UTC(), "branch": s.branch, "check": check, "tests": tests})
	f.Write(append(b, '\n'))
}

func (s *session) findings(withGenerated bool) ([]validate.Finding, error) {
	fs, err := validate.Run(s.ctx, validate.Input{
		Repo: s.repo, Contract: s.c, Base: s.base, Head: s.head, Branch: s.branch,
		Date: time.Now().Format("2006-01-02"), Generating: os.Getenv(generatingMark),
	}, withGenerated)
	if err != nil {
		return nil, err
	}
	// Git protection turned on here and reset by a tool since (husky's
	// prepare does it on npm install): say so on every status and close.
	if st, herr := readHooks(s.repo); herr == nil && st.Reset {
		fs = append(fs, validate.Finding{Level: validate.Warn, Code: "hooks-reset", Message: "Git protection was turned on in this clone, but core.hooksPath now points elsewhere", Fix: "run `flow hooks on` again, or turn it on from the Dev flow page"})
	}
	if f, ok := agentsFinding(s.repo.Root); ok {
		fs = append(fs, f)
	}
	return fs, nil
}

func short(rev string) string {
	if len(rev) > 9 {
		return rev[:9]
	}
	return rev
}

func countLevel(fs []validate.Finding, level string) int {
	n := 0
	for _, f := range fs {
		if f.Level == level {
			n++
		}
	}
	return n
}

func sortedFindings(fs []validate.Finding) []validate.Finding {
	rank := map[string]int{validate.Fail: 0, validate.Owed: 1, validate.Warn: 2}
	sort.SliceStable(fs, func(i, j int) bool { return rank[fs[i].Level] < rank[fs[j].Level] })
	return fs
}

// agentsFinding says, never refusing, when AGENTS.md lacks the Dev flow
// block, holds an older one, or holds one a person edited.
func agentsFinding(root string) (validate.Finding, bool) {
	b, err := os.ReadFile(filepath.Join(root, agentsmd.File))
	if err != nil && !os.IsNotExist(err) {
		return validate.Finding{}, false
	}
	f := validate.Finding{Level: validate.Warn, Code: "agents-md"}
	switch agentsmd.Inspect(string(b)).State {
	case agentsmd.Missing:
		f.Message, f.Fix = "AGENTS.md has no Dev flow block, so agent CLIs don't read how work flows here", "call the agents tool with write=true (flow agents --write), then commit AGENTS.md"
	case agentsmd.Older:
		f.Message, f.Fix = "AGENTS.md holds an older Dev flow block", "call the agents tool with write=true (flow agents --write) to replace it, then commit AGENTS.md"
	case agentsmd.Edited:
		f.Message, f.Fix = "The Dev flow block in AGENTS.md was edited by hand, so the flow won't replace it", "keep it and mark it yours (begin marker `custom`), or replace it with write=true and force=true"
	case agentsmd.Broken:
		f.Message, f.Fix = "The Dev flow block markers in AGENTS.md are broken", "leave one begin and one end marker"
	default:
		return f, false
	}
	return f, true
}
