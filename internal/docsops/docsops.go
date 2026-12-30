// Package docsops writes the flow's records: a new decision record with the
// next free number. It writes files only; committing them stays with whoever
// made the change.
package docsops

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/gitx"
)

var adrNum = regexp.MustCompile(`^(\d{4})-`)
var adrName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,59}$`)

// NewDecision seeds decisions/NNNN-<name>.md with the next number free in
// this checkout, every worktree of the repository, the main branch and every
// local branch (one that waits to land may have no worktree), and appends its row to the index when the folder has a README.md.
func NewDecision(r *gitx.Repo, c *contract.Contract, name, title string) (string, error) {
	if !adrName.MatchString(name) {
		return "", fmt.Errorf("name %q: use lower-case letters, digits and dashes", name)
	}
	dir := strings.TrimSuffix(c.Docs.Decisions, "/")
	used := map[int]bool{}
	scan := func(root string) {
		ents, _ := os.ReadDir(filepath.Join(root, dir))
		for _, e := range ents {
			if m := adrNum.FindStringSubmatch(e.Name()); m != nil {
				n, _ := strconv.Atoi(m[1])
				used[n] = true
			}
		}
	}
	scan(r.Root)
	if out, err := r.Git("worktree", "list", "--porcelain"); err == nil {
		for _, l := range strings.Split(out, "\n") {
			if p, ok := strings.CutPrefix(l, "worktree "); ok {
				scan(p)
			}
		}
	}
	refs := []string{c.Main}
	if out, err := r.Git("for-each-ref", "--format=%(refname)", "refs/heads"); err == nil {
		refs = append(refs, strings.Fields(out)...)
	}
	for _, ref := range refs {
		out, err := r.Git("ls-tree", "--name-only", ref, dir+"/")
		if err != nil {
			continue
		}
		for _, f := range strings.Split(out, "\n") {
			if m := adrNum.FindStringSubmatch(filepath.Base(f)); m != nil {
				n, _ := strconv.Atoi(m[1])
				used[n] = true
			}
		}
	}
	next := 1
	nums := make([]int, 0, len(used))
	for n := range used {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	if len(nums) > 0 {
		next = nums[len(nums)-1] + 1
	}
	num := fmt.Sprintf("%04d", next)
	file := num + "-" + name + ".md"
	rel := dir + "/" + file
	if title = oneLine(title); title == "" {
		title = strings.ReplaceAll(name, "-", " ")
	}
	body := template(r.Root, dir)
	body = strings.ReplaceAll(body, "ADR-NNNN", "ADR-"+num)
	body = strings.Replace(body, "ADR-"+num+": Title", "ADR-"+num+": "+title, 1)
	body = strings.ReplaceAll(body, "YYYY-MM-DD", time.Now().Format("2006-01-02"))
	if err := os.MkdirAll(filepath.Join(r.Root, dir), 0o755); err != nil {
		return "", err
	}
	full := filepath.Join(r.Root, rel)
	if _, err := os.Stat(full); err == nil {
		return "", fmt.Errorf("%s already exists", rel)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		return "", err
	}
	idx := filepath.Join(r.Root, dir, "README.md")
	if b, err := os.ReadFile(idx); err == nil {
		row := fmt.Sprintf("| [%s](%s) | %s | proposed |\n", num, file, title)
		s := strings.TrimRight(string(b), "\n") + "\n" + row
		if err := os.WriteFile(idx, []byte(s), 0o644); err != nil {
			return "", err
		}
	}
	return rel, nil
}

const defaultTemplate = `# ADR-NNNN: Title

- **Status**: proposed
- **Date**: YYYY-MM-DD
- **Boundary**: protocol | persistence | security model | process — which one, and what crosses it

## Context

What forces are in play? What problem demands a decision? Facts, options,
constraints — not opinions.

## Decision

What we will do, stated in the present tense, one paragraph, no hedging.

## Consequences

What becomes easier, what becomes harder, what we accept as cost.

## Alternatives considered

Each alternative and the specific reason it lost.
`

// template uses the project's own template.md (the part below its first
// "---" rule when it has one), else the built-in one.
func template(root, dir string) string {
	b, err := os.ReadFile(filepath.Join(root, dir, "template.md"))
	if err != nil {
		return defaultTemplate
	}
	s := string(b)
	if i := strings.Index(s, "\n---\n"); i >= 0 {
		s = strings.TrimLeft(s[i+5:], "\n")
	}
	return s
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
