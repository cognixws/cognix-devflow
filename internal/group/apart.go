package group

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Slice is where a run's commands go, beside the app and not inside it. The
// name has an underscore because a dash is a level of systemd's tree.
var Slice = "picode_gates.slice"

const (
	apartWait = 2 * time.Second // then the command runs where it is
	manager   = "org.freedesktop.systemd1"
)

var weighed bool // the slice has its priority; under mu

// apart moves a command that has not started yet out of the service this
// process runs in, to a group of its own with low CPU priority. The app is that
// service. A command inside it competes with the app for the processor and,
// when the kernel kills one for memory, systemd can stop the whole service. The
// new group has no limit of any kind.
//
// Only a systemd user manager can do this. Where there is none, or it refuses,
// the command runs where it is.
func apart(ctx context.Context, pid int) bool {
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		runtime = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	if _, err := os.Stat(runtime + "/bus"); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, apartWait)
	defer cancel()
	call := func(method string, args ...string) bool {
		cmd := exec.CommandContext(ctx, "busctl", append([]string{"--user", "--quiet", "call", manager, "/org/freedesktop/systemd1", manager + ".Manager", method}, args...)...)
		cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+runtime)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // it ends by itself
		return cmd.Run() == nil
	}
	if !weighed {
		// 20 is what agents and lands have; the app has 100. A reboot clears it.
		weighed = call("SetUnitProperties", "sba(sv)", Slice, "true", "1", "CPUWeight", "t", "20")
	}
	unit := "picode-gate-" + strconv.Itoa(pid) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ".scope"
	if !call("StartTransientUnit", "ssa(sv)a(sa(sv))", unit, "fail", "3",
		"PIDs", "au", "1", strconv.Itoa(pid), "Slice", "s", Slice, "CollectMode", "s", "inactive-or-failed", "0") {
		return false
	}
	// The answer comes before the move. What the command starts stays where the
	// command was, so it has to wait for it.
	for ; ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
		if err != nil {
			return false
		}
		if strings.Contains(string(b), "/"+unit) {
			return true
		}
	}
	return false
}
