package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cognixws/cognix-devflow/internal/glob"
	"github.com/cognixws/cognix-devflow/internal/scope"
	"github.com/cognixws/cognix-devflow/internal/validate"
)

type statusOut struct {
	Root         string             `json:"root"`
	MainCheckout bool               `json:"mainCheckout"`
	Branch       string             `json:"branch"`
	Main         string             `json:"main"`
	Ahead        int                `json:"ahead"`
	Behind       int                `json:"behind"`
	Uncommitted  []string           `json:"uncommitted"`
	Selection    scope.Selection    `json:"selection"`
	Findings     []validate.Finding `json:"findings"`
	Next         string             `json:"next"`
}

func cmdStatus(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "machine output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openSession(true)
	if err != nil {
		return err
	}
	findings, err := s.findings(false)
	if err != nil {
		return err
	}
	out := statusOut{
		Root: s.repo.Root, MainCheckout: s.repo.IsMainCheckout(), Branch: s.branch, Main: s.c.Main,
		Ahead: s.ahead, Behind: s.behind, Uncommitted: nonNil(s.dirty), Selection: s.selected,
		Findings: sortedFindings(nonNilF(findings)),
	}
	out.Next = nextStep(s, findings)
	if *asJSON {
		return json.NewEncoder(w).Encode(out)
	}
	where := "worktree"
	if out.MainCheckout {
		where = "main checkout"
	}
	branch := out.Branch
	if branch == "" {
		branch = "(detached)"
	}
	fmt.Fprintf(w, "Dev flow · %s · %s · %d ahead, %d behind %s · %d uncommitted\n", branch, where, out.Ahead, out.Behind, out.Main, len(out.Uncommitted))
	fmt.Fprintf(w, "Checks this change needs: %s\n", describeSelection(out.Selection))
	printFindings(w, out.Findings)
	fmt.Fprintf(w, "Next: %s\n", out.Next)
	return nil
}

func nextStep(s *session, fs []validate.Finding) string {
	switch {
	case s.branch == "" || s.branch == s.c.Main:
		return fmt.Sprintf("start a branch in a worktree of its own (%s<name>); never commit on %s", s.c.BranchPrefix, s.c.Main)
	case len(s.dirty) > 0:
		return "commit your work in explicit paths (never git add -A); check runs the checks it needs"
	case s.ahead == 0:
		return "nothing to land yet: make the change and commit it"
	case countLevel(fs, validate.Fail) > 0:
		return "fix the failures above, commit, then close"
	default:
		return "close the change; then write what it lists as owed, commit, and land"
	}
}

func describeSelection(sel scope.Selection) string {
	if len(sel.Checks) == 0 {
		if len(sel.Reasons) > 0 {
			return "none (" + strings.Join(sel.Reasons, "; ") + ")"
		}
		return "none"
	}
	d := strings.Join(sel.Checks, ", ")
	if sel.Full {
		d = "the full gate (" + d + ") because " + strings.Join(sel.Reasons, "; ")
	}
	return d
}

func printFindings(w io.Writer, fs []validate.Finding) {
	for _, f := range fs {
		mark := map[string]string{validate.Fail: "✗", validate.Owed: "!", validate.Warn: "·"}[f.Level]
		fmt.Fprintf(w, "%s %s\n", mark, f.Message)
		if f.Fix != "" {
			fmt.Fprintf(w, "    → %s\n", f.Fix)
		}
	}
}

type checkResultOut struct {
	OK     bool       `json:"ok"`
	Checks []checkOut `json:"checks"`
	Plan   []string   `json:"plan"`
	Why    []string   `json:"why,omitempty"`
}

func cmdCheck(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	full := fs.Bool("full", false, "run the full gate")
	only := fs.String("only", "", "run one named check")
	fresh := fs.Bool("fresh", false, "never reuse an earlier pass")
	asJSON := fs.Bool("json", false, "machine output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openSession(true)
	if err != nil {
		return err
	}
	plan := s.selected.Checks
	why := s.selected.Reasons
	switch {
	case *only != "":
		plan, why = []string{*only}, nil
	case *full:
		plan, why = scope.Full(s.c), []string{"asked for the full gate"}
	}
	changed := append(append([]string{}, s.changed...), s.dirty...)
	ctx, release := commandLife("check")
	defer release()
	s.ctx = ctx
	res := s.runChecks(plan, !*fresh, changed)
	if ctx.Err() != nil {
		return errStopped
	}
	out := checkResultOut{OK: allOK(res), Checks: res, Plan: nonNil(plan), Why: why}
	if *asJSON {
		if err := json.NewEncoder(w).Encode(out); err != nil {
			return err
		}
	} else {
		if len(plan) == 0 {
			fmt.Fprintf(w, "No checks to run: %s\n", strings.Join(why, "; "))
		}
		printChecks(w, res)
	}
	if !out.OK {
		return exitError{1}
	}
	return nil
}

func allOK(rs []checkOut) bool {
	for _, r := range rs {
		if !r.OK {
			return false
		}
	}
	return true
}

func printChecks(w io.Writer, rs []checkOut) {
	for _, r := range rs {
		switch {
		case r.Skipped != "":
			fmt.Fprintf(w, "✗ %-12s %s\n", r.Name, r.Skipped)
		case r.Reused:
			fmt.Fprintf(w, "✓ %-12s reused: %s\n", r.Name, r.Tail)
		case r.OK:
			extra := ""
			if len(r.Flaky) > 0 {
				extra = "   (passed on the retry; flaky: " + strings.Join(r.Flaky, ", ") + ")"
			}
			if len(r.Quarantined) > 0 {
				extra += "   (quarantined failures: " + strings.Join(r.Quarantined, ", ") + ")"
			}
			fmt.Fprintf(w, "✓ %-12s %s%s\n", r.Name, r.Duration.Round(time.Second), extra)
		default:
			what := "failed"
			if r.TimedOut {
				what = "timed out"
			}
			if len(r.Failed) > 0 {
				what += ": " + strings.Join(r.Failed, ", ")
			}
			fmt.Fprintf(w, "✗ %-12s %s\n    log: %s\n", r.Name, what, r.LogPath)
			if r.Tail != "" {
				for _, l := range lastLines(r.Tail, 8) {
					fmt.Fprintf(w, "    | %s\n", l)
				}
			}
		}
	}
}

func lastLines(s string, n int) []string {
	ls := strings.Split(s, "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	return ls
}

// generates says whether path is one the contract's commands write.
func (s *session) generates(path string) bool {
	for _, g := range s.c.Generated {
		if glob.Any(g.Files, path) {
			return true
		}
	}
	return false
}

// Only the hosted parent can turn this exit into a completed close.
const reviewPending = 4

type closeOut struct {
	Review        *closeReview       `json:"review,omitempty"`
	OK            bool               `json:"ok"`
	Refused       string             `json:"refused,omitempty"`
	Branch        string             `json:"branch"`
	Base          string             `json:"base"`
	Head          string             `json:"head"`
	Ahead         int                `json:"ahead"`
	Behind        int                `json:"behind"`
	Commits       []string           `json:"commits"`
	ChangedFiles  []string           `json:"changedFiles"`
	Selection     scope.Selection    `json:"selection"`
	Checks        []checkOut         `json:"checks"`
	Waiting       []string           `json:"waiting,omitempty"` // checks not run: they wait for the review
	Findings      []validate.Finding `json:"findings"`
	TopicsTouched []string           `json:"topicsTouched"`
	Next          string             `json:"next"`
}

func cmdClose(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("close", flag.ContinueOnError)
	strict := fs.Bool("strict", false, "owed documents fail the close (used before landing)")
	asJSON := fs.Bool("json", false, "machine output")
	reviewed := fs.Bool("after-review", false, "only for Dev flow's background process: run the checks that waited for the review")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *reviewed && (!*asJSON || os.Getenv(serverPID) != strconv.Itoa(os.Getppid())) {
		// Alone it is half a close, and would read as a whole one. As text it
		// always would.
		return errors.New("--after-review is only for Dev flow's background process, once the review passed. Run flow close.")
	}
	ctx, release := commandLife("close")
	defer release()
	s, err := openSession(false)
	if err != nil {
		return err
	}
	mark := os.Getenv(generatingMark)
	if left, err := os.ReadFile(mark); err == nil {
		// A restart cut this close while the generated files were being written.
		// It can leave them half made, and only their own commands can finish
		// them. After any other cut, or once somebody changed them, they are not
		// this close's to write.
		same := len(left) == 0 || string(left) == validate.Uncommitted(s.repo)
		if same && len(s.dirty) > 0 && !slices.ContainsFunc(s.dirty, func(p string) bool { return !s.generates(p) }) {
			validate.Regenerate(ctx, s.repo, s.c, mark)
			if ctx.Err() != nil {
				return errStopped
			}
			if s, err = openSession(false); err != nil {
				return err
			}
		}
		_ = os.Remove(mark)
	}
	s.ctx = ctx
	out := closeOut{Branch: s.branch, Base: s.base, Head: s.head, Ahead: s.ahead, Behind: s.behind,
		Commits: []string{}, ChangedFiles: nonNil(s.changed), Selection: s.selected, Checks: []checkOut{}, Findings: []validate.Finding{}, TopicsTouched: []string{}}
	switch {
	case s.branch == "" || s.branch == s.c.Main:
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		out.Refused = fmt.Sprintf("on %s, switch to a branch in your registered folder %s", or(s.branch, "a detached HEAD"), dir)
	case len(s.dirty) > 0:
		out.Refused = fmt.Sprintf("%d uncommitted path(s): commit or discard them first", len(s.dirty))
	case s.ahead == 0:
		out.Refused = "this branch has no commit that " + s.c.Main + " lacks"
	}
	if out.Refused != "" {
		out.Next = out.Refused
		return finishClose(w, out, *asJSON, 1)
	}
	out.Commits, _ = s.repo.Log(s.base, s.head)
	first, rest := s.c.Phases(s.selected.Checks)
	if *reviewed {
		first, rest = rest, nil
	}
	out.Checks = s.runChecks(first, true, s.changed)
	if ctx.Err() != nil {
		return errStopped
	}
	if s.changedDuringChecks {
		out.Refused = "The checkout changed during checks. Verify your changes and close again."
		out.Next = out.Refused
		return finishClose(w, out, *asJSON, 1)
	}
	if *reviewed {
		// The rest of this close was settled before the review, on this commit.
		code := 1
		if out.OK = allOK(out.Checks); out.OK {
			code = 0
		}
		return finishClose(w, out, *asJSON, code)
	}
	findings, err := s.findings(true)
	if ctx.Err() != nil {
		return errStopped
	}
	if err != nil {
		return err
	}
	out.Waiting = rest
	out.Findings = sortedFindings(nonNilF(findings))
	topics := strings.TrimSuffix(s.c.Docs.Topics, "/") + "/"
	for _, p := range s.changed {
		if strings.HasPrefix(p, topics) {
			out.TopicsTouched = append(out.TopicsTouched, strings.TrimSuffix(strings.TrimPrefix(p, topics), ".md"))
		}
	}
	fails := countLevel(out.Findings, validate.Fail)
	owed := countLevel(out.Findings, validate.Owed)
	code := 0
	switch {
	case !allOK(out.Checks) || fails > 0:
		code = 1
		out.Next = "fix what failed, commit, and close again"
	case owed > 0 && *strict:
		code = 3
		out.Next = "write what is owed, commit, and close again"
	case owed > 0:
		out.Next = "write what is owed (below), commit, then land"
	default:
		out.Next = "ready to land"
	}
	if code == 0 && s.c.Review.Provider != "" {
		code = reviewPending
		out.Review = &closeReview{Provider: s.c.Review.Provider}
		out.Next = "Run Close in COGNIX[WS] to request review for this commit."
		out.Refused = out.Next
	}
	out.OK = code == 0
	return finishClose(w, out, *asJSON, code)
}

func finishClose(w io.Writer, out closeOut, asJSON bool, code int) error {
	if asJSON {
		if err := json.NewEncoder(w).Encode(out); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(w, "Dev flow close · %s · %d ahead, %d behind\n", or(out.Branch, "(detached)"), out.Ahead, out.Behind)
		if out.Refused != "" {
			fmt.Fprintf(w, "✗ %s\n", out.Refused)
		} else {
			printChecks(w, out.Checks)
			if len(out.Waiting) > 0 {
				fmt.Fprintf(w, "· %-12s not run: waits for the review to pass\n", strings.Join(out.Waiting, ", "))
			}
			if out.Review != nil && out.Review.ID != "" {
				if out.Review.AttemptsUsed {
					fmt.Fprintf(w, "Review %s: %s on %s\n", out.Review.ID, out.Review.Verdict, short(out.Head))
				} else {
					fmt.Fprintf(w, "Review %s · %s · %s\n", out.Review.ID, out.Review.Verdict, short(out.Head))
				}
				if out.Review.Note != "" {
					fmt.Fprintln(w, "Review note · "+out.Review.Note)
				}
			}
			if len(out.Findings) == 0 {
				fmt.Fprintln(w, "✓ process      notes, rules, records and generated files")
			}
			printFindings(w, out.Findings)
			fmt.Fprintf(w, "\nSummary: %d commit(s) · %d file(s) · checks: %s", len(out.Commits), len(out.ChangedFiles), describeSelection(out.Selection))
			if len(out.TopicsTouched) > 0 {
				fmt.Fprintf(w, " · topics: %s", strings.Join(out.TopicsTouched, ", "))
			}
			fmt.Fprintln(w)
			for _, c := range out.Commits {
				fmt.Fprintf(w, "  %s\n", c)
			}
		}
		fmt.Fprintf(w, "Next: %s\n", out.Next)
	}
	if code != 0 {
		return exitError{code}
	}
	return nil
}

func cmdValidate(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "machine output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openSession(false)
	if err != nil {
		return err
	}
	findings, err := s.findings(true)
	if err != nil {
		return err
	}
	findings = sortedFindings(nonNilF(findings))
	if *asJSON {
		if err := json.NewEncoder(w).Encode(findings); err != nil {
			return err
		}
	} else if len(findings) == 0 {
		fmt.Fprintln(w, "✓ process rules hold")
	} else {
		printFindings(w, findings)
	}
	if countLevel(findings, validate.Fail) > 0 {
		return exitError{1}
	}
	return nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilF(s []validate.Finding) []validate.Finding {
	if s == nil {
		return []validate.Finding{}
	}
	return s
}
