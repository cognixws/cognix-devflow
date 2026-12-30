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
	Note     string `json:"note,omitempty"`
	BlockP3  bool   `json:"blockP3,omitempty"`
	Provider string `json:"provider"`
	Builder  string `json:"builder,omitempty"`
	ID       string `json:"id,omitempty"`
	Verdict  string `json:"verdict,omitempty"`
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
		out.Findings = append(out.Findings, validate.Finding{Level: validate.Fail, Code: "review", Message: err.Error()})
		out.Next = "Resolve the review issue and close again."
		if errors.Is(err, hostapi.ErrAttempts) {
			out.Next = "Wait for the owner’s Inbox decision."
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
		currentTree, err := openSessionIn(run.WorkDir, false, "")
		if err != nil || currentTree.c.Review != policy.Review || currentTree.c.Main != policy.Main || len(currentTree.dirty) > 0 || currentTree.head != out.Head || currentTree.branch != run.Branch || out.Branch != run.Branch || currentTree.base != out.Base {
			return "", errors.New("The checkout or its review settings changed. Commit the current change and close again.")
		}
		return builder, nil
	}
	builder, err := verify()
	if err != nil {
		return err
	}
	var start hostapi.CheckRun
	matches := func(record hostapi.CheckRun) bool {
		return record.BlockP3 == bool(policy.Review.BlockOn) && record.ID == start.ID && record.Provider == provider && record.Revision == out.Head && record.Subject.Kind == "git" && record.Subject.Ref == out.Branch && record.Subject.Version == out.Base+".."+out.Head
	}
	before := run.waitsFor(provider, out.Base, out.Head, bool(policy.Review.BlockOn))
	if before == nil {
		// An earlier close of this same commit can have had its PASS and then
		// failed in a check, or been cut. The app's record decides. When it can
		// not be read nobody knows what it says, so nothing is asked for again.
		last, unread := s.lastReview(run, out.Head)
		if last != nil && *last == (askedReview{ID: last.ID, Provider: provider, Builder: builder, Base: out.Base, Head: out.Head, BlockP3: bool(policy.Review.BlockOn)}) {
			start.ID = last.ID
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
		}
	}
	if before != nil {
		// Asked for before a restart. The app refuses a second request while
		// that review runs, and one that ended still holds its verdict.
		if before.Builder != builder {
			return errors.New("The builder changed during review.")
		}
		start.ID = before.ID
	} else {
		start, err = host.RequestCheck(provider, builder, out.Head, bool(policy.Review.BlockOn))
		if errors.Is(err, hostapi.ErrAttempts) {
			return err
		}
		if err != nil {
			return reviewStartError(err)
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
	case late.Refused != "" || late.Head != out.Head || late.Base != out.Base:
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
