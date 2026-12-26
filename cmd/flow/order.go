package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// The checks and closes of every workspace share a few places (seats.go).
// What waits for one is a single list, in the order it was asked for. Next
// moves a run up in it, and Cancel ends a run that waits or runs. Lands are not
// in it: those of one repository wait for each other, and for nothing else.

// active is what this process knows of a run that has not ended yet. It stays
// for a cancelled one until nothing of it is left.
type active struct {
	run       *Run
	turn      chan struct{}   // closed when a check or close gets its place
	ctx       context.Context // ends when the run is cancelled or this process stops
	stop      context.CancelFunc
	place     bool // it holds one
	lent      bool // it gave that back while its check only waits
	cancelled bool
	gone      chan struct{} // closed when nothing of it is left
}

// enter starts to follow a run; under mu.
func (s *server) enter(run *Run) *active {
	if a := s.active[run.ID]; a != nil {
		return a
	}
	a := &active{run: run, gone: make(chan struct{})}
	a.ctx, a.stop = context.WithCancel(s.lifetime())
	if s.active == nil {
		s.active = map[string]*active{}
	}
	s.active[run.ID] = a
	return a
}

// queue puts a check or close at the end of the list; under mu.
func (s *server) queue(run *Run) *active {
	a := s.enter(run)
	a.turn = make(chan struct{})
	s.waiting = append(s.waiting, run)
	return a
}

// callNext gives the free places to the first runs in the list, numbers the
// rest and saves what changed; under mu. A process that is stopping starts
// nothing. It still numbers what is asked for or moved meanwhile, because the
// next one goes on in that order.
func (s *server) callNext() (started []*Run) {
	for len(s.waiting) > 0 && s.taken < max(1, s.places) && !s.isStopping() {
		run := s.waiting[0]
		s.waiting = s.waiting[1:]
		s.taken++
		s.active[run.ID].place = true
		run.Position = 0
		s.save(run)
		close(s.active[run.ID].turn)
		started = append(started, run)
	}
	for i, run := range s.waiting {
		if run.Position != i+1 {
			run.Position = i + 1
			s.save(run)
		}
	}
	return started
}

// giveBack frees the place of a run, once; under mu.
func (s *server) giveBack(a *active) (started []*Run) {
	if !a.place {
		return nil
	}
	a.place = false
	s.taken--
	return s.callNext()
}

// leave forgets a run of which nothing is left.
func (s *server) leave(id string) {
	s.mu.Lock()
	a := s.active[id]
	if a == nil {
		s.mu.Unlock()
		return
	}
	delete(s.active, id)
	started := s.giveBack(a)
	s.mu.Unlock()
	a.stop()
	_ = os.Remove(s.nowPath(id))
	close(a.gone)
	for _, run := range started {
		s.announce(run)
	}
}

// during ends when the run is cancelled or this process is told to stop.
func (s *server) during(id string) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.active[id]; a != nil {
		return a.ctx
	}
	return s.lifetime()
}

// awaitCancelled holds a run until nothing of a cancelled one is left in the
// same checkout: its processes, or a review it was asking for.
func (s *server) awaitCancelled(id string, dirs ...string) error {
	root := func(dir string) string {
		if repo, err := gitx.Open(dir); err == nil {
			return repo.Root
		}
		return dir
	}
	ctx := s.during(id)
	for {
		s.mu.Lock()
		var ending []*active
		for other, a := range s.active {
			if other != id && a.cancelled {
				ending = append(ending, a)
			}
		}
		s.mu.Unlock()
		i := slices.IndexFunc(ending, func(a *active) bool {
			return slices.ContainsFunc(dirs, func(dir string) bool { return root(dir) == root(a.run.WorkDir) })
		})
		if i < 0 {
			return nil
		}
		select {
		case <-ending[i].gone:
		case <-ctx.Done():
			return errStopped
		}
	}
}

// actor is who asks to cancel or move a run: the person, or an agent that
// COGNIX[WS] named.
type actor struct {
	person    bool
	agent     string
	workspace string
	made      map[string]bool   // the agents it created, that still have a branch
	creator   map[string]string // of each agent that has one
	names     map[string]string
}

// actor reads who created whom. An agent that is archived, or whose branch is
// checked out nowhere, is in no list: then only itself and the person are known
// to have a say in its runs.
func (s *server) actor(agent, workspace string) actor {
	who := actor{agent: agent, workspace: workspace, made: map[string]bool{}, creator: map[string]string{}, names: map[string]string{}}
	host := hostapi.FromEnv()
	if host == nil {
		return who
	}
	if agents, err := host.Agents(workspace); err == nil {
		for _, a := range agents {
			who.names[a.ID] = a.Name
		}
	}
	streams, _ := host.WorkStreams()
	for _, stream := range streams {
		if stream.AgentID == "" || stream.Archived || stream.State == "archived" {
			continue
		}
		who.creator[stream.AgentID] = stream.Creator
		who.made[stream.AgentID] = agent != "" && stream.Creator == agent
		if stream.AgentName != "" {
			who.names[stream.AgentID] = stream.AgentName
		}
	}
	return who
}

func (who actor) name(agent string) string { return or(who.names[agent], "agent "+agent) }

// may says whether a run is the actor's to cancel or move.
func (who actor) may(run *Run) bool {
	return who.person || !run.person && run.Agent != "" && (run.Agent == who.agent || who.made[run.Agent])
}

// refusal says who can.
func (who actor) refusal(run *Run, what string) error {
	switch creator := who.creator[run.Agent]; {
	case run.person || run.Agent == "":
		return fmt.Errorf("The person started this %s, so only they can %s it, on the Queue tab.", run.Kind, what)
	case creator != "":
		return fmt.Errorf("Only %s, who asked for this %s, %s, who created %s, or the person can %s it.", who.name(run.Agent), run.Kind, who.name(creator), who.name(run.Agent), what)
	default:
		return fmt.Errorf("Only %s, who asked for this %s, or the person can %s it.", who.name(run.Agent), run.Kind, what)
	}
}

var errNoRun = errors.New("There is no check or close with that run in this workspace. The status tool lists the ones you can cancel or move.")

// theirs finds a run that the actor can cancel or move; under mu.
func (s *server) theirs(id, what string, who actor) (*Run, error) {
	run := s.runs[id]
	switch {
	case run == nil || !who.person && run.Workspace != who.workspace:
		return nil, errNoRun
	case run.Kind == "land":
		return nil, fmt.Errorf("Lands have a queue of their own, so %s does not reach this one. In a project with a land queue, the person can move or stop a waiting land on the Queue tab or on its Merge card.", what)
	case !who.may(run):
		return nil, who.refusal(run, map[string]string{"cancel": "cancel", "next": "move"}[what])
	case run.State == "cancelled":
		return nil, fmt.Errorf("This %s was already cancelled by %s.", run.Kind, run.cancelledBy())
	case run.State != "running" && what == "cancel":
		read := " Read it with wait."
		if who.person {
			read = ""
		}
		return nil, fmt.Errorf("This %s had already ended, so nothing was cancelled and its result stays.%s", run.Kind, read)
	case run.State != "running":
		return nil, fmt.Errorf("This %s has already ended.", run.Kind)
	}
	return run, nil
}

// cancel ends a check or close. Of the cancel and the result the first one
// saved counts. The run has no result and was never a pass, and whoever waits
// for it is told at once. If it was running, only its own processes are ended,
// and its place is free when they are gone. The answer waits for that too, so
// that whoever cancelled can change the checkout right after it.
func (s *server) cancel(id string, who actor) (Run, error) {
	s.mu.Lock()
	run, err := s.theirs(id, "cancel", who)
	if err != nil {
		s.mu.Unlock()
		return Run{}, err
	}
	now := time.Now().UTC()
	run.State, run.EndedAt, run.Position, run.ExitCode = "cancelled", &now, 0, 1
	if !who.person {
		run.CancelledBy = who.name(who.agent)
	}
	var kept *resume
	if run.Kind == "close" {
		// The app has no way to stop a review it was asked for: the next close
		// of the commit reads it. This also keeps one whose request is still on
		// its way (see asked).
		kept = &resume{}
		if run.resume != nil {
			kept.Review = run.resume.Review
		}
	}
	run.resume = kept
	s.save(run)
	if done := s.done[id]; done != nil {
		delete(s.done, id)
		close(done)
	}
	s.waiting = slices.DeleteFunc(s.waiting, func(r *Run) bool { return r == run })
	started := s.callNext()
	a, busy := s.active[id], false
	if a != nil {
		a.cancelled = true
		a.stop()
		for p, owner := range s.children {
			if owner == id {
				busy = true
				s.endChild(p)
			}
		}
		if !busy {
			started = append(started, s.giveBack(a)...)
		}
	}
	snapshot := *run
	s.mu.Unlock()
	s.announce(run)
	for _, r := range started {
		s.announce(r)
	}
	if busy {
		select {
		case <-a.gone:
		case <-time.After(stopWait + time.Second):
		}
	}
	return snapshot, nil
}

// endChild asks a check or close command to end. It then ends the check it runs,
// as after a restart. One that does not is killed, and runChild ends its check.
func (s *server) endChild(p *os.Process) {
	_ = p.Signal(syscall.SIGTERM)
	time.AfterFunc(stopWait, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, there := s.children[p]; there {
			_ = p.Kill()
		}
	})
}

// next moves a waiting check or close up. The person moves it to the front. An
// agent moves it past its own runs and those of agents it created, and stops at
// the first of anyone else. It never stops a run that has started.
func (s *server) next(id string, who actor) (Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.theirs(id, "next", who)
	if err != nil {
		return Run{}, err
	}
	from := slices.Index(s.waiting, run)
	if from < 0 {
		return Run{}, fmt.Errorf("This %s has already started, so there is nothing to move.", run.Kind)
	}
	to := from
	for to > 0 && (who.person || who.may(s.waiting[to-1])) {
		to--
	}
	if to == from {
		if from == 0 {
			return Run{}, fmt.Errorf("This %s is already the first in the list. It starts when a place is free.", run.Kind)
		}
		return Run{}, fmt.Errorf("This %s stays %s in the list, because %s is ahead of it. An agent only passes its own runs and those of agents it created.", run.Kind, ordinal(from+1), who.describe(s.waiting[from-1]))
	}
	s.waiting = slices.Insert(slices.Delete(s.waiting, from, from+1), to, run)
	s.callNext()
	snapshot := *run
	if to > 0 {
		snapshot.Note = fmt.Sprintf("Next is %s, which only the person can pass.", who.describe(s.waiting[to-1]))
	}
	go s.announce(run)
	return snapshot, nil
}

// describe names somebody else's run without showing another workspace's.
func (who actor) describe(run *Run) string {
	switch {
	case !who.person && run.Workspace != who.workspace:
		return "a " + run.Kind + " of another workspace"
	case run.person || run.Agent == "":
		return "a " + run.Kind + " the person started"
	}
	return "a " + run.Kind + " by " + who.name(run.Agent)
}

func (r *Run) cancelledBy() string { return or(r.CancelledBy, "the person") }

// waits says whether a check or close has no place yet.
func (r *Run) waits() bool { return r.State == "running" && r.Kind != "land" && r.Position > 0 }

// actionable lists the checks and closes that the actor can cancel or move:
// what runs, and then what waits, in order.
func (s *server) actionable(who actor) []runLine {
	s.mu.Lock()
	var mine []Run
	for _, run := range s.runs {
		if run.State == "running" && run.Kind != "land" && run.Workspace == who.workspace && who.may(run) {
			mine = append(mine, *run)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(mine, func(a, b Run) int {
		if a.Position != b.Position {
			return a.Position - b.Position
		}
		return a.StartedAt.Compare(b.StartedAt)
	})
	var out []runLine
	for i := range mine {
		line := runLine{ID: mine[i].ID, Kind: mine[i].Kind, Branch: mine[i].Branch, Position: mine[i].Position, StartedAt: mine[i].StartedAt, Now: s.now(&mine[i])}
		if mine[i].Agent != who.agent {
			line.Agent = who.name(mine[i].Agent)
		}
		out = append(out, line)
	}
	return out
}

// runLine is a run in the answer of the status tool.
type runLine struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Branch    string    `json:"branch,omitempty"`
	Agent     string    `json:"agent,omitempty"`    // "" for the caller's own
	Position  int       `json:"position,omitempty"` // 0 once it runs
	StartedAt time.Time `json:"startedAt"`
	Now       *progress `json:"now,omitempty"`
}

func describeRuns(result toolResult, lines []runLine) toolResult {
	if len(lines) == 0 || len(result.Content) == 0 {
		return result
	}
	if result.StructuredContent == nil {
		result.StructuredContent = map[string]any{}
	}
	result.StructuredContent["runs"] = lines
	var b strings.Builder
	b.WriteString("\nChecks and closes you can cancel, or move up with next while they wait:")
	for _, l := range lines {
		where := "running"
		if l.Position > 0 {
			where = "waiting, " + ordinal(l.Position) + " in the list"
		}
		where += ", asked for " + time.Since(l.StartedAt).Round(time.Second).String() + " ago"
		fmt.Fprintf(&b, "\n- %s of %s", l.Kind, or(l.Branch, "a detached HEAD"))
		if l.Agent != "" {
			b.WriteString(" by " + l.Agent)
		}
		fmt.Fprintf(&b, ": %s (run %s)", where, l.ID)
		b.WriteString(l.Now.line())
	}
	result.Content[0].Text += b.String()
	return result
}
