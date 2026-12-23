package group

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// placed runs a command that says where it and a child of it run.
func placed(t *testing.T, ctx context.Context) (own, child string, err error) {
	t.Helper()
	out := t.TempDir()
	err = Run(ctx, exec.Command("/bin/sh", "-c", `cat /proc/$$/cgroup > "$0/own"; sh -c 'cat /proc/$$/cgroup; :' > "$0/child"`, out))
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(out, name))
		return strings.TrimSpace(string(b))
	}
	return read("own"), read("child"), err
}

func here(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skip("no cgroups here")
	}
	return strings.TrimSpace(string(b))
}

func needManager(t *testing.T) {
	t.Helper()
	if exec.Command("systemctl", "--user", "show", "-p", "Version").Run() != nil || exec.Command("busctl", "--version").Run() != nil {
		t.Skip("no systemd user manager here")
	}
}

// A run's command leaves the app's service. One from a terminal stays with
// whoever started it, whose limits it is under.
func TestACommandRunsApart(t *testing.T) {
	mine := here(t)
	needManager(t)
	own, child, err := placed(t, With(context.Background(), Life{Records: t.TempDir()}))
	if err != nil || own == mine || !strings.Contains(own, "/"+Slice+"/picode-gate-") || child != own {
		t.Errorf("%v\nmine  %s\nown   %s\nchild %s", err, mine, own, child)
	}
	weight, _ := exec.Command("systemctl", "--user", "show", Slice, "-p", "CPUWeight,MemoryMax,MemoryHigh,MemorySwapMax").Output()
	for _, want := range []string{"CPUWeight=20", "MemoryMax=infinity", "MemoryHigh=infinity", "MemorySwapMax=infinity"} {
		if !strings.Contains(string(weight), want+"\n") {
			t.Errorf("no %s in\n%s", want, weight)
		}
	}
	if own, _, err := placed(t, context.Background()); err != nil || own != mine {
		t.Errorf("from a terminal: %v %s", err, own)
	}
}

// Where the move is not possible the command runs all the same, and a manager
// that hangs neither fails it nor outlives a stop.
func TestACommandRunsWhereItIs(t *testing.T) {
	mine := here(t)
	for name, busctl := range map[string]string{"no bus": "exit 0", "no busctl": "exit 127", "refused": "exit 1", "accepted, not moved": "exit 0", "hangs": "exec sleep 30"} {
		t.Run(name, func(t *testing.T) {
			runtime, bin := t.TempDir(), t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", runtime)
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			if name != "no bus" {
				os.WriteFile(runtime+"/bus", nil, 0o600)
			}
			os.WriteFile(bin+"/busctl", []byte("#!/bin/sh\n"+busctl+"\n"), 0o700)
			ctx := With(context.Background(), Life{Records: t.TempDir()})
			start := time.Now()
			if own, _, err := placed(t, ctx); err != nil || own != mine || time.Since(start) > 2*apartWait {
				t.Fatalf("%v %s after %s", err, own, time.Since(start))
			}
			if name != "hangs" {
				return
			}
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(100*time.Millisecond, cancel)
			start = time.Now()
			ran := filepath.Join(t.TempDir(), "ran")
			if err := Run(ctx, exec.Command("touch", ran)); !errors.Is(err, context.Canceled) || time.Since(start) > apartWait/2 {
				t.Fatalf("%v after %s", err, time.Since(start))
			}
			if _, err := os.Stat(ran); err == nil {
				t.Fatal("it ran after the stop")
			}
		})
	}
}

// The app is a service that systemd stops when the kernel kills one of its
// processes for memory. A command killed that way must not take it along. The
// row without the move shows that the test can tell.
func TestAKilledCommandLeavesTheServiceUp(t *testing.T) {
	here(t)
	needManager(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, apart := range map[string]bool{"apart": true, "inside": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := t.TempDir()
			unit := "devflow-test-" + name + "-" + filepath.Base(filepath.Dir(out)) + ".service"
			// Not --collect: a service that failed keeps its reason until the end.
			start := exec.Command("systemd-run", "--user", "--quiet", "--unit="+unit, "-p", "OOMPolicy=stop", "-p", "KillMode=process",
				"-E", "GROUP_TEST_SERVICE="+out, "-E", "GROUP_TEST_APART="+map[bool]string{true: "1"}[apart], exe)
			if b, err := start.CombinedOutput(); err != nil {
				t.Skipf("no service here: %v %s", err, b)
			}
			t.Cleanup(func() {
				exec.Command("systemctl", "--user", "stop", unit).Run()
				exec.Command("systemctl", "--user", "reset-failed", unit).Run()
			})
			up := func() bool { return exec.Command("systemctl", "--user", "is-active", "--quiet", unit).Run() == nil }
			if !apart {
				// systemd may end the service before it can say that its command
				// was killed, so the reason systemd gives is the proof.
				eventually(t, "systemd stops the service because its command was killed for memory", func() bool {
					why, _ := exec.Command("systemctl", "--user", "show", "-p", "Result", "--value", unit).Output()
					return strings.TrimSpace(string(why)) == "oom-kill" && !up()
				})
				return
			}
			eventually(t, "the command is killed", func() bool { return len(lines(out+"/killed")) > 0 })
			time.Sleep(time.Second)
			if !up() {
				t.Fatal("the service stopped with the command")
			}
		})
	}
}

// service is the app of that test: it runs one command, which gives its own
// group little memory and asks for more, and then waits to be stopped.
func service(out string) {
	ctx := context.Background()
	if os.Getenv("GROUP_TEST_APART") != "" {
		ctx = With(ctx, Life{Records: out + "/records"})
	}
	err := Run(ctx, exec.Command("/bin/sh", "-c", `cg=/sys/fs/cgroup$(sed 's/^0:://' /proc/self/cgroup)
echo 0 > $cg/memory.swap.max; echo 40M > $cg/memory.max; x=$(head -c 200M /dev/zero | tr "\0" x)`))
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL {
		os.WriteFile(out+"/killed", []byte("x"), 0o600)
	}
	time.Sleep(20 * time.Second)
}
