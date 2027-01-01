package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/docsops"
	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/group"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
	"github.com/cognixws/cognix-devflow/internal/scope"
	"github.com/cognixws/cognix-devflow/skills"
)

func cmdADR(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("adr", flag.ContinueOnError)
	title := fs.String("title", "", "the record's title")
	asJSON := fs.Bool("json", false, "machine output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: flow adr [--title t] <name>")
	}
	s, err := openSession(false)
	if err != nil {
		return err
	}
	rel, err := docsops.NewDecision(s.repo, s.c, fs.Arg(0), *title)
	if err != nil {
		return err
	}
	return emit(w, *asJSON, map[string]any{"file": rel}, "Decision record seeded: "+rel+". Fill the Boundary line first (decision-record skill).")
}

// Guides lists the skills the guide command can print.
func guides() []string {
	var out []string
	_ = fs.WalkDir(skills.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Base(p) == "SKILL.md" {
			out = append(out, filepath.Dir(p))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func cmdGuide(args []string, w io.Writer) error {
	if len(args) != 1 {
		fmt.Fprintf(w, "flow guide <topic>: %s\n", strings.Join(guides(), ", "))
		return nil
	}
	b, err := skills.FS.ReadFile(args[0] + "/SKILL.md")
	if err != nil {
		return fmt.Errorf("no guide %q (%s)", args[0], strings.Join(guides(), ", "))
	}
	_, err = w.Write(b)
	return err
}

type landOut struct {
	Receipts []*landReceipt `json:"receipts,omitempty"`
	OK       bool           `json:"ok"`
	Branch   string         `json:"branch"`
	Command  string         `json:"command,omitempty"`
	Tail     string         `json:"tail,omitempty"`
	Log      string         `json:"log,omitempty"`
	Next     string         `json:"next"`
	Receipt  *landReceipt   `json:"receipt,omitempty"`
}

var shellBranch = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

// cmdLand runs the project's land command or hands a self land to Merge.
func cmdLand(args []string, w io.Writer) error {
	return cmdLandIn(".", os.Getenv("FLOW_WORKSPACE"), os.Getenv("FLOW_AGENT"), os.Getenv("FLOW_RUN"), args, w)
}

func cmdLandIn(dir, workspace, agent, runID string, args []string, w io.Writer) error {
	return cmdLandWithTrust(context.Background(), dir, workspace, agent, runID, args, w, nil)
}

func cmdLandWithTrust(ctx context.Context, dir, workspace, agent, runID string, args []string, w io.Writer, trustError func(error) error) error {
	fs := flag.NewFlagSet("land", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "machine output")
	delegated := fs.Bool("delegated", false, "run a named branch's land command in its worktree")
	expected := fs.String("expect-branch", "", "branch pinned when queued")
	target := fs.String("target", "", "the landing target selected by the workspace")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openSessionIn(dir, false, *target)
	if err != nil {
		return err
	}
	if runIn(ctx).Kind == "" {
		ctx = runInfo{ID: runID, Kind: "land"}.in(ctx) // from a terminal
	}
	s.ctx = ctx
	out := landOut{Branch: s.branch}
	switch {
	case s.branch == "" || s.branch == s.c.Main:
		out.Next = "land a change's branch, not " + or(s.branch, "a detached HEAD")
	case *expected != "" && s.branch != *expected:
		out.Next = fmt.Sprintf("the queued worktree switched from %q to %q", *expected, s.branch)
	case len(s.dirty) > 0:
		out.Next = "commit or discard the uncommitted paths first"
	}
	if out.Next != "" {
		return emitLand(w, *asJSON, out, 1)
	}
	tc, source, err := targetContract(s, *delegated, workspace)
	if err != nil {
		if trustError != nil {
			err = trustError(err)
		}
		out.Next = err.Error()
		return emitLand(w, *asJSON, out, 1)
	}
	if err := allowLandMode(tc.LandMode, *delegated); err != nil {
		out.Next = err.Error()
		return emitLand(w, *asJSON, out, 1)
	}
	command := tc.Land
	if *delegated && command == "" {
		out.Next = "set landCommand in the target contract to land a named branch through Dev flow"
		return emitLand(w, *asJSON, out, 1)
	}
	msg, tail, logPath := gateOnTarget(s, tc, source)
	if ctx.Err() != nil {
		return errStopped
	}
	if msg != "" {
		out.Next, out.Tail, out.Log = msg, tail, logPath
		return emitLand(w, *asJSON, out, 1)
	}
	if command == "" {
		return landThroughMerge(w, *asJSON, out, agent, s)
	}
	if !validLandName(s.branch) {
		out.Next = fmt.Sprintf("branch %q contains characters unsupported by landCommand", s.branch)
		return emitLand(w, *asJSON, out, 1)
	}
	if err := landConflicts(s); err != nil {
		out.Next = err.Error()
		return emitLand(w, *asJSON, out, 1)
	}
	root := s.repo.Root
	if !*delegated {
		root, err = mainCheckout(s.repo)
		if err != nil {
			return err
		}
	}
	out.Command = strings.ReplaceAll(command, "{branch}", s.branch)
	out.Log, _ = filepath.Abs(filepath.Join(s.dataDir(), "logs", s.slug(), "land-"+or(runID, randHex(6))+".log"))
	cmd := exec.Command("/bin/sh", "-c", out.Command)
	cmd.Dir = root
	cmd.Env = childenv.Project()
	out.Tail, err = runLandCommand(ctx, cmd, s.repo.CommonDir, out.Log)
	if errors.Is(err, group.ErrNoRecord) {
		return err
	}
	out.Receipt = readLandReceipt(out.Log, s.branch)
	if out.Receipt != nil {
		tail := out.Tail
		out.Tail = ""
		out.OK = out.Receipt.Status == "landed"
		out.Next = out.Receipt.summary(s.branch)
		if out.OK && err != nil {
			out.Next += "\nThe project command failed after landing: " + err.Error()
			for _, line := range strings.Split(tail, "\n") {
				if line != "" && !strings.HasPrefix(line, landReceiptPrefix) {
					out.Next += "\n" + line
				}
			}
		}
		code := 0
		if err != nil || !out.OK {
			code = 1
		}
		return emitLand(w, *asJSON, out, code)
	}
	if err == nil {
		out.OK = true
		out.Next = "landed: " + s.branch + " is on " + s.c.Main
		return emitLand(w, *asJSON, out, 0)
	}
	out.Next = "project land command failed: " + err.Error()
	if paths := gitOut(root, "diff", "--name-only", "--diff-filter=U"); paths != "" {
		out.Next += "; conflicting files: " + strings.Join(strings.Split(strings.TrimSpace(paths), "\n"), ", ")
	}
	return emitLand(w, *asJSON, out, 1)
}

func allowLandMode(mode string, delegated bool) error {
	switch {
	case delegated && mode == "agent":
		return errors.New("land mode agent permits only landing the caller's own checkout without branch")
	case !delegated && mode == "coordinator":
		return errors.New("land mode coordinator requires a named branch and its agent's creator or the person")
	}
	return nil
}

func landConflicts(s *session) error {
	if s.ahead == 0 || s.behind == 0 {
		return nil
	}
	// merge-tree computes conflict paths without changing HEAD, index or files.
	out, err := s.repo.Git("merge-tree", "--write-tree", "--name-only", "-z", s.head, s.mainRev)
	if err == nil {
		return nil
	}
	fields := strings.Split(out, "\x00")
	var paths []string
	for _, path := range fields[1:] {
		if path == "" {
			break
		}
		paths = append(paths, fmt.Sprintf("%q", path))
	}
	if len(paths) > 0 {
		return fmt.Errorf("merge with %s conflicts in %s; resolve these files before landing", s.c.Main, strings.Join(paths, ", "))
	}
	return fmt.Errorf("could not check for merge conflicts with %s: %w", s.c.Main, err)
}

// runLandCommand runs the command that can move the main branch. A restart does
// not stop it half way: it finishes on its own, with its output in the log.
func runLandCommand(ctx context.Context, cmd *exec.Cmd, commonDir, path string) (string, error) {
	repository, err := filepath.EvalSymlinks(commonDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	log, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	err = group.Land(ctx, cmd, repository)
	if size, seekErr := log.Seek(0, io.SeekEnd); seekErr == nil {
		log.Seek(max(0, size-8192), io.SeekStart)
	}
	tail, _ := io.ReadAll(io.LimitReader(log, 8192))
	return strings.Join(lastLines(strings.TrimRight(string(tail), "\n"), 15), "\n"), err
}

func emitLand(w io.Writer, asJSON bool, out landOut, code int) error {
	if asJSON {
		json.NewEncoder(w).Encode(out)
	} else {
		fmt.Fprintln(w, "Next:", out.Next)
		if out.Log != "" {
			fmt.Fprintln(w, "Log:", out.Log)
		}
		if out.Tail != "" {
			fmt.Fprintln(w, out.Tail)
		}
	}
	if code != 0 {
		return exitError{code}
	}
	return nil
}

// mainCheckout is the first entry of git worktree list: the primary checkout.
func mainCheckout(r *gitx.Repo) (string, error) {
	out, err := r.Git("worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			return p, nil
		}
	}
	return r.Root, nil
}

func emit(w io.Writer, asJSON bool, v any, text string) error {
	if asJSON {
		return json.NewEncoder(w).Encode(v)
	}
	_, err := fmt.Fprintln(w, text)
	return err
}

// landThroughMerge asks COGNIX[WS]'s Merge for the agent's change (Who
// merges, ADR-0401 F4c) and waits for the outcome. Outside COGNIX[WS], or
// where the person merges, it says so.
func landThroughMerge(w io.Writer, asJSON bool, out landOut, agent string, s *session) error {
	host := hostapi.FromEnv()
	if host == nil || agent == "" {
		out.Next = "this project lands through Merge in COGNIX[WS]: the change is ready when close passes; ask the person to merge it from the Merge tab"
		return emitLand(w, asJSON, out, 1)
	}
	// The app takes what the agent's folder shows at this moment.
	if why := s.left(); why != "" {
		out.Next = why
		return emitLand(w, asJSON, out, 1)
	}
	e, err := host.RequestMerge(agent)
	if err != nil {
		var st hostapi.ErrStatus
		if errors.As(err, &st) && st.Msg != "" {
			out.Next = st.Msg
		} else {
			out.Next = "Merge could not be asked: " + err.Error()
		}
		return emitLand(w, asJSON, out, 1)
	}
	if e.Branch != "" && e.Branch != s.branch || e.Revision != "" && e.Revision != s.head {
		out.Next = fmt.Sprintf("the folder changed as the Merge was asked: it took %s at %s, not %s at %s. Withdraw that request in Merge if it is not wanted, go back to %s and land again", or(e.Branch, "a branch"), short(e.Revision), s.branch, short(s.head), s.branch)
		return emitLand(w, asJSON, out, 1)
	}
	deadline := time.Now().Add(50 * time.Minute)
	for (e.State == "authorized" || e.State == "running" || e.State == "waiting") && time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		if next, err := host.MergeState(agent, e.ID); err == nil {
			e = next
		}
	}
	out.Tail = e.Note
	switch e.State {
	case "done":
		out.OK, out.Next = true, "landed: "+out.Branch+" is on "+or(e.Target, "the target")
		return emitLand(w, asJSON, out, 0)
	case "failed":
		out.Next = "Merge stopped: " + e.Note
	case "needs-you":
		// ADR-0411 D7: a rule holds it; it merges when the person approves.
		out.Next = "waits for the person's approval in Merge"
		if why := hostapi.Reasons(e.Rules); why != "" {
			out.Next += ": " + why
		}
	case "needs-update":
		// ADR-0411 D5: a conflict with the target; when this agent was asked
		// it got the request as a message, and the queue reads its next commit.
		out.Next = "conflicts with " + or(e.Target, "the target") + ": merge it into your branch, resolve, run the checks, commit with a Decision block; Merge reads the new commit on its own"
		if e.Conflict != nil {
			if e.Conflict.WaitsFor == "person" {
				out.Next = "conflicts with " + or(e.Target, "the target") + "; it waits for the person in Merge"
			}
			if len(e.Conflict.Files) > 0 {
				out.Next += "; conflicting files: " + strings.Join(e.Conflict.Files, ", ")
			}
		}
	default:
		out.Next = "still merging after 50 minutes; the Merge tab shows where it is"
	}
	return emitLand(w, asJSON, out, 1)
}

// targetContract is the contract as it stands on the target branch. Inside
// COGNIX[WS] it is read through the Host API, which hands the section only
// when the person trusted those bytes; elsewhere from git. A target with no
// contract yet can gate on the branch's own during standalone use or when
// bootstrapping through Merge.
func targetContract(s *session, requireTrusted bool, ws string) (*contract.Contract, string, error) {
	branchOwn := "this branch's contract (" + s.c.Main + " has none yet)"
	if host := hostapi.FromEnv(); host != nil {
		if ws == "" {
			return nil, "", errors.New("landing through COGNIX[WS] requires a workspace to read the trusted target contract")
		}
		p, err := host.Project(ws, s.c.Main)
		switch {
		case err != nil:
			return nil, "", fmt.Errorf("the contract on %s could not be read from COGNIX[WS]: %v", s.c.Main, err)
		case p.Found && !p.Trusted:
			return nil, "", newTrustError(ws, s.c.Main, p)
		case !p.Found || len(p.Section) == 0 || string(p.Section) == "null":
			if requireTrusted || s.c.Land != "" {
				return nil, "", fmt.Errorf("no trusted Dev flow contract on %s; landCommand requires a trusted target contract", s.c.Main)
			}
			return s.c, branchOwn, nil
		}
		c, err := contract.Parse(p.Section)
		if err != nil {
			return nil, "", fmt.Errorf("the contract on %s does not parse: %v", s.c.Main, err)
		}
		return c, "the contract on " + s.c.Main, nil
	}
	if requireTrusted {
		return nil, "", errors.New("named-branch land requires a trusted target contract from COGNIX[WS]")
	}
	b, err := s.repo.Git("show", s.mainRev+":"+contract.File)
	if err != nil {
		return s.c, branchOwn, nil
	}
	c, err := contract.FromProjectFile([]byte(b))
	if errors.Is(err, contract.ErrNoContract) {
		return s.c, branchOwn, nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("the contract on %s does not parse: %v", s.c.Main, err)
	}
	return c, "the contract on " + s.c.Main, nil
}

// folderLook is how often a land looks whether its folder is still on the change.
var folderLook = 2 * time.Second

// left says that the folder no longer shows the change a land is about, or "".
// A read that fails says nothing: the next look, or the checks, will.
func (s *session) left() string {
	branch, head := s.repo.Branch(), ""
	if branch == s.branch {
		var err error
		if head, err = s.repo.Head(); err != nil || head == s.head {
			return ""
		}
		return fmt.Sprintf("the folder moved from %s to %s while this land ran, so nothing was asked. Close the new commit and land again", short(s.head), short(head))
	}
	if _, err := s.repo.Head(); err != nil {
		return ""
	}
	return fmt.Sprintf("the folder went from %s to %s while this land ran, so nothing was asked. Go back to %s and land again; once the Merge has the request you can change branches", s.branch, or(branch, "no branch"), s.branch)
}

// gateOnTarget runs the checks the target's contract selects for this
// change (a green run of the same content is reused). It answers why the
// land must stop, or "".
func gateOnTarget(s *session, tc *contract.Contract, src string) (string, string, string) {
	gate := *s
	// The checks read the folder: on another branch they would run to the end
	// and judge the wrong change.
	ctx, stop := context.WithCancel(s.ctx)
	moved, ended := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(folderLook):
			}
			if why := s.left(); why != "" {
				moved <- why
				stop()
				return
			}
		}
	}()
	defer func() { stop(); <-ended }()
	gate.ctx = ctx
	gate.c = tc
	gate.selected = scope.Select(tc, s.changed)
	results := gate.runChecks(gate.selected.Checks, true, s.changed)
	select {
	case why := <-moved:
		return why, "", ""
	default:
	}
	if why := s.left(); why != "" {
		return why, "", ""
	}
	for _, r := range results {
		if !r.OK && r.Skipped == "" {
			logPath := r.LogPath
			if logPath != "" {
				logPath, _ = filepath.Abs(logPath)
			}
			return "check " + r.Name + " failed under " + src + "; fix it, close again and land", r.Tail, logPath
		}
	}
	gate.observeCheckout()
	if gate.changedDuringChecks {
		return "The checkout changed during checks. Verify your changes and close again.", "", ""
	}
	return "", "", ""
}
