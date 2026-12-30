package docsops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/gitx"
)

func c(t *testing.T) *contract.Contract {
	ct, err := contract.Parse([]byte(`{"flow":1}`))
	if err != nil {
		t.Fatal(err)
	}
	return ct
}

func TestNewDecisionNumbersAcrossWorktrees(t *testing.T) {
	root := t.TempDir()
	run := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(childenv.Project(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, b)
		}
	}
	run(root, "init", "-q", "-b", "main")
	os.MkdirAll(filepath.Join(root, "docs/decisions"), 0o755)
	os.WriteFile(filepath.Join(root, "docs/decisions/0001-a.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "docs/decisions/README.md"), []byte("| # |\n"), 0o644)
	run(root, "add", "-A")
	run(root, "commit", "-qm", "a")
	wt := filepath.Join(t.TempDir(), "wt")
	run(root, "worktree", "add", "-q", "-b", "feat/b", wt)
	os.WriteFile(filepath.Join(wt, "docs/decisions/0002-b.md"), []byte("x"), 0o644) // in flight elsewhere
	r, err := gitx.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := NewDecision(r, c(t), "cache-policy", "Cache policy")
	if err != nil || rel != "docs/decisions/0003-cache-policy.md" {
		t.Fatal(rel, err)
	}
	b, _ := os.ReadFile(filepath.Join(root, rel))
	if !strings.HasPrefix(string(b), "# ADR-0003: Cache policy") || !strings.Contains(string(b), "**Boundary**") {
		t.Fatalf("%s", b)
	}
	idx, _ := os.ReadFile(filepath.Join(root, "docs/decisions/README.md"))
	if !strings.Contains(string(idx), "| [0003](0003-cache-policy.md) | Cache policy | proposed |") {
		t.Fatalf("%s", idx)
	}

	// A branch that waits to land has its number, and may have no worktree any more.
	run(root, "switch", "-qc", "feat/waits")
	os.WriteFile(filepath.Join(root, "docs/decisions/0007-c.md"), []byte("x"), 0o644)
	run(root, "add", "docs/decisions/0007-c.md")
	run(root, "commit", "-qm", "c")
	run(root, "switch", "-q", "-")
	if rel, err := NewDecision(r, c(t), "next-one", ""); err != nil || rel != "docs/decisions/0008-next-one.md" {
		t.Fatal(rel, err)
	}
}
