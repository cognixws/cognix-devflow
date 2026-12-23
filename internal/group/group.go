// Package group runs a project's command in a process group of its own and
// ends everything the command started. A command that a stop could not end in
// time is recognised later by its record: PID and start time, never one alone.
package group

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Grace is how long a stopped command has to end by itself before it is
// killed. COGNIX[WS] gives an extension's process 5 seconds in all.
var Grace = 3 * time.Second

const (
	killWait = 500 * time.Millisecond // for killed processes to go
	poll     = 50 * time.Millisecond
)

// Life is what the commands of a run depend on.
type Life struct {
	Records string      // folder of the records of running commands; "" keeps none
	Alive   func() bool // false once whoever asked for the run is gone
	End     func()      // ends the run, once another process took one of its records
}

type lifeKey struct{}

// With gives the commands run under the context their life.
func With(ctx context.Context, l Life) context.Context { return context.WithValue(ctx, lifeKey{}, l) }

// ID is a process: a PID is reused, a PID with its start time is not.
type ID struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

// ErrNoRecord says that a command was not started because a next start could
// not have known of it.
var ErrNoRecord = errors.New("The command was not started, because Dev flow could not write its record")

// Record is a running command. Its file belongs to the process that runs the
// command until a next start takes it.
type Record struct {
	Dir     string `json:"dir"`            // its checkout; for a land command, the repository
	Land    bool   `json:"land,omitempty"` // never stopped: it may be changing the main branch
	Boot    string `json:"boot,omitempty"` // PIDs and start times count from a boot
	Owner   ID     `json:"owner"`          // the process that runs it
	Leader  ID     `json:"leader"`
	Members []ID   `json:"members,omitempty"` // its processes, once it was told to stop

	path string
}

var (
	mu      sync.Mutex
	running int // commands of this process that a stop ends
)

// Run runs cmd. When ctx ends the command is stopped, with all it started,
// and the answer is the context's error whatever the command answered. A
// deadline kills it at once.
func Run(ctx context.Context, cmd *exec.Cmd) error { return run(ctx, cmd, &Record{Dir: cmd.Dir}) }

// Land runs the project's land command for a repository. It does not start
// once ctx has ended, and it is left to finish once it has started.
func Land(ctx context.Context, cmd *exec.Cmd, repository string) error {
	if l, _ := ctx.Value(lifeKey{}).(Life); l.Records == "" {
		return cmd.Run() // from a terminal: it ends with whoever started it
	}
	return run(ctx, cmd, &Record{Dir: repository, Land: true})
}

func run(ctx context.Context, cmd *exec.Cmd, r *Record) error {
	life, _ := ctx.Value(lifeKey{}).(Life)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Started and recorded under one lock, so Idle never misses one.
	mu.Lock()
	tell, err := hold(cmd)
	if err != nil {
		mu.Unlock()
		return err
	}
	r.Owner, r.Leader, r.Boot = Identify(os.Getpid()), Identify(cmd.Process.Pid), bootID()
	if life.Records != "" {
		r.path = filepath.Join(life.Records, strconv.Itoa(r.Leader.PID)+"-"+strconv.FormatInt(time.Now().UnixNano(), 36)+recorded)
		err = r.save()
	}
	if err == nil && life.Records != "" { // from a terminal it stays with whoever started it
		apart(ctx, r.Leader.PID)
	}
	// Asked once the record is there: a next start then finds the command, or
	// the command finds that whoever asked is gone.
	if err == nil && (ctx.Err() != nil || life.Alive != nil && !life.Alive()) {
		err = context.Canceled
	}
	if err != nil {
		mu.Unlock()
		tell.Close()
		cmd.Wait()
		r.forget()
		return err
	}
	_, _ = tell.WriteString("\n")
	tell.Close()
	if !r.Land {
		running++
		defer func() { mu.Lock(); running--; mu.Unlock() }()
	}
	mu.Unlock()

	ended, stop := make(chan struct{}), ctx.Done()
	go func() { err = cmd.Wait(); close(ended) }()
	if r.Land {
		stop = nil
	}
	select {
	case <-ended:
		if r.Land {
			r.forget()
			return err
		}
		if ctx.Err() == nil {
			if r.forget() {
				return err
			}
			// A next start took the record, so it may have stopped the command:
			// this answer is not the command's own.
			if life.End != nil {
				life.End()
			}
			return context.Canceled
		}
	case <-stop:
	}
	grace := Grace
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		grace = 0
	}
	if len(End([]*Record{r}, grace)) == 0 {
		r.forget()
	}
	select {
	case <-ended:
	case <-time.After(killWait):
	}
	return ctx.Err()
}

// hold starts cmd as a shell that becomes the command, with the same PID and
// start time, once it reads a line from tell. It ends if tell is closed first.
func hold(cmd *exec.Cmd) (tell *os.File, err error) {
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	wait, tell, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer wait.Close()
	cmd.Args = append([]string{"/bin/sh", "-c", `read -r go <&3 && exec 3<&- && exec "$@"`, "sh", cmd.Path}, cmd.Args[1:]...)
	cmd.Path, cmd.ExtraFiles = "/bin/sh", []*os.File{wait}
	if err := cmd.Start(); err != nil {
		tell.Close()
		return nil, err
	}
	return tell, nil
}

// Idle waits until this process runs no command that a stop ends.
func Idle(wait time.Duration) bool {
	for until := time.Now().Add(wait); ; time.Sleep(poll) {
		mu.Lock()
		n := running
		mu.Unlock()
		if n == 0 || time.Now().After(until) {
			return n == 0
		}
	}
}

const (
	recorded = ".json"
	taken    = ".taken"
)

// Take takes over the records of commands whose process did not see them end.
// From then on that process, if it is still there, accepts no result of theirs:
// whatever a check answers to a stop by its new owner is not a pass. A record
// that is gone by then is of a command that ended by itself.
func Take(folder string) ([]*Record, error) {
	names, _ := filepath.Glob(filepath.Join(folder, "*"+recorded))
	for _, name := range names {
		if err := os.Rename(name, strings.TrimSuffix(name, recorded)+taken); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	names, _ = filepath.Glob(filepath.Join(folder, "*"+taken))
	var out []*Record
	for _, name := range names {
		b, err := os.ReadFile(name)
		r := &Record{path: name}
		if err == nil && json.Unmarshal(b, r) == nil && r.Leader.PID > 1 {
			out = append(out, r)
		}
	}
	return out, nil
}

// Abandoned ends what a process left running when it was killed and could not
// end it itself. A land command is left to finish. What could not be ended
// keeps its record, for the next start.
func Abandoned(folder string, owner ID) {
	names, _ := filepath.Glob(filepath.Join(folder, "*"+recorded))
	var left []*Record
	for _, name := range names {
		r := &Record{path: strings.TrimSuffix(name, recorded) + taken}
		b, err := os.ReadFile(name)
		if err == nil && json.Unmarshal(b, r) == nil && r.Owner == owner && r.Leader.PID > 1 && !r.Land && os.Rename(name, r.path) == nil {
			left = append(left, r)
		}
	}
	if len(left) == 0 {
		return
	}
	End(left, Grace)
	for _, r := range left {
		r.Gone()
	}
}

// Gone says whether the command has ended, and forgets it then. A land command
// ends with its leader, as when its own process waits for it. A check has
// ended once nothing it started is left.
func (r *Record) Gone() bool {
	all := list()
	found, doubt := r.processes(all)
	if r.Land && all != nil {
		doubt, found = false, slices.DeleteFunc(found, func(p process) bool { return p.ID != r.Leader })
	}
	if len(found) > 0 || doubt {
		return false
	}
	r.forget()
	return true
}

func (r *Record) save() error {
	if r.path == "" {
		return nil
	}
	b, _ := json.Marshal(r)
	err := os.MkdirAll(filepath.Dir(r.path), 0o700)
	if err == nil {
		err = os.WriteFile(r.path+".tmp", b, 0o600)
	}
	if err == nil {
		err = os.Rename(r.path+".tmp", r.path)
	}
	if err != nil {
		_ = os.Remove(r.path + ".tmp")
		return fmt.Errorf("%w: %w", ErrNoRecord, err)
	}
	return nil
}

// forget removes the record, and says whether it was still this process's.
func (r *Record) forget() bool {
	return r.path == "" || !errors.Is(os.Remove(r.path), fs.ErrNotExist)
}

// End stops commands: it asks each one's own group to end and, after grace,
// kills every group it has. A command can keep others in groups of their own,
// which only it can ask. End returns the records that still have processes.
func End(records []*Record, grace time.Duration) []*Record {
	all := list()
	for _, r := range records {
		found, _ := r.processes(all)
		_ = r.save() // a next start then knows them all
		if grace > 0 {
			signal(found, syscall.SIGTERM, r.Leader.PID)
		}
	}
	killed := false
	for until := time.Now().Add(grace); ; time.Sleep(poll) {
		var left []*Record
		all = list()
		late := !time.Now().Before(until)
		for _, r := range records {
			found, doubt := r.processes(all)
			if len(found) == 0 && !doubt {
				continue
			}
			left = append(left, r)
			if late && !killed {
				signal(found, syscall.SIGKILL, 0)
			}
		}
		if len(left) == 0 {
			return nil
		}
		if late && killed {
			for _, r := range left {
				_ = r.save()
			}
			return left
		}
		if late {
			killed, until = true, time.Now().Add(killWait)
		}
	}
}

// processes finds what is left of the command: the processes it is known by,
// all they started and all in the groups of these. It remembers them, since
// one whose parent ends is no longer linked to it. doubt says that the
// leader's group has processes but none that can be recognised: they may be
// the command's, so they are waited for and never signalled.
func (r *Record) processes(all []process) (found []process, doubt bool) {
	if r.Boot != bootID() {
		return nil, false
	}
	if all == nil { // no list to judge by
		return nil, syscall.Kill(-r.Leader.PID, 0) == nil
	}
	known, pids, groups := map[ID]bool{r.Leader: true}, map[int]bool{}, map[int]bool{}
	for _, m := range r.Members {
		known[m] = true
	}
	mine := syscall.Getpgrp()
	for grew := true; grew; {
		grew = false
		for _, p := range all {
			if pids[p.PID] || p.group == mine || !known[p.ID] && !pids[p.parent] && !groups[p.group] {
				continue
			}
			pids[p.PID], groups[p.group], grew = true, true, true
			found = append(found, p)
		}
	}
	r.Members = r.Members[:0]
	for _, p := range found {
		r.Members = append(r.Members, p.ID)
	}
	if len(found) > 0 {
		return found, false
	}
	for _, p := range all {
		if p.PID == r.Leader.PID {
			return nil, false // reused, which needs the group to have been empty
		}
		doubt = doubt || p.group == r.Leader.PID
	}
	return nil, doubt
}

// signal signals the groups of these processes, or only one of them.
func signal(found []process, sig syscall.Signal, only int) {
	done := map[int]bool{}
	for _, p := range found {
		if p.group > 1 && !done[p.group] && (only == 0 || p.group == only) {
			done[p.group] = true
			_ = syscall.Kill(-p.group, sig)
		}
	}
}
