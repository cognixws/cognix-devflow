package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"syscall"
	"time"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// COGNIX[WS] stops this process whenever it restarts. A check or a close that
// was waiting or running goes on at the next start, under the same run ID:
// checks that passed are reused, and a review already asked for is read, not
// asked for again. A land is not resumed. It may have moved the main branch
// before it was cut, so it ends as interrupted and whoever asked decides.

const (
	resumeTimes = 3             // a run that keeps meeting restarts may be their cause
	resumeAge   = 6 * time.Hour // an older run was forgotten: nobody waits for it
	stopWait    = 4 * time.Second
	stoppedExit = 75 // a check or close that was stopped, not one that failed
	serverPID   = "FLOW_SERVER_PID"
)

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

// goOn continues runs a restart cut, oldest first: each one queues for a
// slot after the one before it has its own, and new ones after the last.
func (s *server) goOn(runs []*Run) {
	sort.Slice(runs, func(i, j int) bool { return runs[i].StartedAt.Before(runs[j].StartedAt) })
	var before chan struct{}
	for _, run := range runs {
		done, admitted := make(chan struct{}), make(chan struct{})
		s.mu.Lock()
		s.done[run.ID] = done
		s.mu.Unlock()
		req := startReq{Kind: run.Kind, WorkDir: run.WorkDir, Args: run.Args, Agent: run.Agent, Workspace: run.Workspace, person: run.person, admitted: run.resume.Project}
		if !run.person && run.Agent != "" {
			// The app verified this caller when the run was asked for.
			req.RequestID = run.ID
		}
		go s.execute(run, done, before, req, func(r *Run, q startReq) {
			close(admitted)
			s.runCommand(r, q)
		})
		before = admitted
	}
	s.mu.Lock()
	s.resumed = before
	s.mu.Unlock()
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

// waitsFor is the review a cut close already asked for on this same change.
func (r *Run) waitsFor(provider, base, head string, blockP3 bool) *askedReview {
	if r.resume == nil || r.resume.Review == nil {
		return nil
	}
	if a := r.resume.Review; a.Provider == provider && a.Base == base && a.Head == head && a.BlockP3 == blockP3 && checkID.MatchString(a.ID) {
		return a
	}
	return nil
}

func (s *server) isStopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// stopRuns ends the checks of this process before it exits. They run in
// process groups of their own and would go on in a checkout that the next
// start checks again.
func (s *server) stopRuns() {
	s.mu.Lock()
	close(s.stop)
	for p := range s.children {
		_ = p.Signal(syscall.SIGTERM)
	}
	s.mu.Unlock()
	for until := time.Now().Add(stopWait); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
		s.mu.Lock()
		left := len(s.children)
		s.mu.Unlock()
		if left == 0 {
			return
		}
	}
}

// runChild runs a check or close command. cut says it was stopped with this
// process, so it has no result.
func (s *server) runChild(cmd *exec.Cmd) (cut bool, err error) {
	cmd.Env = append(cmd.Env, serverPID+"="+strconv.Itoa(os.Getpid()))
	s.mu.Lock()
	if s.isStopping() {
		s.mu.Unlock()
		return true, nil
	}
	if err = cmd.Start(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if s.children == nil {
		s.children = map[*os.Process]bool{}
	}
	s.children[cmd.Process] = true
	s.mu.Unlock()
	err = cmd.Wait()
	s.mu.Lock()
	delete(s.children, cmd.Process)
	s.mu.Unlock()
	if !wasStopped(err) {
		return false, err
	}
	// The app signals the whole process group: the child can end before this
	// process sees its own signal.
	select {
	case <-s.stop:
		return true, nil
	case <-time.After(2 * time.Second):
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
// is told to stop, or when the server that started it is gone.
func commandLife() (context.Context, func()) {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	server, err := strconv.Atoi(os.Getenv(serverPID))
	if err != nil {
		return ctx, cancel
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
				if os.Getppid() != server {
					cancel()
				}
			}
		}
	}()
	return ctx, cancel
}
