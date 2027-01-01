package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/group"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// COGNIX[WS] stops this process whenever it restarts. A check or a close that
// was waiting or running goes on at the next start, under the same run ID:
// checks that passed are reused, and a review already asked for is read, not
// asked for again. A land is not resumed. It may have moved the main branch
// before it was cut, so it ends as interrupted and whoever asked decides. Its
// checks stop with the process; the project's land command is left to finish.

const (
	resumeTimes = 3               // a run that keeps meeting restarts may be their cause
	resumeAge   = 6 * time.Hour   // an older run was forgotten: nobody waits for it
	stopWait    = 4 * time.Second // COGNIX[WS] kills this process after 5
	stoppedExit = 75              // a check or close that was stopped, not one that failed
	serverPID   = "FLOW_SERVER_PID"
	recordsDir  = "FLOW_RECORDS"

	// generatingMark names the file that says a stop cut the contract's
	// generators.
	generatingMark = "FLOW_GENERATING"
)

// leftWait bounds the wait for a command that outlived an earlier process.
var leftWait = 2 * time.Minute

var errStopped = exitError{stoppedExit}

// resume is what a run needs to go on after a restart. It lives only in the
// run's file, never in an answer. It holds no credential: whoever could forge
// one can already run the checks, and the app still decides, on its own
// records, whether this agent builds this checkout before a review starts.
type resume struct {
	Person  bool             `json:"person,omitempty"`
	Times   int              `json:"times,omitempty"`
	Project *hostapi.Project `json:"project,omitempty"` // as trusted when the run was asked for
	Review  *askedReview     `json:"review,omitempty"`
}

// askedReview is the review a close is waiting for, and for what.
type askedReview struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Builder  string `json:"builder"`
	Base     string `json:"base"`
	Head     string `json:"head"`
	BlockP3  bool   `json:"blockP3,omitempty"`
}

// savedRun is a run's file.
type savedRun struct {
	*Run
	Resume *resume `json:"resume,omitempty"`
}

func readRun(b []byte) (*Run, bool) {
	saved := savedRun{Run: &Run{}}
	if json.Unmarshal(b, &saved) != nil || saved.Run == nil || saved.ID == "" {
		return nil, false
	}
	saved.resume = saved.Resume
	return saved.Run, true
}

// resumable says whether a run found running at the start may go on.
func (r *Run) resumable(now time.Time) bool {
	return r.State == "running" && r.Kind != "land" && r.resume != nil &&
		r.resume.Times < resumeTimes && now.Sub(r.StartedAt) < resumeAge
}

// goOn continues the runs a restart cut: first what ran, then what waited, in
// the order of the list. New ones come after them.
func (s *server) goOn(runs []*Run) {
	slices.SortFunc(runs, func(a, b *Run) int {
		return cmp.Or(a.Position-b.Position, a.StartedAt.Compare(b.StartedAt))
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range runs {
		done := make(chan struct{})
		s.done[run.ID] = done
		req := startReq{Kind: run.Kind, WorkDir: run.WorkDir, Args: run.Args, Agent: run.Agent, Workspace: run.Workspace, person: run.person, admitted: run.resume.Project}
		if !run.person && run.Agent != "" {
			// The app verified this caller when the run was asked for.
			req.RequestID = run.ID
		}
		go s.execute(run, done, s.queue(run).turn, req, s.runCommand)
	}
	s.callNext()
}

// asked keeps the review a close now waits for, so that a restart reads it.
func (s *server) asked(run *Run, review askedReview) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stored := s.runs[run.ID]; stored != nil && stored.resume != nil {
		stored.resume.Review = &review
		s.save(stored)
	}
}

// waitsFor is the review a cut close already asked for on this same commit. Whether
// it covers the change as it is now is for the caller (covers).
func (r *Run) waitsFor(provider, head string, blockP3 bool) *askedReview {
	if r.resume == nil || r.resume.Review == nil {
		return nil
	}
	if a := r.resume.Review; a.Provider == provider && a.Head == head && a.BlockP3 == blockP3 && checkID.MatchString(a.ID) {
		return a
	}
	return nil
}

func (s *server) isCancelled(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.active[id]
	return a != nil && a.cancelled
}

func (s *server) isStopping() bool { return s.life != nil && s.life.Err() != nil }

// lifetime ends when this process is told to stop.
func (s *server) lifetime() context.Context {
	if s.life == nil {
		return context.Background()
	}
	return s.life
}

func (s *server) recordsDir() string { return filepath.Join(s.data, "running") }

func (s *server) generatingPath(id string) string {
	return filepath.Join(s.runDir(), id+".generating")
}

// adoptGenerated gives a close the mark that a cancelled one of its checkout
// left while it wrote the generated files. It can then write them again, as a
// close that a restart cut does. An empty mark is not given: that close was
// killed, or cancelled before it went on after a restart, and nobody noted what
// the files looked like. Somebody can have changed them since, so without a mark
// the next close leaves them alone.
func (s *server) adoptGenerated(run *Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.runs {
		if old.State != "cancelled" || old.WorkDir != run.WorkDir {
			continue
		}
		mark := s.generatingPath(old.ID)
		if noted, err := os.ReadFile(mark); err != nil || len(noted) == 0 {
			_ = os.Remove(mark)
			continue
		}
		_ = os.Rename(mark, s.generatingPath(run.ID))
	}
}

// leftover is a command that an earlier process started and did not see end.
type leftover struct {
	*group.Record
	gone chan struct{}
}

// settle finishes what an earlier process could not: it stops the checks that
// outlived it and waits for them. It only waits for a land command.
func (s *server) settle() {
	var checks []*group.Record
	for _, l := range s.left {
		if !l.Land {
			checks = append(checks, l.Record)
		}
	}
	if len(checks) > 0 {
		group.End(checks, group.Grace)
	}
	pause := 100 * time.Millisecond // a land command can take its time
	for wait := s.left; len(wait) > 0; time.Sleep(pause) {
		pause = min(2*pause, 2*time.Second)
		var still []*leftover
		for _, l := range wait {
			if l.Gone() {
				close(l.gone)
			} else {
				still = append(still, l)
			}
		}
		wait = still
	}
}

// awaitLeft holds a run until nothing an earlier process started can run
// beside it: a check in the same checkout or, for a land, another land in the
// same repository.
func (s *server) awaitLeft(ctx context.Context, kind string, dirs ...string) error {
	if len(s.left) == 0 {
		return nil
	}
	places := map[string]bool{}
	for _, dir := range dirs {
		repo, err := gitx.Open(dir)
		if err != nil {
			return err
		}
		places[repo.Root] = true
		if common, err := filepath.EvalSymlinks(repo.CommonDir); err == nil && kind == "land" {
			places[common] = true
		}
	}
	limit := time.After(leftWait)
	for _, l := range s.left {
		if !places[l.Dir] {
			continue
		}
		select {
		case <-l.gone:
		case <-ctx.Done():
			return errStopped
		case <-limit:
			if l.Land {
				return fmt.Errorf("A land command from before a restart is still running (process %d). When it ends, look at the main branch, and land again only if the change is not there.", l.Leader.PID)
			}
			return fmt.Errorf("A check from before a restart may still be running in this checkout (process group %d), so nothing was started beside it. Make sure it has ended, then start this again.", l.Leader.PID)
		}
	}
	return nil
}

// stopRuns ends the checks of this process before it exits. They run in
// process groups of their own and would go on in a checkout that the next
// start checks again. One that is still there at the end has a record.
func (s *server) stopRuns() {
	s.mu.Lock()
	s.end()
	for p := range s.children {
		_ = p.Signal(syscall.SIGTERM)
	}
	s.mu.Unlock()
	for until := time.Now().Add(stopWait); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		s.mu.Lock()
		left := len(s.children)
		s.mu.Unlock()
		if left == 0 && group.Idle(0) {
			return
		}
	}
}

// runChild runs a check or close command of a run. cut says it was stopped with
// this process, or cancelled, so it has no result.
func (s *server) runChild(id string, cmd *exec.Cmd) (cut bool, err error) {
	over := s.during(id) // the run
	cmd.Env = append(cmd.Env, serverPID+"="+strconv.Itoa(os.Getpid()), recordsDir+"="+s.recordsDir())
	s.mu.Lock()
	if over.Err() != nil {
		s.mu.Unlock()
		return true, nil
	}
	if err = cmd.Start(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if s.children == nil {
		s.children = map[*os.Process]string{}
	}
	s.children[cmd.Process] = id
	s.mu.Unlock()
	who := group.Identify(cmd.Process.Pid)
	err = cmd.Wait()
	s.mu.Lock()
	delete(s.children, cmd.Process)
	s.mu.Unlock()
	// Killed alone, it could not end its check, which would go on beside the
	// next one in this checkout.
	group.Abandoned(s.recordsDir(), who)
	if s.isCancelled(id) {
		return true, nil
	}
	if !wasStopped(err) {
		return false, err
	}
	// The app signals the whole process group: the child can end before this
	// process sees its own signal.
	select {
	case <-over.Done():
		return true, nil
	case <-time.After(2 * time.Second):
		if info, err := readServe(s.data); err == nil && info.PID != os.Getpid() {
			s.end() // the run is the other process's now: see errTookOver
			return true, nil
		}
		return false, errors.New("The run was stopped before its checks finished. Start it again.")
	}
}

func wasStopped(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	return exit.ExitCode() == stoppedExit || ok && status.Signaled() && status.Signal() == syscall.SIGTERM
}

// commandLife is the life of a check or close command. It ends when the command
// is told to stop, when the server that started it is gone, or when a next
// start took over one of its commands.
func commandLife(kind string) (context.Context, func()) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	server, err := strconv.Atoi(os.Getenv(serverPID))
	if err != nil {
		// A flow command inside a check is a run of nobody's.
		return runInfo{Kind: kind}.in(ctx), stop
	}
	ctx = runInfo{ID: os.Getenv(runID), Kind: kind, now: os.Getenv(nowFile)}.in(ctx)
	alive := watchParent(ctx, stop, server)
	return group.With(ctx, group.Life{Records: os.Getenv(recordsDir), Alive: alive, End: stop}), stop
}

// watchParent calls stop once this process is no longer a child of parent. Only
// Linux tells a process that its parent died.
func watchParent(ctx context.Context, stop func(), parent int) (alive func() bool) {
	alive = func() bool {
		if os.Getppid() == parent {
			return true
		}
		stop()
		return false
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
				alive()
			}
		}
	}()
	return alive
}
