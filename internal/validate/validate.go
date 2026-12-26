// Package validate holds the process checks that need no stack: whitespace
// and conflict markers, the project's rules, the handoff note, debts
// deleted instead of paid, direct changelog edits, decision records and
// generated files. Each finding says what to do instead.
package validate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/glob"
	"github.com/cognixws/cognix-devflow/internal/group"
)

// Level of a finding.
const (
	Fail = "fail" // close refuses
	Owed = "owed" // still to write before landing
	Warn = "warn" // shown, never refuses
)

// Finding is one result.
type Finding struct {
	Level   string `json:"level"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

// Input is what the validators look at: the branch's change, base..head.
type Input struct {
	Repo     *gitx.Repo
	Contract *contract.Contract
	Base     string // merge base with main
	Head     string
	Branch   string
	Date     string // YYYY-MM-DD for the expected note name

	Generating string // see mark
}

// Run runs every validator; generated runs only when withGenerated.
func Run(ctx context.Context, in Input, withGenerated bool) ([]Finding, error) {
	changed, err := in.Repo.Changed(in.Base, in.Head)
	if err != nil {
		return nil, err
	}
	written, err := writtenPaths(in.Repo, in.Base, in.Head)
	if err != nil {
		return nil, err
	}
	var out []Finding
	out = append(out, diffCheck(in)...)
	out = append(out, rules(in.Contract, changed, written)...)
	c := in.Contract
	if c.HasModule("handoff") {
		out = append(out, note(in, changed)...)
		d, err := debts(in)
		if err != nil {
			return nil, err
		}
		out = append(out, d...)
	}
	if c.HasModule("changelog") {
		out = append(out, changelog(c, changed)...)
	}
	if c.HasModule("ui-review") {
		out = append(out, uiReview(in, changed)...)
	}
	if c.HasModule("decisions") {
		out = append(out, decisions(in, written)...)
	}
	if c.Failure != nil {
		out = append(out, failureReview(in, changed, written)...)
	}
	if withGenerated {
		out = append(out, generated(ctx, in)...)
	}
	return out, nil
}

// Slug is the branch name as it appears in file names.
func Slug(branch string) string { return strings.ReplaceAll(branch, "/", "-") }

// IsNote says whether p, a file this branch changed, is its handoff note in
// dir: <date>-<slug>.md, or, for a branch with a kind prefix (feat/x,
// fix/x), <date>-x.md as projects that drop the prefix name it.
func IsNote(p, dir, branch string) bool {
	if path.Dir(p) != dir {
		return false
	}
	if strings.HasSuffix(p, "-"+Slug(branch)+".md") {
		return true
	}
	if _, rest, ok := strings.Cut(branch, "/"); ok && rest != "" {
		return strings.HasSuffix(p, "-"+Slug(rest)+".md")
	}
	return false
}

func writtenPaths(r *gitx.Repo, base, head string) ([]string, error) {
	out, err := r.Git("diff", "--name-only", "--no-renames", "--diff-filter=ACMRT", base, head)
	if err != nil {
		return nil, err
	}
	var ps []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			ps = append(ps, l)
		}
	}
	return ps, nil
}

func diffCheck(in Input) []Finding {
	out, ok := in.Repo.DiffCheck(in.Base, in.Head)
	if ok {
		return nil
	}
	first := strings.SplitN(out, "\n", 6)
	if len(first) > 5 {
		first = first[:5]
	}
	return []Finding{{Level: Fail, Code: "diff-check", Message: "whitespace errors or conflict markers:\n" + strings.Join(first, "\n"), Fix: "fix those lines and commit"}}
}

func rules(c *contract.Contract, changed, written []string) []Finding {
	var out []Finding
	for _, r := range c.Rules {
		if len(r.Need) > 0 {
			var trig string
			for _, p := range changed {
				if glob.Any(r.When, p) {
					trig = p
					break
				}
			}
			if trig == "" {
				continue
			}
			met := false
			for _, p := range changed {
				if glob.Any(r.Need, p) {
					met = true
					break
				}
			}
			if !met {
				out = append(out, Finding{Level: Owed, Code: "rule-need", Message: fmt.Sprintf("%s changed, so the change also needs %s (%s)", trig, strings.Join(r.Need, " or "), r.Why), Fix: "update " + strings.Join(r.Need, " or ")})
			}
			continue
		}
		for _, p := range written {
			if glob.Any(r.Refuse, p) && !glob.Any(r.Unless, p) {
				out = append(out, Finding{Level: Fail, Code: "rule-refuse", Message: fmt.Sprintf("%s may not be committed: %s", p, r.Why), Fix: "remove it from the branch's history"})
			}
		}
	}
	return out
}

func note(in Input, changed []string) []Finding {
	c := in.Contract
	if in.Branch == "" || len(changed) == 0 {
		return nil // nothing to record yet
	}
	slug := Slug(in.Branch)
	dir := strings.TrimSuffix(c.Docs.Notes, "/")
	var found string
	for _, p := range changed {
		if IsNote(p, dir, in.Branch) {
			found = p
		}
	}
	if found == "" {
		return []Finding{{Level: Owed, Code: "note", Message: fmt.Sprintf("no handoff note: %s/%s-%s.md (%d lines at most)", dir, in.Date, slug, c.NoteMaxLines), Fix: "write it from this summary; in a subagent if your CLI has them"}}
	}
	b, err := in.Repo.Show(in.Head, found)
	if err != nil {
		return nil
	}
	n := len(strings.Split(strings.TrimRight(string(b), "\n"), "\n"))
	if n > c.NoteMaxLines {
		return []Finding{{Level: Fail, Code: "note-length", Message: fmt.Sprintf("%s has %d lines; the limit is %d", found, n, c.NoteMaxLines), Fix: "move durable items to " + c.Docs.Topics + "/<topic>.md"}}
	}
	return nil
}

var openItem = regexp.MustCompile(`^\s*- \[ \] (.+)$`)
var anyItem = regexp.MustCompile(`^\s*- \[[ xX]\] (.+)$`)

func debts(in Input) ([]Finding, error) {
	topics := strings.TrimSuffix(in.Contract.Docs.Topics, "/")
	added, removed, err := in.Repo.DiffLines(in.Base, in.Head, topics)
	if err != nil {
		return nil, err
	}
	var out []Finding
	files := make([]string, 0, len(removed))
	for f := range removed {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		var kept []string
		for _, l := range added[f] {
			if m := anyItem.FindStringSubmatch(l); m != nil {
				kept = append(kept, strings.TrimSpace(m[1]))
			}
		}
		for _, l := range removed[f] {
			m := openItem.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			k := key(m[1])
			ok := false
			for _, a := range kept {
				if strings.HasPrefix(a, k) {
					ok = true
					break
				}
			}
			if !ok {
				out = append(out, Finding{Level: Fail, Code: "debt-deleted", Message: fmt.Sprintf("%s: an open item was deleted: %q", f, trim(m[1], 70)), Fix: "mark it paid (- [x]) instead of deleting it"})
			}
		}
	}
	return out, nil
}

// key is an item's first 40 characters: a kept item that starts with it
// matches, so a paid item that gained " — paid in …" still counts.
func key(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

func trim(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func changelog(c *contract.Contract, changed []string) []Finding {
	for _, p := range changed {
		if p == "CHANGELOG.md" {
			return []Finding{{Level: Fail, Code: "changelog-direct", Message: "CHANGELOG.md was edited directly", Fix: "write a fragment in " + c.Docs.Changelog + "/<branch>.md instead"}}
		}
	}
	return nil
}

var adrFile = regexp.MustCompile(`^(\d{4})-[a-z0-9-]+\.md$`)

func decisions(in Input, written []string) []Finding {
	dir := strings.TrimSuffix(in.Contract.Docs.Decisions, "/")
	var out []Finding
	for _, p := range written {
		if path.Dir(p) != dir || !adrFile.MatchString(path.Base(p)) {
			continue
		}
		if _, err := in.Repo.Show(in.Base, p); err == nil {
			continue // existing record amended, not new
		}
		b, err := in.Repo.Show(in.Head, p)
		if err != nil {
			continue
		}
		text := string(b)
		line := ""
		for _, l := range strings.Split(text, "\n") {
			if strings.Contains(l, "**Boundary**") {
				line = l
				break
			}
		}
		if line == "" || strings.Contains(line, "protocol | persistence | security model | process —") {
			out = append(out, Finding{Level: Fail, Code: "adr-boundary", Message: p + " has no Boundary line filled in", Fix: "name the boundary it crosses; no boundary means it is not a decision record"})
		}
		num := adrFile.FindStringSubmatch(path.Base(p))[1]
		if idx, err := in.Repo.Show(in.Head, dir+"/README.md"); err == nil && !strings.Contains(string(idx), path.Base(p)) {
			out = append(out, Finding{Level: Owed, Code: "adr-index", Message: p + " is not in " + dir + "/README.md", Fix: "add its row to the index"})
		}
		if ls, err := in.Repo.Git("ls-tree", "--name-only", in.Head, dir+"/"); err == nil {
			n := 0
			for _, f := range strings.Split(ls, "\n") {
				if strings.HasPrefix(path.Base(f), num+"-") {
					n++
				}
			}
			if n > 1 {
				out = append(out, Finding{Level: Fail, Code: "adr-number", Message: "two decision records use number " + num, Fix: "renumber yours to the next free number"})
			}
		}
	}
	return out
}

// Regenerate runs the contract's generators again after a stop cut one, which
// can leave the files it writes half made. Stopped before it starts, it leaves
// what file says: the files are not its own work.
func Regenerate(ctx context.Context, repo *gitx.Repo, c *contract.Contract, file string) {
	if ctx.Err() != nil {
		return
	}
	defer mark(ctx, repo, file)()
	for _, g := range c.Generated {
		_, _ = generate(ctx, repo.Root, g.Run)
	}
}

// mark keeps a file while the generators run. It stays when a stop cuts them,
// with what they left, or empty if nobody was there to say it.
func mark(ctx context.Context, repo *gitx.Repo, file string) (done func()) {
	if file == "" || os.WriteFile(file, nil, 0o600) != nil {
		return func() {}
	}
	return func() {
		if ctx.Err() == nil {
			_ = os.Remove(file)
		} else {
			_ = os.WriteFile(file, []byte(Uncommitted(repo)), 0o600)
		}
	}
}

// Uncommitted identifies the uncommitted files of a checkout and their content.
func Uncommitted(repo *gitx.Repo) string {
	paths, err := repo.Uncommitted()
	if err != nil {
		return "unknown: " + err.Error()
	}
	sum := sha256.New()
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Join(repo.Root, p))
		fmt.Fprintf(sum, "%q %d %v\n%s", p, len(b), err, b)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func generate(ctx context.Context, root, command string) (string, error) {
	var out bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = root
	cmd.Env = childenv.Project()
	cmd.Stdout, cmd.Stderr = &out, &out
	err := group.Run(ctx, cmd)
	if ctx.Err() != nil {
		return "", err // something may still be writing to out
	}
	return out.String(), err
}

// generated runs each generator and reports files it changed.
func generated(ctx context.Context, in Input) []Finding {
	var out []Finding
	if len(in.Contract.Generated) > 0 {
		defer mark(ctx, in.Repo, in.Generating)()
	}
	for _, g := range in.Contract.Generated {
		text, err := generate(ctx, in.Repo.Root, g.Run)
		if ctx.Err() != nil {
			return out
		}
		if err != nil {
			out = append(out, Finding{Level: Fail, Code: "generated-run", Message: fmt.Sprintf("%s failed: %s", g.Run, trim(strings.TrimSpace(text), 300))})
			continue
		}
		st, err := in.Repo.Git("status", "--porcelain=v1", "--untracked-files=all")
		if err != nil {
			continue
		}
		var stale []string
		for _, l := range strings.Split(st, "\n") {
			if len(l) > 3 && glob.Any(g.Files, strings.TrimSpace(l[3:])) {
				stale = append(stale, strings.TrimSpace(l[3:]))
			}
		}
		if len(stale) > 0 {
			out = append(out, Finding{Level: Fail, Code: "generated-stale", Message: fmt.Sprintf("%s changed %s", g.Run, strings.Join(stale, ", ")), Fix: "commit the regenerated files"})
		}
	}
	return out
}

// DefaultUI is what counts as a screen when the contract names no ui paths.
var DefaultUI = []string{"**/*.jsx", "**/*.tsx", "**/*.vue", "**/*.svelte", "**/*.css", "**/*.scss", "**/*.html"}

var verdictLine = regexp.MustCompile(`(?m)^\s*(uiux-review|visual-review):\s*(PASS|FAIL|SKIP)\b`)

// uiReview (module ui-review): a change to a screen owes the two verdicts
// of the ui-review skill in the handoff note — the review done before the
// edit and the screenshots read after — and a FAIL stops the close.
func uiReview(in Input, changed []string) []Finding {
	c := in.Contract
	ui := c.UI
	if len(ui) == 0 {
		ui = DefaultUI
	}
	var trig string
	for _, p := range changed {
		if glob.Any(ui, p) {
			trig = p
			break
		}
	}
	if trig == "" {
		return nil
	}
	dir := strings.TrimSuffix(c.Docs.Notes, "/")
	var body string
	for _, p := range changed {
		if IsNote(p, dir, in.Branch) {
			if b, err := in.Repo.Show(in.Head, p); err == nil {
				body = string(b)
			}
		}
	}
	got := map[string]string{}
	for _, m := range verdictLine.FindAllStringSubmatch(body, -1) {
		got[m[1]] = m[2]
	}
	var out []Finding
	for _, k := range []string{"uiux-review", "visual-review"} {
		switch got[k] {
		case "PASS":
		case "":
			out = append(out, Finding{Level: Owed, Code: "ui-review", Message: fmt.Sprintf("%s changed a screen, so the handoff note owes a %q line", trig, k+": PASS"),
				Fix: "follow the ui-review guide (flow guide ui-review), then write the verdict line"})
		default:
			out = append(out, Finding{Level: Fail, Code: "ui-review", Message: fmt.Sprintf("the note says %s: %s; a screen that failed its review does not land", k, got[k]),
				Fix: "fix what the review found and review again"})
		}
	}
	return out
}

// failureLine is one "failure-review: <layer> PASS (<test>)", "FAIL (…)"
// or "n/a — <reason>" line of the handoff note.
var failureLine = regexp.MustCompile(`(?m)^[ \t>*-]*failure-review:[ \t]*([a-z0-9][a-z0-9-]*)[ \t]+(PASS|FAIL|n/a)\b([^\n]*)$`)

// failureReview (the contract's failure section): every layer whose code
// the change touched owes a line in the handoff note. PASS must name the
// test and come with a changed test of that layer — the proof is a test
// that forces the failure, not the word of whoever wrote the line; n/a
// must say why; FAIL stops the close.
func failureReview(in Input, changed, written []string) []Finding {
	body := noteBody(in, changed)
	type verdict struct{ word, rest string }
	got := map[string]verdict{}
	for _, m := range failureLine.FindAllStringSubmatch(body, -1) {
		got[m[1]] = verdict{m[2], strings.TrimSpace(m[3])}
	}
	var out []Finding
	for _, l := range in.Contract.Failure.Layers {
		var trig, test string
		for _, p := range changed {
			if glob.Any(l.Paths, p) && !glob.Any(l.Tests, p) && trig == "" {
				trig = p
			}
		}
		if trig == "" {
			continue
		}
		for _, p := range written {
			if glob.Any(l.Tests, p) {
				test = p
				break
			}
		}
		line := "failure-review: " + l.Name
		v, ok := got[l.Name]
		switch {
		case !ok:
			out = append(out, Finding{Level: Owed, Code: "failure-review", Message: fmt.Sprintf("%s changed the %s layer, so the handoff note owes a %q line (boundary: %s)", trig, l.Name, line+" PASS (<test>)", l.Boundary),
				Fix: "follow the failure-review guide (flow guide failure-review): write a test that forces the failure, then the line; or \"" + line + " n/a — <why>\""})
		case v.word == "FAIL":
			out = append(out, Finding{Level: Fail, Code: "failure-review", Message: fmt.Sprintf("the note says %s FAIL; a layer whose failures escape its boundary does not land", line),
				Fix: "contain the failure at the layer's boundary, test it, and write PASS"})
		case v.word == "n/a":
			if strings.Trim(v.rest, " \t—–-:") == "" {
				out = append(out, Finding{Level: Owed, Code: "failure-review", Message: fmt.Sprintf("%q n/a needs its reason", line),
					Fix: "write \"" + line + " n/a — <why this change has no failure path>\""})
			}
		case !strings.HasPrefix(v.rest, "(") || strings.Trim(v.rest, "() \t") == "":
			out = append(out, Finding{Level: Owed, Code: "failure-review", Message: fmt.Sprintf("%q PASS must name the test that forces the failure", line),
				Fix: "write \"" + line + " PASS (<the test>)\""})
		case test == "":
			out = append(out, Finding{Level: Fail, Code: "failure-review", Message: fmt.Sprintf("the note says %s PASS, but no test of the %s layer changed (%s); a PASS needs the test that proves it", line, l.Name, strings.Join(l.Tests, ", ")),
				Fix: "add or change the test that forces the failure, or write n/a with the reason"})
		}
	}
	return out
}

// noteBody is the branch's handoff note at head, or "".
func noteBody(in Input, changed []string) string {
	dir := strings.TrimSuffix(in.Contract.Docs.Notes, "/")
	for _, p := range changed {
		if IsNote(p, dir, in.Branch) {
			if b, err := in.Repo.Show(in.Head, p); err == nil {
				return string(b)
			}
		}
	}
	return ""
}
