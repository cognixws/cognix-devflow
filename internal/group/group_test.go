package group

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// As a helper this binary keeps a command in a session of its own, as a
// wrapper that runs a gate does, or leaves it there, as a daemon does.
func TestMain(m *testing.M) {
	if script := os.Getenv("GROUP_TEST_SESSION"); script != "" {
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if cmd.Start(); os.Getenv("GROUP_TEST_LEAVE") == "" {
			cmd.Wait()
		}
		os.Exit(0)
	}
	if out := os.Getenv("GROUP_TEST_SERVICE"); out != "" {
		service(out)
		os.Exit(0)
	}
	Grace = 300 * time.Millisecond
	os.Exit(m.Run())
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("never: " + what)
		}
	}
}

func lines(path string) []string {
	b, _ := os.ReadFile(path)
	return strings.Fields(string(b))
}

func aliveID(pid string) bool {
	n, _ := strconv.Atoi(pid)
	for _, p := range list() {
		if p.PID == n {
			return true
		}
	}
	return false
}

// records counts the records in a folder without taking them.
func records(t *testing.T, folder string) []*Record {
	t.Helper()
	copied := t.TempDir()
	names, _ := filepath.Glob(filepath.Join(folder, "*"))
	for _, name := range names {
		if b, err := os.ReadFile(name); err == nil && !strings.HasSuffix(name, ".tmp") {
			os.WriteFile(filepath.Join(copied, filepath.Base(name)), b, 0o600)
		}
	}
	out, err := Take(copied)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// forever ends with the test's folder, so nothing of a test that failed stays.
const forever = `while [ -d "$PWD" ]; do sleep 0.05; done`

// pastDeadline ends like a deadline, but only once the test says so: a real one
// can pass before a busy computer has started the command.
type pastDeadline struct{ context.Context }

func (c pastDeadline) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

// A stop ends everything the command started, and never reads as success.
func TestStopEndsAllItStarted(t *testing.T) {
	self, _ := os.Executable()
	session := func(script string) string { return fmt.Sprintf("GROUP_TEST_SESSION=%q %s", script, self) }
	for _, tc := range []struct {
		name, script string // each process adds its PID to the file pids
		n            int
		log          string
	}{
		{"asked to end", `trap 'echo asked >> log; exit 0' TERM; echo $$ >> pids; ` + forever, 1, "asked"},
		{"ignores it", `trap '' TERM; echo $$ >> pids; ` + forever, 1, ""},
		{"leaves a child behind", `(trap '' TERM; echo x >> pids2; ` + forever + `) & echo $! >> pids; echo $$ >> pids; wait`, 2, ""},
		{"keeps a session of its own that ignores it", `echo $$ >> pids; ` + session(`trap '' TERM; echo \$\$ >> pids; `+forever), 2, ""},
		{"keeps one, and ends before it", `trap 'exit 0' TERM; ` + session(`trap '' TERM; echo \$\$ >> pids; `+forever) + ` & echo $$ >> pids; wait`, 2, ""},
	} {
		for _, deadline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, deadline %v", tc.name, deadline), func(t *testing.T) {
				t.Parallel()
				dir, folder := t.TempDir(), t.TempDir()
				ctx, cancel := context.WithCancel(With(context.Background(), Life{Records: folder}))
				want := context.Canceled
				defer cancel()
				if deadline {
					ctx, want = pastDeadline{ctx}, context.DeadlineExceeded
				}
				cmd := exec.Command("/bin/sh", "-c", tc.script)
				cmd.Dir = dir
				t.Cleanup(func() {
					for _, pid := range lines(dir + "/pids") {
						if n, _ := strconv.Atoi(pid); aliveID(pid) {
							syscall.Kill(n, syscall.SIGKILL)
						}
					}
				})
				done := make(chan error, 1)
				go func() { done <- Run(ctx, cmd) }()
				eventually(t, "it starts", func() bool { return len(lines(dir+"/pids")) == tc.n && len(records(t, folder)) == 1 })
				cancel()
				if err := <-done; !errors.Is(err, want) {
					t.Fatalf("answered %v", err)
				}
				for _, pid := range lines(dir + "/pids") {
					if aliveID(pid) {
						t.Errorf("%s is still there", pid)
					}
				}
				if log := strings.Join(lines(dir+"/log"), " "); !deadline && log != tc.log || deadline && log != "" {
					t.Errorf("log %q", log)
				}
				if n := len(records(t, folder)); n != 0 {
					t.Errorf("%d records left", n)
				}
			})
		}
	}
}

// What was there before the command, and what detached itself from it, goes on.
func TestWhatAStopDoesNotReach(t *testing.T) {
	self, _ := os.Executable()
	dir, folder := t.TempDir(), t.TempDir()
	before := exec.Command("sleep", "30")
	before.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := before.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { before.Process.Kill(); before.Wait() }()
	ctx, cancel := context.WithCancel(With(context.Background(), Life{Records: folder}))
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf(`GROUP_TEST_LEAVE=1 GROUP_TEST_SESSION='echo $$ >> daemon; sleep 30' %s; echo $$ >> pids; %s`, self, forever))
	cmd.Dir = dir
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cmd) }()
	eventually(t, "both start", func() bool { return len(lines(dir+"/pids")) == 1 && len(lines(dir+"/daemon")) == 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || aliveID(lines(dir + "/pids")[0]) || len(records(t, folder)) != 0 {
		t.Fatalf("%v, the command is alive: %v", err, aliveID(lines(dir + "/pids")[0]))
	}
	daemon := lines(dir + "/daemon")[0]
	if !aliveID(strconv.Itoa(before.Process.Pid)) || !aliveID(daemon) {
		t.Fatal("it reached a process that is not the command's")
	}
	n, _ := strconv.Atoi(daemon)
	syscall.Kill(-n, syscall.SIGKILL)
}

// late is a context that has ended once a file exists, before its Done says so.
type late struct {
	context.Context
	path string
}

func (c late) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		return context.Canceled
	}
	return nil
}

// A land command that started is not stopped, and answers as usual.
func TestALandCommandFinishes(t *testing.T) {
	out := t.TempDir()
	ctx, cancel := context.WithCancel(With(context.Background(), Life{Records: out + "/records"}))
	cmd := exec.Command("/bin/sh", "-c", "echo x > started; while [ ! -e go ]; do sleep 0.02; done; echo x > landed")
	cmd.Dir = out
	done := make(chan error, 1)
	go func() { done <- Land(ctx, cmd, "/repository") }()
	eventually(t, "it starts", func() bool { return len(lines(out+"/started")) == 1 && len(records(t, out+"/records")) == 1 })
	if r := records(t, out+"/records")[0]; !r.Land || r.Dir != "/repository" || r.Gone() {
		t.Fatalf("%+v", r)
	}
	cancel()
	if !Idle(0) {
		t.Fatal("a stop waits for it")
	}
	time.Sleep(2 * Grace)
	os.WriteFile(out+"/go", nil, 0o600)
	if err := <-done; err != nil || len(lines(out+"/landed")) != 1 || len(records(t, out+"/records")) != 0 {
		t.Fatalf("%v, landed %v", err, lines(out+"/landed"))
	}
}

func TestRunAnswersTheCommand(t *testing.T) {
	folder := t.TempDir()
	ctx := With(context.Background(), Life{Records: folder})
	if err := Run(ctx, exec.Command("true")); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := Run(ctx, exec.Command("/bin/sh", "-c", "exit 7")); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatal(err)
	}
	if err := Run(ctx, exec.Command("/no/such/command")); err == nil {
		t.Fatal("no error")
	}
	// The end can come once the command passed and before anyone knows it.
	ended := filepath.Join(t.TempDir(), "ended")
	if err := Run(late{ctx, ended}, exec.Command("touch", ended)); !errors.Is(err, context.Canceled) {
		t.Fatalf("answered %v", err)
	}
	// Nothing starts after the end, nor once whoever asked is gone.
	over, cancel := context.WithCancel(ctx)
	cancel()
	gone := With(context.Background(), Life{Records: folder, Alive: func() bool { return false }})
	for _, ctx := range []context.Context{over, gone} {
		out := filepath.Join(t.TempDir(), "ran")
		if err := Run(ctx, exec.Command("touch", out)); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := Land(ctx, exec.Command("touch", out), "/r"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if _, err := os.Stat(out); err == nil {
			t.Fatal("it ran")
		}
	}
	if len(records(t, folder)) != 0 || !Idle(0) {
		t.Fatal("something is left")
	}
}

// Once a next start took its record, whatever a command answers is not its own
// result: it may be the answer to that start's stop.
func TestATakenRecordTakesTheResult(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		take, stop   bool
		want         error
	}{
		{"nobody took it", "", false, false, nil},
		{"passes when it is stopped", `trap 'exit 0' TERM; `, true, true, context.Canceled},
		{"fails when it is stopped", `trap 'exit 1' TERM; `, true, true, context.Canceled},
		{"passes by itself after that", "", true, false, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, folder := t.TempDir(), t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx = With(ctx, Life{Records: folder, End: cancel})
			cmd := exec.Command("/bin/sh", "-c", tc.script+"echo $$ >> pids; while [ ! -e go ]; do sleep 0.02; done")
			cmd.Dir = dir
			done := make(chan error, 1)
			go func() { done <- Run(ctx, cmd) }()
			eventually(t, "it starts", func() bool { return len(lines(dir+"/pids")) == 1 })
			if tc.take {
				left, err := Take(folder)
				if err != nil || len(left) != 1 {
					t.Fatalf("%v, %v", left, err)
				}
				if tc.stop {
					End(left, Grace)
				}
			}
			os.WriteFile(dir+"/go", nil, 0o600)
			if err := <-done; !errors.Is(err, tc.want) {
				t.Fatalf("answered %v", err)
			}
			if (ctx.Err() != nil) != tc.take {
				t.Fatalf("the run ended: %v", ctx.Err())
			}
			left, _ := Take(folder)
			if n := len(left); n != map[bool]int{true: 1}[tc.take] || n == 1 && !left[0].Gone() || len(records(t, folder)) != 0 {
				t.Fatalf("%d records left", n)
			}
		})
	}
}

// Nothing runs that a next start would not know of.
func TestNothingRunsWithoutARecord(t *testing.T) {
	out := t.TempDir()
	os.WriteFile(out+"/file", nil, 0o600)
	ctx := With(context.Background(), Life{Records: out + "/file/records"})
	touch := func() *exec.Cmd { return exec.Command("touch", out+"/ran") }
	if err := Run(ctx, touch()); !errors.Is(err, ErrNoRecord) {
		t.Error(err)
	}
	if err := Land(ctx, touch(), "/r"); !errors.Is(err, ErrNoRecord) || !strings.HasPrefix(err.Error(), ErrNoRecord.Error()+": ") {
		t.Error(err)
	}
	if _, err := os.Stat(out + "/ran"); err == nil {
		t.Error("it ran")
	}
	// Whoever asked is looked for once the record is there. Otherwise a next
	// start could miss a command that starts at the same moment.
	seen := 0
	ctx = With(context.Background(), Life{Records: out + "/records", Alive: func() bool {
		seen = len(records(t, out+"/records"))
		return true
	}})
	if err := Run(ctx, touch()); err != nil || seen != 1 {
		t.Errorf("%v, %d records when it started", err, seen)
	}
	// A record that nobody can take is not read, and the start is told.
	if os.Getuid() == 0 {
		return
	}
	os.WriteFile(out+"/records/r.json", []byte(`{"leader":{"pid":77}}`), 0o600)
	os.Chmod(out+"/records", 0o500)
	defer os.Chmod(out+"/records", 0o700)
	if left, err := Take(out + "/records"); err == nil || len(left) != 0 {
		t.Errorf("%v %v", left, err)
	}
}

// The command gets its own arguments, input, environment and no other file.
func TestTheCommandIsItself(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", `echo "$0 $1 $2 $# $V"; cat; ls /dev/fd 2>/dev/null | tr '\n' ' '; [ $$ = $(ps -o pgid= -p $$ | tr -d ' ') ] && echo own`, "zero", "a b", "$c")
	cmd.Env = append(os.Environ(), "V=v")
	cmd.Stdin = strings.NewReader("in\n")
	var out strings.Builder
	cmd.Stdout = &out
	if err := Run(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(out.String(), "\n"); len(got) < 3 || got[0] != "zero a b $c 2 v" || got[1] != "in" || !strings.HasSuffix(got[2], "own") || strings.Contains(got[2], "4") {
		t.Fatalf("%q", out.String())
	}
}

// survivor is a command whose own process is not there to see it end.
func survivor(t *testing.T, folder, script string) (*Record, *exec.Cmd) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	eventually(t, "it starts", func() bool { return len(lines(dir+"/pids")) > 0 })
	r := &Record{Dir: dir, Leader: Identify(cmd.Process.Pid), Boot: bootID(), path: filepath.Join(folder, "r.json")}
	r.save()
	return r, cmd
}

// A later process recognises what an earlier one left by PID and start time,
// never by one of them.
func TestLeftFromAnEarlierProcess(t *testing.T) {
	stubborn := `trap '' TERM; echo $$ >> pids; ` + forever
	for _, tc := range []struct {
		name   string
		script string
		change func(*Record, *exec.Cmd)
		waits  bool // something of it may be left
		ends   bool // End may signal it
	}{
		{"the same process", stubborn, func(*Record, *exec.Cmd) {}, true, true},
		{"the PID of another process", stubborn, func(r *Record, _ *exec.Cmd) { r.Leader.Start = "1" }, false, false},
		{"from an earlier boot", stubborn, func(r *Record, _ *exec.Cmd) { r.Boot = "other" }, false, false},
		{"the leader ended, its group did not", `(trap '' TERM; ` + forever + `) & echo $! >> pids; wait`, func(_ *Record, c *exec.Cmd) { c.Process.Kill(); c.Wait() }, true, false},
		{"the same, with its processes known", `(trap '' TERM; ` + forever + `) & echo $! >> pids; wait`, func(r *Record, c *exec.Cmd) {
			r.processes(list())
			c.Process.Kill()
			c.Wait()
		}, true, true},
		{"all ended", stubborn, func(_ *Record, c *exec.Cmd) { c.Process.Kill(); c.Wait() }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder := t.TempDir()
			r, cmd := survivor(t, folder, tc.script)
			tc.change(r, cmd)
			r.save()
			left, _ := Take(folder)
			if len(left) != 1 || left[0].Dir != r.Dir || left[0].Leader != r.Leader {
				t.Fatalf("read %+v", left)
			}
			if tc.waits {
				if left[0].Gone() {
					t.Fatal("not waited for")
				}
				if n := len(End(left, Grace)); (n == 0) != tc.ends {
					t.Fatalf("%d left after End", n)
				}
			} else {
				End(left, Grace)
				eventually(t, "it is gone", left[0].Gone)
				if len(records(t, folder)) != 0 {
					t.Fatal("the record stays")
				}
			}
			pid := lines(r.Dir + "/pids")[0]
			if there := aliveID(pid); there == (tc.ends || tc.name == "all ended") {
				t.Fatalf("process alive: %v", there)
			}
			if tc.waits && !tc.ends { // it is waited for until it ends
				n, _ := strconv.Atoi(pid)
				syscall.Kill(n, syscall.SIGKILL)
				eventually(t, "it is gone", left[0].Gone)
			}
		})
	}
	// A land command is over when its leader is, whatever it left running.
	folder := t.TempDir()
	r, cmd := survivor(t, folder, forever+` & echo $! >> pids; wait`)
	r.Land = true
	if r.Gone() {
		t.Fatal("the land command still runs")
	}
	cmd.Process.Kill()
	cmd.Wait()
	if !r.Gone() || len(records(t, folder)) != 0 {
		t.Fatal("the land command ended")
	}
	// What is not a record is left alone.
	os.WriteFile(filepath.Join(folder, "x.json"), []byte("{"), 0o600)
	if len(records(t, folder)) != 0 {
		t.Fatal("read a broken record")
	}
}

// A process that was killed alone leaves its command to whoever started it. A
// command of another process goes on, and so does a land command.
func TestAbandoned(t *testing.T) {
	owner := ID{PID: 7, Start: "7"}
	for name, tc := range map[string]struct {
		change func(*Record)
		ends   bool
	}{
		"its own":                 {func(*Record) {}, true},
		"of another process":      {func(r *Record) { r.Owner.PID = 8 }, false},
		"of a reused PID":         {func(r *Record) { r.Owner.Start = "8" }, false},
		"from before 0.24.0":      {func(r *Record) { r.Owner = ID{} }, false},
		"the land command it ran": {func(r *Record) { r.Land = true }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			folder := t.TempDir()
			r, _ := survivor(t, folder, `echo $$ >> pids; `+forever)
			r.Owner = owner
			tc.change(r)
			r.save()
			Abandoned(folder, owner)
			if there := aliveID(lines(r.Dir + "/pids")[0]); there == tc.ends {
				t.Fatalf("alive: %v", there)
			}
			if left := records(t, folder); (len(left) == 0) != tc.ends {
				t.Fatalf("records: %+v", left)
			}
		})
	}
}

// Where there is no /proc the same facts come from ps.
func TestListFromPS(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	find := func(all []process) (p process) {
		for _, x := range all {
			if x.PID == cmd.Process.Pid {
				p = x
			}
		}
		return p
	}
	one, every := find(fromPS("-p", strconv.Itoa(cmd.Process.Pid))), find(fromPS("-ax"))
	if one.PID == 0 || one != every || one.parent != os.Getpid() || one.group != one.PID || len(one.Start) < 15 {
		t.Fatalf("%+v, %+v", one, every)
	}
	if p := find(list()); p.parent != one.parent || p.group != one.group || p.ID != Identify(p.PID) {
		t.Fatalf("%+v, ps says %+v", p, one)
	}
	cmd.Process.Kill()
	eventually(t, "an ended process is not listed", func() bool { return find(fromPS("-ax")).PID == 0 && find(list()).PID == 0 })
}
