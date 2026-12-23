package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cognixws/cognix-devflow/internal/group"
)

func spec(t *testing.T, cmd string) Spec {
	dir := t.TempDir()
	return Spec{Name: "t", Command: cmd, Dir: dir, LogPath: filepath.Join(dir, "log", "t.log"), Timeout: 10 * time.Second}
}

func TestPassAndFail(t *testing.T) {
	if r := Run(context.Background(), spec(t, "true")); !r.OK || r.Retried {
		t.Fatalf("pass: %+v", r)
	}
	r := Run(context.Background(), spec(t, "echo boom; false"))
	if r.OK || !r.Retried || !strings.Contains(r.Tail, "boom") {
		t.Fatalf("fail: %+v", r)
	}
}

func TestFlakyPassesOnRetryAndIsNamed(t *testing.T) {
	s := spec(t, `if [ -f once ]; then cat > r.xml <<'X'
<testsuite><testcase classname="cart" name="ok"/></testsuite>
X
exit 0; fi; touch once; cat > r.xml <<'X'
<testsuites><testsuite><testcase classname="cart" name="half"><failure/></testcase></testsuite></testsuites>
X
exit 1`)
	s.JUnit = "r.xml"
	r := Run(context.Background(), s)
	if !r.OK || !r.Retried || len(r.Flaky) != 1 || r.Flaky[0] != "cart.half" {
		t.Fatalf("%+v", r)
	}
}

func TestQuarantineOnlyFailurePasses(t *testing.T) {
	s := spec(t, `cat > r.xml <<'X'
<testsuite><testcase classname="a" name="b"><error/></testcase></testsuite>
X
exit 1`)
	s.JUnit = "r.xml"
	s.Quarantine = map[string]bool{"a.b": true}
	r := Run(context.Background(), s)
	if !r.OK || len(r.Quarantined) != 1 || len(r.Failed) != 0 {
		t.Fatalf("%+v", r)
	}
	s.Quarantine = map[string]bool{"x.y": true}
	if r := Run(context.Background(), s); r.OK || len(r.Failed) != 1 {
		t.Fatalf("not quarantined must fail: %+v", r)
	}
}

func TestTimeoutKillsTheGroup(t *testing.T) {
	s := spec(t, "sleep 30 & sleep 30")
	s.Timeout = 300 * time.Millisecond
	s.NoRetry = true
	start := time.Now()
	r := Run(context.Background(), s)
	if r.OK || !r.TimedOut || time.Since(start) > 5*time.Second {
		t.Fatalf("%+v after %s", r, time.Since(start))
	}
}

func TestParseQuarantine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "q.txt")
	os.WriteFile(p, []byte("# header\n\npkg.TestA since 2026-11-05 races\npkg.TestB\n"), 0o644)
	q := ParseQuarantine(p)
	if !q["pkg.TestA"] || !q["pkg.TestB"] || len(q) != 2 {
		t.Fatalf("%v", q)
	}
}

// A stopped check is asked to end, because it may hold commands in process
// groups of its own, and it is neither retried nor a pass.
func TestRunStopsWithItsContext(t *testing.T) {
	grace := group.Grace
	group.Grace = 300 * time.Millisecond
	defer func() { group.Grace = grace }()
	report := `echo '<testsuite><testcase classname="a" name="Known"><failure/></testcase></testsuite>' > r.xml; `
	for _, tc := range []struct{ name, command string }{
		{"it ignores the stop", `trap '' TERM; echo x > started; while [ -d "$PWD" ]; do sleep 0.05; done`},
		{"it answers the stop with success", `trap 'exit 0' TERM; echo x > started; while [ -d "$PWD" ]; do sleep 0.05; done`},
		// A report that names only known failures so far is not a pass.
		{"its report has only quarantined failures", report + `echo x > started; while [ -d "$PWD" ]; do sleep 0.05; done`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := spec(t, tc.command)
			s.JUnit, s.Quarantine = "r.xml", map[string]bool{"a.Known": true}
			go func() {
				defer cancel()
				for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(filepath.Join(s.Dir, "started")); err == nil {
						return
					}
				}
			}()
			if res := Run(ctx, s); res.OK || res.Retried || res.TimedOut || len(res.Quarantined) != 0 || !strings.Contains(res.Tail, "stopped with its run") {
				t.Fatalf("%+v", res)
			}
		})
	}
	// Without a stop, the same report still passes.
	s := spec(t, report+"exit 1")
	s.JUnit, s.Quarantine = "r.xml", map[string]bool{"a.Known": true}
	if res := Run(context.Background(), s); !res.OK || len(res.Quarantined) != 1 {
		t.Fatalf("%+v", res)
	}
}

// A check that did not start says why, in the log its result shows.
func TestACheckWithoutARecordSaysSo(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	s := spec(t, "touch ran")
	r := Run(group.With(context.Background(), group.Life{Records: file + "/running"}), s)
	if _, err := os.Stat(filepath.Join(s.Dir, "ran")); err == nil || r.OK || !strings.Contains(r.Tail, group.ErrNoRecord.Error()) {
		t.Fatalf("%+v", r)
	}
}

// A check that somebody else killed did not fail on its own, and says so.
func TestAKilledCheckSaysSo(t *testing.T) {
	for command, want := range map[string]string{
		"kill -9 $$":                  "t was killed (signal 9, killed)",
		"sh -c 'kill -9 $$'; exit $?": "t was killed (signal 9, killed)",
		"kill -TERM $$":               "t was killed (signal 15, terminated)",
		"exit 1":                      "",
		"exit 130":                    "",
		"exit 255":                    "",
	} {
		s := spec(t, command)
		s.NoRetry = true
		r := Run(context.Background(), s)
		if r.OK || want != "" && !strings.Contains(r.Tail, want) || want == "" && strings.Contains(r.Tail, "killed") {
			t.Errorf("%s: %+v", command, r)
		}
	}
}
