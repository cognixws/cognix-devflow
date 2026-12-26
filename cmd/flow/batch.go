package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/group"
)

// Only a live holder counts. The descriptor is close-on-exec, and the
// random basename lets a land invoked by a check exclude its own caller.
func closeMarker() (*os.File, error) {
	dir := or(os.Getenv("PICODE_GATE_DIR"), "/tmp")
	f, err := os.CreateTemp(dir, "picode-close.*")
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		removeMarker(f)
		return nil, err
	}
	return f, nil
}

func removeMarker(f *os.File) {
	os.Remove(f.Name())
	f.Close()
}

type queueInfo struct {
	Ready    []string `json:"ready,omitempty"`
	Waiting  string   `json:"waiting,omitempty"`
	BatchMax int      `json:"batchMax,omitempty"`
}

type closeSummary struct {
	WorkDir string `json:"workDir"`
	Branch  string `json:"branch"`
	Head    string `json:"head"`
	OK      bool   `json:"ok"`
	Verdict string `json:"verdict"`
}

func (s *server) queueInput(workspace string) []byte {
	latest := map[string]Run{}
	queued := []string{}
	s.mu.Lock()
	for _, run := range s.runs {
		if run.Workspace != workspace {
			continue
		}
		if run.Kind == "land" && run.State == "running" {
			queued = append(queued, run.landNames()...)
		}
		// A cancelled close says nothing about the commit: the one before it counts.
		if run.Kind == "close" && run.State != "cancelled" && run.StartedAt.After(latest[run.WorkDir].StartedAt) {
			latest[run.WorkDir] = *run
		}
	}
	s.mu.Unlock()
	closes := []closeSummary{}
	for _, run := range latest {
		var out closeOut
		if run.State != "done" || run.ExitCode != 0 || json.Unmarshal(run.Result, &out) != nil || !out.OK ||
			out.Branch != run.Branch || out.Review == nil || !checkID.MatchString(out.Review.ID) {
			continue
		}
		closes = append(closes, closeSummary{run.WorkDir, run.Branch, out.Head, out.OK, out.Review.Verdict})
	}
	b, _ := json.Marshal(map[string]any{"closes": closes, "queued": queued})
	return b
}

// Only the authenticated background process can resolve a trusted target.
// Never execute a status caller's local queue command or send full runs.
func (s *server) discover(dir, workspace string) *queueInfo {
	target, err := s.workspaceLandTarget(workspace)
	if err != nil || target == "" {
		return nil
	}
	session, err := openSessionIn(dir, false, target)
	if err != nil {
		return nil
	}
	tc, _, err := targetContract(session, true, workspace)
	if err != nil || tc.Queue == nil || tc.Land == "" {
		return nil
	}
	common, err := filepath.EvalSymlinks(session.repo.CommonDir)
	if err != nil || landWorkspaceRepository(workspace, common) != nil {
		return nil
	}
	root, err := mainCheckout(session.repo)
	if err != nil {
		return nil
	}
	primary, err := gitx.Open(root)
	if err != nil || primary.Branch() != target {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", tc.Queue.List)
	cmd.Dir = root
	cmd.WaitDelay = time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // see gitx: it ends by itself
	cmd.Env = append(childenv.Project(), "FLOW_QUEUE_DISCOVERY=1")
	cmd.Stdin = bytes.NewReader(s.queueInput(workspace))
	data, err := cmd.Output()
	var info queueInfo
	if err != nil || json.Unmarshal(data, &info) != nil || info.BatchMax < 1 {
		return nil
	}
	info.Ready = slices.DeleteFunc(info.Ready, func(name string) bool { return name == session.branch || !validLandName(name) })
	info.BatchMax = min(32, info.BatchMax)
	return &info
}

func validLandName(name string) bool {
	return shellBranch.MatchString(name) && !strings.HasPrefix(name, "-")
}

func (run *Run) landNames() []string {
	if len(run.Branches) > 0 {
		return run.Branches
	}
	return []string{run.Branch}
}

func (info *queueInfo) describe(result toolResult) toolResult {
	if info == nil || len(result.Content) == 0 {
		return result
	}
	if result.StructuredContent == nil {
		result.StructuredContent = map[string]any{}
	}
	result.StructuredContent["ready"] = info.Ready
	result.StructuredContent["batchMax"] = info.BatchMax
	if len(info.Ready) > 0 {
		names, _ := json.Marshal(info.Ready[:min(len(info.Ready), info.BatchMax)])
		result.Content[0].Text += fmt.Sprintf("\nOther branches ready to land (%d): %s. Land with branches=%s to queue the named branches together (up to %d).", len(info.Ready), strings.Join(info.Ready, ", "), names, info.BatchMax)
	}
	if info.Waiting != "" {
		result.StructuredContent["waiting"] = info.Waiting
		result.Content[0].Text += "\nQueue " + info.Waiting
	}
	return result
}

func (s *server) prepareRequest(req *startReq) error {
	if len(req.branches) == 0 {
		return s.prepareLand(req)
	}
	var members []startReq
	for _, branch := range req.branches {
		m := *req
		m.branches = nil
		m.Branch = branch
		if err := s.prepareLand(&m); err != nil {
			return fmt.Errorf("%s: %w", branch, err)
		}
		members = append(members, m)
	}
	*req = members[0]
	if len(members) > 1 {
		req.members = members
		for _, m := range members {
			req.branches = append(req.branches, m.Branch)
		}
	}
	return nil
}

// Validate all named checkouts and the trusted target before one invocation.
// No shell interpolation of arrays and no new authority for the first member.
func (s *server) runBatch(run *Run, req startReq) error {
	var checked []*session
	var command, digest string
	for _, m := range req.members {
		session, err := openSessionIn(m.WorkDir, false, m.target)
		if err != nil {
			return err
		}
		session.ctx = s.info(run).in(s.lifetime())
		if session.branch != m.Branch || session.branch == session.c.Main || len(session.dirty) != 0 {
			return fmt.Errorf("%s changed or has uncommitted files", m.Branch)
		}
		tc, src, err := targetContract(session, true, m.Workspace)
		if err != nil {
			return s.reportTrustRefusal(err)
		}
		if err = allowLandMode(tc.LandMode, true); err != nil {
			return err
		}
		if tc.Land == "" || command != "" && digest != tc.Digest() {
			return errors.New("the target land command changed")
		}
		command, digest = tc.Land, tc.Digest()
		if err = landConflicts(session); err != nil {
			return err
		}
		if msg, tail, path := gateOnTarget(session, tc, src); s.isStopping() {
			return errStopped
		} else if msg != "" {
			return fmt.Errorf("%s: %s\n%s\n%s", m.Branch, msg, tail, path)
		}
		checked = append(checked, session)
	}
	for i, m := range req.members {
		fresh := m
		if err := s.prepareLand(&fresh); err != nil {
			return err
		}
		if fresh.WorkDir != m.WorkDir || fresh.repository != m.repository || fresh.owner != m.owner || !slices.Equal(fresh.Args, m.Args) {
			return fmt.Errorf("%s ownership or checkout changed", m.Branch)
		}
		checked[i].observeCheckout()
		if checked[i].changedDuringChecks {
			return fmt.Errorf("%s changed during checks", m.Branch)
		}
	}
	info := s.discover(req.WorkDir, req.Workspace)
	if info == nil || info.BatchMax < len(req.members) {
		return errors.New("the target queue no longer accepts this batch")
	}
	first := checked[0]
	current, _, err := targetContract(first, true, req.Workspace)
	if err != nil || current.Digest() != digest {
		return errors.New("the target land command changed")
	}
	out := landOut{Branch: req.Branch, Command: strings.ReplaceAll(command, "{branch}", req.Branch)}
	out.Log, _ = filepath.Abs(filepath.Join(first.dataDir(), "logs", first.slug(), "land-"+run.ID+".log"))
	cmd := exec.Command("/bin/sh", "-c", out.Command)
	cmd.Dir = req.WorkDir
	names, _ := json.Marshal(req.branches)
	cmd.Env = append(childenv.Project(), "FLOW_LAND_BRANCHES="+string(names))
	out.Tail, err = runLandCommand(s.lifetime(), cmd, first.repo.CommonDir, out.Log)
	if errors.Is(err, context.Canceled) {
		return errStopped // before it started
	}
	if errors.Is(err, group.ErrNoRecord) {
		return err
	}
	out.OK = err == nil
	var lines []string
	for _, name := range req.branches {
		receipt := readLandReceipt(out.Log, name)
		if receipt == nil {
			out.OK = false
			lines = append(lines, name+": missing land receipt")
			continue
		}
		out.Receipts = append(out.Receipts, receipt)
		lines = append(lines, receipt.summary(name))
		if receipt.Status != "landed" {
			out.OK = false
		}
	}
	if err != nil {
		lines = append(lines, "Project command failed: "+err.Error())
	} else {
		out.Tail = ""
	}
	out.Next = strings.Join(lines, "\n")
	if !out.OK {
		run.ExitCode = 1
	}
	run.Result, _ = json.Marshal(out)
	return nil
}
