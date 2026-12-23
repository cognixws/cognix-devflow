package group

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

type process struct {
	ID
	parent, group int
}

// list is every process that has not ended, or nil when it cannot be read.
func list() []process {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		return fromPS("-ax")
	}
	return fromProc()
}

// Identify names a running process.
func Identify(pid int) ID {
	if p, _, ok := readStat(strconv.Itoa(pid)); ok {
		return p.ID
	}
	for _, p := range fromPS("-p", strconv.Itoa(pid)) {
		if p.PID == pid {
			return p.ID
		}
	}
	return ID{PID: pid}
}

func fromProc() []process {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil
	}
	var out []process
	for _, name := range names {
		if p, ended, ok := readStat(name); ok && !ended {
			out = append(out, p)
		}
	}
	return out
}

// bootID names this boot, or is empty where start times are dates.
func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

func readStat(name string) (p process, ended, ok bool) {
	pid, err := strconv.Atoi(name)
	if err != nil {
		return p, false, false
	}
	b, err := os.ReadFile("/proc/" + name + "/stat")
	if err != nil {
		return p, false, false
	}
	// The command's name is in parentheses and can hold anything.
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 20 {
		return p, false, false
	}
	p.PID, p.Start = pid, f[19]
	p.parent, _ = strconv.Atoi(f[1])
	p.group, _ = strconv.Atoi(f[2])
	return p, f[0] == "Z" || f[0] == "X", true
}

// fromPS is the same list where there is no /proc.
func fromPS(which ...string) []process {
	cmd := exec.Command("ps", append(which, "-o", "pid=,ppid=,pgid=,stat=,lstart=")...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "TZ=UTC"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	b, err := cmd.Output()
	if err != nil {
		return nil
	}
	var out []process
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || strings.HasPrefix(f[3], "Z") {
			continue
		}
		var p process
		p.PID, _ = strconv.Atoi(f[0])
		p.parent, _ = strconv.Atoi(f[1])
		p.group, _ = strconv.Atoi(f[2])
		p.Start = strings.Join(f[4:], " ")
		out = append(out, p)
	}
	return out
}
