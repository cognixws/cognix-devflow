package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
	"github.com/cognixws/cognix-devflow/internal/validate"
)

type closeReview struct {
	Note         string `json:"note,omitempty"`
	BlockP3      bool   `json:"blockP3,omitempty"`
	Provider     string `json:"provider"`
	Builder      string `json:"builder,omitempty"`
	ID           string `json:"id,omitempty"`
	Verdict      string `json:"verdict,omitempty"`
	AttemptsUsed bool   `json:"attemptsUsed,omitempty"`
}

// readIt says where the findings of a PASS are. The app gives this extension the
// verdict alone, and sends the review's text to the builder.
func (r *closeReview) readIt() string {
	if r.Verdict != "PASS" {
		return ""
	}
	return ". Review " + r.ID + " passed. Its text, with any finding that does not block, is a message to the builder: read it, and name those findings in your report"
}

func (r *closeReview) passed() bool { return r.Verdict == "PASS" || r.Verdict == "owner waiver" }

var checkID = regexp.MustCompile(`^review_[A-Za-z0-9]+$`)

// The child runs local gates without a host credential. Even a green child
// cannot remove a review required by the trusted workspace. rest runs the
// checks that wait for the review.
func (s *server) checkReview(run *Run, req startReq, project hostapi.Project, rest func(*closeOut) error) {
	var out closeOut
	var policy *contract.Contract
	var err error
	if len(project.Section) > 0 && string(project.Section) != "null" {
		policy, err = contract.Parse(project.Section)
	}
	if err == nil && req.admitted != nil && !sameProject(*req.admitted, project) {
		err = errors.New("The trusted project changed while Close was waiting. Close again.")
	}
	if err == nil && (policy == nil || policy.Review.Provider == "") && run.ExitCode == 0 {
		// The workspace can opt into review while an ordinary close is running.
		current, readErr := s.waitProject(s.during(run.ID), run.Workspace)
		if readErr == nil && sameProject(project, current) {
			return
		}
		err = because(readErr, "The trusted project changed while checks were running. Close again.")
	}
	if json.Unmarshal(run.Result, &out) != nil {
		run.ExitCode, run.Stderr = 1, "Could not verify the local close result."
		run.Result = nil
		return
	}
	if err == nil {
		if !project.Trusted || policy == nil || policy.Review.Provider == "" || run.ExitCode != reviewPending || out.Review == nil || out.Review.Provider != policy.Review.Provider {
			err = errors.New("Review settings differ from the trusted workspace. Check the project in Settings › Scripts.")
		} else {
			err = s.awaitReview(run, req, project, policy, &out, rest)
		}
	}
	if run.cut || s.during(run.ID).Err() != nil {
		run.cut = true
		return // stopped or cancelled: the next start, or the next close, reads the review again
	}
	out.Refused = ""
	out.OK = err == nil
	switch {
	case err != nil:
		run.ExitCode = 1
		var ended reviewEndedFix
		var notRun reviewNotRun
		switch {
		case errors.As(err, &ended):
			out.Findings = append(out.Findings,
				validate.Finding{Level: validate.Fail, Code: "review", Message: ended.Error()},
				validate.Finding{Level: validate.Fail, Code: "review", Message: hostapi.ErrAttempts.Error() + ". The same commit must not be closed again: repair first, then ask for one more attempt with review " + out.Review.ID + "."})
			out.Next = "Repair first, then ask for one more attempt with review " + out.Review.ID + "."
		default:
			out.Findings = append(out.Findings, validate.Finding{Level: validate.Fail, Code: "review", Message: err.Error()})
			out.Next = "Resolve the review issue and close again."
			if errors.As(err, &notRun) || errors.Is(err, hostapi.ErrAttempts) {
				out.Next = "Wait for that decision."
			}
		}
	case !allOK(out.Checks):
		run.ExitCode, out.OK = 1, false
		out.Next = "The review stays valid for this commit. If the change is not at fault, close again: only what failed runs. A fix is a new commit and gets a new review."
	case countLevel(out.Findings, validate.Owed) > 0:
		run.ExitCode = 0
		out.Next = "write what is owed (below), commit, then land" + out.Review.readIt()
	default:
		run.ExitCode = 0
		out.Next = "ready to land" + out.Review.readIt()
	}
	run.Result, _ = json.Marshal(out)
}

// reviewEndedFix is a review that ended FIX and used the last attempt. The
// builder must repair and commit before asking for one more attempt.
type reviewEndedFix struct{}

func (reviewEndedFix) Error() string {
	return "Review returned FIX. Check the findings sent to the builder."
}

// reviewNotRun is a close whose review never ran because no attempt was left.
type reviewNotRun string

func (e reviewNotRun) Error() string { return string(e) }

// reviewLimit is how long a close waits for the verdict, and reviewPause the
// time between two looks at it. They are variables for the tests.
var reviewLimit, reviewPause = 21 * time.Minute, 2 * time.Second

var errReviewDeadline = errors.New("The review deadline passed without a verdict.")

func (s *server) awaitReview(run *Run, req startReq, project hostapi.Project, policy *contract.Contract, out *closeOut, rest func(*closeOut) error) error {
	during := s.during(run.ID)
	host := hostapi.FromEnv().Patient(during)
	if host == nil || run.Workspace == "" || !req.person && (req.RequestID == "" || req.Agent == "") {
		return errors.New("Use the Close tool or the Dev flow page in COGNIX[WS] to request review.")
	}
	provider := policy.Review.Provider
	// Re-read both sides before charging and before accepting a verdict.
	var base string // where the change starts now
	verify := func() (string, error) {
		current, err := s.waitProject(during, run.Workspace)
		if err != nil || !current.Trusted || !sameProject(current, project) {
			return "", because(err, "The trusted project changed. Check Settings › Scripts.")
		}
		providers, err := host.Providers(run.Workspace)
		if err != nil {
			return "", because(err, "Check the Dev flow permission to request checks in Extensions.")
		}
		if len(providers) != 1 || providers[0] != provider {
			return "", providerRefusal(provider, providers)
		}
		builder, err := reviewBuilder(host, run, req)
		if err != nil {
			return "", err
		}
		now, err := openSessionIn(run.WorkDir, false, "")
		if err != nil {
			return "", fmt.Errorf("The checkout could not be read again: %v. Close again.", err)
		}
		if err := unchanged(now, run, policy, out); err != nil {
			return "", err
		}
		base = now.base
		return builder, nil
	}
	builder, err := verify()
	if err != nil {
		return err
	}
	// A branch this one was stacked on can have landed since the close began.
	// The checks stay valid, and what is reviewed is a part of what they saw.
	out.Base = base
	var start hostapi.CheckRun
	matches := func(record hostapi.CheckRun) bool {
		return record.BlockP3 == bool(policy.Review.BlockOn) && record.ID == start.ID && record.Provider == provider && record.Revision == out.Head && record.Subject.Kind == "git" && record.Subject.Ref == out.Branch && record.Subject.Version == out.Base+".."+out.Head
	}
	var lastFix *askedReview
	before := run.waitsFor(provider, out.Head, bool(policy.Review.BlockOn))
	if before != nil && !covers(run.WorkDir, before.Base, out.Base) {
		before = nil
	}
	if before == nil {
		// An earlier close of this same commit can have had its PASS and then
		// failed in a check, or been cut. The app's record decides. When it can
		// not be read nobody knows what it says, so nothing is asked for again.
		last, unread := s.lastReview(run, out.Head)
		if last != nil && *last == (askedReview{ID: last.ID, Provider: provider, Builder: builder, Base: last.Base, Head: out.Head, BlockP3: bool(policy.Review.BlockOn)}) && covers(run.WorkDir, last.Base, out.Base) {
			start.ID = last.ID
			from := out.Base
			out.Base = last.Base
			record, err := host.ReadCheck(during, provider, last.ID)
			if errors.Is(err, hostapi.ErrAway) {
				return err
			}
			if err != nil || !matches(record) {
				return fmt.Errorf("Could not read review %s of this commit, so no new one was asked for. Close again. If it stays so, a new commit gets a new review.", last.ID)
			}
			// A running one is this commit's too: the app would refuse another.
			// One that ended with a verdict no close reported is read now. With
			// the attempts used up, asking again is how the owner's yes is found.
			if record.State == "running" || record.State == "done" && (record.Verdict == "PASS" || unread && record.Verdict != "" && !record.AttemptsUsed) {
				before = last
			}
			if record.State == "done" && record.Verdict == "FIX" && record.AttemptsUsed {
				lastFix = last
			}
			if before == nil {
				out.Base = from
			}
		}
	}
	if before != nil {
		// Asked for before a restart. The app refuses a second request while
		// that review runs, and one that ended still holds its verdict.
		if before.Builder != builder {
			return errors.New("The builder changed during review.")
		}
		start.ID, out.Base = before.ID, before.Base
	} else {
		start, err = host.RequestCheck(provider, builder, out.Head, bool(policy.Review.BlockOn))
		if errors.Is(err, hostapi.ErrAttempts) {
			if lastFix != nil {
				out.Review.ID, out.Review.Verdict, out.Review.AttemptsUsed = lastFix.ID, "FIX", true
				return reviewEndedFix{}
			}
			return s.noAttempts(run, err)
		}
		if err != nil {
			return reviewStartError(err)
		}
		// The app reads the base as it is asked, and it can have moved just then.
		if from, _, ok := strings.Cut(start.Subject.Version, ".."); ok && covers(run.WorkDir, out.Base, from) {
			out.Base = from
		}
		if !checkID.MatchString(start.ID) || !matches(start) {
			return errors.New("The review assignment does not match this change.")
		}
		s.asked(run, askedReview{ID: start.ID, Provider: provider, Builder: builder, Base: out.Base, Head: out.Head, BlockP3: bool(policy.Review.BlockOn)})
	}
	out.Review.ID, out.Review.Builder = start.ID, builder
	out.Review.BlockP3 = bool(policy.Review.BlockOn)
	// Always read the record, even when the start response included a verdict.
	// The time the app did not answer is not the review's, up to one full wait in
	// all: whatever happens, the close gives its place back after both.
	ctx, cancel := context.WithTimeout(during, reviewLimit+hostapi.Patience)
	defer cancel()
	began, lost := time.Now(), host.Waited()
	for {
		record, err := host.ReadCheck(ctx, provider, start.ID)
		if ctx.Err() != nil {
			return errReviewDeadline
		}
		if err != nil || !matches(record) {
			return because(err, "Could not verify the assigned review for this commit.")
		}
		if record.NoTargetRubric {
			out.Review.Note = "no target rubric"
		}
		if record.AttemptsUsed {
			if record.State == "done" && record.Verdict == "FIX" {
				out.Review.Verdict, out.Review.AttemptsUsed = "FIX", true
				return reviewEndedFix{}
			}
			return hostapi.ErrAttempts
		}
		if record.State == "done" && record.Verdict == "PASS" || record.OwnerWaiver && record.State != "running" {
			same := func() error {
				now, err := verify()
				if err == nil && now != builder {
					err = errors.New("The builder changed during review.")
				}
				return err
			}
			if err := same(); err != nil {
				return err
			}
			out.Review.Verdict = "PASS"
			if record.OwnerWaiver {
				out.Review.Verdict = "owner waiver"
			}
			if len(out.Waiting) == 0 {
				return nil
			}
			// These checks can take long. What the review passed must still be
			// what is there when they end.
			if err := rest(out); err != nil {
				return err
			}
			return same()
		}
		if record.State != "running" || record.Verdict != "" {
			if record.State == "done" && (record.Verdict == "FIX" || record.Verdict == "FAIL") {
				out.Review.Verdict = record.Verdict
				return fmt.Errorf("Review returned %s. Check the findings sent to the builder.", record.Verdict)
			}
			return errors.New("Review ended without PASS. Check the builder’s messages.")
		}
		select {
		case <-ctx.Done():
			return errReviewDeadline
		case <-time.After(reviewPause):
		}
		if time.Since(began)-(host.Waited()-lost) >= reviewLimit {
			return errReviewDeadline
		}
	}
}

// unchanged says what of the checkout is no longer as the close found it. A base
// that moved forward is not a change: a branch below this one landed, and the
// checks and the review saw all that is left, and more.
//
//	HEAD     | the folder  | the settings | the base            | answer
//	the same | clean       | the same     | the same or forward | goes on
//	the same | clean       | the same     | back or sideways    | main was rewritten
//	any      | any         | changed      | any                 | the settings changed
//	moved    | any         | the same     | any                 | another branch, or a new commit
//	the same | uncommitted | the same     | any                 | uncommitted files
func unchanged(now *session, run *Run, policy *contract.Contract, out *closeOut) error {
	switch {
	case now.c.Review != policy.Review || now.c.Main != policy.Main:
		return errors.New("The review settings or the main branch in .picode.json changed while the close ran. Close again.")
	case now.branch != run.Branch || out.Branch != run.Branch:
		return fmt.Errorf("The folder is on %s now, not on %s. Switch back and close again.", or(now.branch, "no branch"), or(run.Branch, "no branch"))
	case now.head != out.Head:
		return fmt.Errorf("A new commit, %s, came while the close ran on %s. Close again to check and review it.", short(now.head), short(out.Head))
	case len(now.dirty) > 0:
		return fmt.Errorf("The folder has uncommitted files: %s. Commit them or put them away, then close again.", some(now.dirty, 3))
	case !covers(run.WorkDir, out.Base, now.base):
		return fmt.Errorf("%s was rewritten while the close ran: this branch does not start from the same commit any more. Close again.", policy.Main)
	}
	return nil
}

// some names the first n of them, and how many more there are.
func some(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:n], ", "), len(names)-n)
}

// covers says whether what was read from base old has all there is from base
// now, up to the same commit: old is now, or an ancestor of it.
func covers(dir, old, now string) bool {
	if old == now {
		return true
	}
	repo, err := gitx.Open(dir)
	return err == nil && checkRev.MatchString(old) && checkRev.MatchString(now) && repo.IsAncestor(old, now)
}

var checkRev = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// statusNext is the short Next line for a branch whose last close ended FIX
// on its last attempt, while HEAD is still the commit it reviewed.
func (s *server) statusNext(req startReq) string {
	repo, err := gitx.Open(req.WorkDir)
	if err != nil {
		return ""
	}
	branch := repo.Branch()
	head, err := repo.Head()
	if branch == "" || err != nil {
		return ""
	}
	s.mu.Lock()
	var latest *Run
	for _, r := range s.runs {
		if r.Kind != "close" || r.State == "cancelled" || r.Workspace != req.Workspace || r.Branch != branch {
			continue
		}
		if latest == nil || r.StartedAt.After(latest.StartedAt) {
			latest = r
		}
	}
	var result json.RawMessage
	state := ""
	if latest != nil {
		result, state = latest.Result, latest.State
	}
	s.mu.Unlock()
	if latest == nil || state != "done" {
		return ""
	}
	var out closeOut
	if json.Unmarshal(result, &out) != nil || out.Head != head || out.Branch != branch || out.Review == nil ||
		out.Review.Verdict != "FIX" || !out.Review.AttemptsUsed || !checkID.MatchString(out.Review.ID) {
		return ""
	}
	return "Review " + out.Review.ID + " ended FIX on " + short(head) + "; no attempt left. Repair, commit, then ask for one more."
}

// noAttempts says that the app refused a new review because no attempt is
// left, when this close did not read a FIX that used the last one. A Hold
// carries its own words and stays as it is.
func (s *server) noAttempts(run *Run, err error) error {
	why := err.Error()
	if strings.Contains(why, "on hold since") {
		return err
	}
	msg := "The Review did not run because no attempt was left when Close began: no reviewer read this commit."
	if last := s.branchReview(run); last != nil {
		msg += " The last review is " + last.ID + "."
	}
	return reviewNotRun(msg + " " + why)
}

// branchReview is the newest review that an earlier close of this branch asked
// for, at any commit.
func (s *server) branchReview(run *Run) *askedReview {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last *askedReview
	var at time.Time
	for _, r := range s.runs {
		if r.ID == run.ID || r.Kind != "close" || r.Workspace != run.Workspace || r.Branch != run.Branch || r.StartedAt.Before(at) {
			continue
		}
		if a := r.reviewed(); a != nil && checkID.MatchString(a.ID) {
			last, at = a, r.StartedAt
		}
	}
	return last
}

// lastReview is the newest review that an earlier close of this branch asked
// for at this commit, whoever asked and whatever it said: an older PASS never
// answers for a newer FIX. unread says that no result reported its verdict, so
// it has to be read before anybody asks for another review.
func (s *server) lastReview(run *Run, head string) (last *askedReview, unread bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var at time.Time
	for _, r := range s.runs {
		if r.ID == run.ID || r.Kind != "close" || r.Workspace != run.Workspace || r.Branch != run.Branch || r.StartedAt.Before(at) {
			continue
		}
		if a := r.reviewed(); a != nil && a.Head == head && checkID.MatchString(a.ID) {
			last, at, unread = a, r.StartedAt, !r.reported()
		}
	}
	return last, unread
}

// unnamed is what a close that ends keeps of a restart: the review it had asked
// for, when its result does not name it. The app can have been away, or the
// project's settings changed, before it came to that review again. Without this
// the next close of the commit would ask for another one.
func (r *Run) unnamed() *resume {
	var out closeOut
	if r.Kind != "close" || r.resume == nil || r.resume.Review == nil || json.Unmarshal(r.Result, &out) == nil && out.Review != nil && out.Review.ID != "" {
		return nil
	}
	return &resume{Review: r.resume.Review}
}

// reported says that a close ended with the verdict of its review. A result can
// name a review it could not read to the end: the app went away meanwhile, or
// the time for it was over.
func (r *Run) reported() bool {
	var out closeOut
	return r.State == "done" && r.resume == nil && json.Unmarshal(r.Result, &out) == nil && out.Review != nil && out.Review.Verdict != ""
}

// reviewed is the review a close that ended asked for, or read again. One that
// was cut for good, or ended before it came to it, has no result that names it,
// but still knows it.
func (r *Run) reviewed() *askedReview {
	var out closeOut
	switch {
	case r.State != "running" && r.resume != nil:
		return r.resume.Review
	case r.State != "done" || json.Unmarshal(r.Result, &out) != nil || out.Review == nil || out.Review.ID == "":
		return nil
	}
	p := out.Review
	return &askedReview{ID: p.ID, Provider: p.Provider, Builder: p.Builder, Base: out.Base, Head: out.Head, BlockP3: p.BlockP3}
}

// afterReview adds to a close the checks that waited for its review; err is how
// their command ended. One that failed is in the result, and is not an error.
func (run *Run) afterReview(out *closeOut, stdout []byte, stderr string, err error) error {
	if run.cut {
		return errStopped
	}
	var late closeOut
	switch {
	case json.Unmarshal(stdout, &late) != nil:
		run.Stderr = strings.Join(lastLines(strings.TrimSpace(stderr), 20), "\n")
		if err != nil && run.Stderr == "" {
			run.Stderr = err.Error()
		}
		return errors.New("Could not read the result of the checks after the review. Close again.")
	case late.Refused != "" || late.Head != out.Head || !covers(run.WorkDir, out.Base, late.Base):
		return errors.New("The checkout changed after the review passed. Verify your changes and close again.")
	}
	ran := []string{}
	for _, c := range late.Checks {
		ran = append(ran, c.Name)
	}
	out.Checks = append(out.Checks, late.Checks...)
	if !slices.Equal(ran, out.Waiting) {
		return fmt.Errorf("The checks that ran after the review (%s) are not the ones that waited for it (%s). Check .picode.json and close again.", or(strings.Join(ran, ", "), "none"), strings.Join(out.Waiting, ", "))
	}
	out.Waiting = nil
	return nil
}

// providerRefusal says why the extension the contract names does not answer
// here, and what to change. COGNIX[WS] lists who reviews Git changes in the
// workspace: "review" is Dev flow's own, which leaves them to another
// extension that is on. It does not say why a name is missing from the list:
// off, misspelled, not installed, or a reviewer of other things.
func providerRefusal(want string, on []string) error {
	if len(on) > 1 {
		several := "More than one extension reviews Git changes in this workspace: " + strings.Join(on, ", ") + ". "
		switch {
		case slices.Contains(on, want):
			return fmt.Errorf("%sThe contract names %q: keep it on and turn off the rest in Extensions.", several, want)
		case want == "review":
			return errors.New(several + "The contract asks for Dev flow's review, \"review\", which needs all of them off. Turn them off in Extensions, or keep one on and set review.provider to it.")
		}
		return fmt.Errorf("%sThe contract names %q, which is not one of them. Keep one on, turn off the rest in Extensions, and set review.provider to the one you keep.", several, want)
	}
	switch {
	case len(on) == 1 && want == "review":
		return fmt.Errorf("The %q extension reviews Git changes in this workspace, but the contract asks for \"review\". Turn it off in Extensions, or name it as review.provider in the contract.", on[0])
	case len(on) == 1 && on[0] == "review":
		// Dev flow leaves the review to the other extension once it is on.
		return fmt.Errorf("The contract asks for a review by %q, but Dev flow reviews Git changes in this workspace. Set review.provider to \"review\" in the contract. To use %q, check in Extensions that it is installed, reviews Git changes and is on.", want, want)
	case len(on) == 1:
		return fmt.Errorf("The contract asks for a review by %q, but the %q extension reviews Git changes in this workspace. Set review.provider to %q in the contract. To use %q, check in Extensions that it is installed, reviews Git changes and is on, and turn %q off.", want, on[0], on[0], want, on[0])
	case want == "review":
		return errors.New("Dev flow's review is not available in this workspace now. Check that Dev flow is on in Extensions, then close again.")
	default:
		return fmt.Errorf("The contract asks for a review by %q, but no extension reviews Git changes in this workspace now. Check in Extensions that %q is installed, reviews Git changes and is on.", want, want)
	}
}

// reviewStartError keeps the host's own reason and status, so a refusal
// names what to change instead of a list of guesses.
func reviewStartError(err error) error {
	var status hostapi.ErrStatus
	if errors.As(err, &status) {
		return fmt.Errorf("Review could not start (host %d): %s", status.Code, status.Msg)
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return fmt.Errorf("Review could not start: the host did not answer within %d seconds. Close again; if it repeats, check the daemon.", int(hostapi.LaunchWait.Seconds()))
	}
	return fmt.Errorf("Review could not start: %v", err)
}

// A signed executor names its own agent. A person selecting a checkout on
// the Board needs exactly one active builder there. Never pick the first.
func reviewBuilder(host *hostapi.Client, run *Run, req startReq) (string, error) {
	ws, err := host.Workspace(run.Workspace)
	if err != nil || !ws.ExtensionOn {
		return "", because(err, "Enable Dev flow in this workspace.")
	}
	root, err := gitx.Open(ws.Path)
	if err != nil {
		return "", err
	}
	tree, err := gitx.Open(run.WorkDir)
	if err != nil {
		return "", err
	}
	same := func(a, b string) bool {
		first, e1 := filepath.EvalSymlinks(a)
		second, e2 := filepath.EvalSymlinks(b)
		return e1 == nil && e2 == nil && first == second
	}
	if !same(root.CommonDir, tree.CommonDir) {
		return "", errors.New("The review checkout is outside the workspace repository.")
	}
	agents, err := host.Agents(run.Workspace)
	if err != nil {
		return "", because(err, "Could not read the workspace’s builders.")
	}
	var builder string
	for _, a := range agents {
		if a.ID == "" || a.WorkDir == "" || !req.person && a.ID != req.Agent || !same(a.WorkDir, run.WorkDir) {
			continue
		}
		if builder != "" {
			return "", errors.New("Several agents share this checkout. Ask the builder to use the Close tool.")
		}
		builder = a.ID
	}
	if builder == "" {
		return "", errors.New("Choose a checkout with an active local builder.")
	}
	return builder, nil
}

// because explains a refusal, but never blames a setting for an app that did
// not answer.
func because(err error, refusal string) error {
	if errors.Is(err, hostapi.ErrAway) {
		return err
	}
	return errors.New(refusal)
}

func sameProject(a, b hostapi.Project) bool {
	return a.Found == b.Found && a.Trusted == b.Trusted && a.Digest == b.Digest && plainSection(a) == plainSection(b)
}

// plainSection spells a contract one way: a run's file keeps it as JSON,
// which drops the spacing, escapes "&" and writes no section as null.
func plainSection(p hostapi.Project) string {
	if len(p.Section) == 0 {
		return "null"
	}
	b, err := json.Marshal(p.Section)
	if err != nil {
		return string(p.Section)
	}
	return string(b)
}
