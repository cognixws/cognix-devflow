package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func TestCloseGeneratorEnvironment(t *testing.T) {
	t.Setenv("PICODE_EXT_TOKEN", "host-fixture")
	t.Setenv("PICODE_EXT_PROXY_SECRET", "proxy-fixture")
	t.Setenv("FLOW_TEST_AS_CLI", "1")
	dir := repo(t)
	git(t, dir, "switch", "-qc", "feat/generator")
	probe := filepath.Join(t.TempDir(), "generator-env")
	section, err := json.Marshal(map[string]any{
		"flow": 1,
		"generated": []map[string]any{{
			"files": []string{"generated.txt"},
			"run":   fmt.Sprintf(`printf '%%s:%%s' "${PICODE_EXT_TOKEN-unset}" "${PICODE_EXT_PROXY_SECRET-unset}" > %q`, probe),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":` + string(section) + `}}`})
	git(t, dir, "add", ".picode.json")
	git(t, dir, "commit", "-qm", "add generator")

	// Exercise the generator with credentials in the same process as well
	// as through serve's actual close subprocess.
	for _, close := range []func() (int, string){
		func() (int, string) { return flow(t, dir, "close", "--json") },
		func() (int, string) {
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			run := Run{Kind: "close", WorkDir: dir}
			(&server{exe: exe}).runCommand(&run, startReq{})
			return run.ExitCode, string(run.Result) + run.Stderr
		},
	} {
		code, out := close()
		if code != 0 {
			t.Fatalf("close exited %d: %s", code, out)
		}
		value, err := os.ReadFile(probe)
		if err != nil || string(value) != "unset:unset" {
			t.Fatalf("generator did not run with both credentials unset (read error: %v)", err)
		}
		if err := os.Remove(probe); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLandRefusesBranchCommandWithoutTrustedTarget(t *testing.T) {
	for label, response := range map[string]string{
		"missing project": `{"found":false}`,
		"missing section": `{"found":true,"trusted":true,"section":null}`,
	} {
		t.Run(label, func(t *testing.T) {
			dir := repo(t)
			git(t, dir, "switch", "-qc", "feat/bootstrap")
			write(t, dir, map[string]string{".picode.json": `{"extensions":{"devflow":{"flow":1,"landCommand":"echo {branch} > command-ran"}}}`})
			git(t, dir, "add", ".picode.json")
			git(t, dir, "commit", "-qm", "add branch command")
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, response)
			}))
			defer host.Close()
			t.Setenv("PICODE_URL", host.URL)
			t.Setenv("PICODE_EXT_TOKEN", "host-fixture")

			var out bytes.Buffer
			err := cmdLandIn(dir, "w1", "a1", "test", []string{"--json"}, &out)
			if err != (exitError{1}) || !strings.Contains(out.String(), "landCommand requires a trusted target contract") {
				t.Fatalf("land error=%v, result=%s", err, out.String())
			}
			if _, err := os.Stat(filepath.Join(dir, "command-ran")); !os.IsNotExist(err) {
				t.Fatalf("unexpected command marker: %v", err)
			}
		})
	}
}

func TestPageSubprocessEnvironment(t *testing.T) {
	t.Setenv("PICODE_EXT_TOKEN", "host-fixture")
	t.Setenv("PICODE_EXT_PROXY_SECRET", "proxy-fixture")
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"found":false}`)
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	ws := pageWorkspace{Workspace: hostapi.Workspace{ID: "w1", Path: dir}, host: hostapi.FromEnv()}
	guard := "#!/bin/sh\n" + `test "${PICODE_EXT_TOKEN+x}${PICODE_EXT_PROXY_SECRET+x}" = "" || exit 42` + "\n"
	gitProbe := guard + "test \"$3\" = -c && test \"$4\" = core.fsmonitor=false || exit 43\n" +
		"printf '%s\\n' \"$2\"\n"
	hooksProbe := guard + "printf '{}\\n'\n"
	for name, script := range map[string]string{"git": gitProbe, "flow": hooksProbe} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := readGate(ws); got.State != "no-contract" {
		t.Fatalf("readGate: %+v", got)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/hooks", strings.NewReader(`{"on":true}`))
	(&server{exe: filepath.Join(dir, "flow")}).pageHooks(rec, req, ws)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "{}" {
		t.Fatalf("pageHooks: %d %s", rec.Code, rec.Body.String())
	}
}
