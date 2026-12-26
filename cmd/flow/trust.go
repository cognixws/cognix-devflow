package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

const trustReviewTitle = "Review this project's checks"

type trustRefusal struct {
	workspace, ref, digest string
}

func newTrustError(workspace, ref string, p hostapi.Project) error {
	if p.Error != "" {
		return fmt.Errorf("the Dev flow contract is invalid: %s", p.Error)
	}
	return &trustRefusal{workspace, ref, p.Digest}
}

func (e *trustRefusal) Error() string {
	return trustRefusalText(e.ref)
}

func trustRefusalText(ref string) string {
	where := "in this workspace"
	if ref != "" {
		where = "on " + ref
	}
	return "The Dev flow contract " + where + " is not trusted. Review .picode.json in the workspace's Settings › Scripts"
}

func (s *server) checkWorkspaceTrust(workspace string) error {
	_, err := s.workspaceProject(workspace)
	return err
}

func (s *server) workspaceProject(workspace string) (hostapi.Project, error) {
	return s.projectFrom(hostapi.FromEnv(), workspace)
}

// waitProject is workspaceProject for a run, which can wait for the app until
// ctx, the run's own, ends.
func (s *server) waitProject(ctx context.Context, workspace string) (hostapi.Project, error) {
	return s.projectFrom(hostapi.FromEnv().Patient(ctx), workspace)
}

func (s *server) projectFrom(host *hostapi.Client, workspace string) (hostapi.Project, error) {
	if workspace == "" || host == nil {
		return hostapi.Project{}, nil
	}
	p, err := host.Project(workspace, "")
	if err != nil {
		return p, fmt.Errorf("could not read the workspace's Dev flow contract: %w", err)
	}
	switch {
	case p.Found && !p.Trusted:
		return p, s.reportTrustRefusal(newTrustError(workspace, "", p))
	case p.Trusted:
		s.rememberTrusted(workspace, p)
	}
	return p, nil
}

func (s *server) trustDir(workspace string) string {
	return filepath.Join(s.data, "trust", fmt.Sprintf("%x", sha256.Sum256([]byte(workspace))))
}

func (s *server) rememberTrusted(workspace string, p hostapi.Project) {
	if s.data == "" || !p.Trusted || len(p.Section) == 0 {
		return
	}
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	path := filepath.Join(s.trustDir(workspace), "last-trusted.json")
	if previous, err := os.ReadFile(path); err == nil && string(previous) == string(p.Section) {
		return
	}
	if err := writeAtomic(path, p.Section, 0o600); err != nil {
		log.Printf("save trusted Dev flow contract: %v", err)
	}
}

func (s *server) reportTrustRefusal(err error) error {
	var refusal *trustRefusal
	if !errors.As(err, &refusal) || refusal.digest == "" || s.data == "" {
		return err
	}
	s.trustMu.Lock()
	defer s.trustMu.Unlock()

	dir := s.trustDir(refusal.workspace)
	marker := filepath.Join(dir, fmt.Sprintf("%x.review", sha256.Sum256([]byte(refusal.digest))))
	review := fmt.Errorf("%w. See %q in your Inbox", err, trustReviewTitle)
	if s.unsavedReviews[marker] {
		return review
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		return review
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("%w. Could not check the Inbox review record", err)
	}
	if mkdirErr := os.MkdirAll(dir, 0o700); mkdirErr != nil {
		return fmt.Errorf("%w. Could not prepare the Inbox review record", err)
	}

	host := hostapi.FromEnv()
	if host == nil {
		return err
	}
	title := trustReviewTitle
	link := "#/workspaces/" + url.PathEscape(refusal.workspace) + "/settings?section=scripts"
	body := "[Open workspace Settings › Scripts](" + link + ")\n\n" + trustRefusalText(reviewRef(refusal.ref)) + "."
	oldBytes, _ := os.ReadFile(filepath.Join(dir, "last-trusted.json"))
	old, _ := contract.Parse(oldBytes)
	if ws, wsErr := host.Workspace(refusal.workspace); wsErr == nil {
		// The phone opens this notice without its workspace row.
		if name := strings.Join(strings.Fields(ws.Name), " "); name != "" {
			title += " · " + clipTrustText(name, 100)
		}
		if old == nil && refusal.ref == "" {
			// The edit may be in the worktree while the committed target is
			// still trusted. The Host API verifies that before we use it.
			if head, headErr := host.Project(ws.ID, "HEAD"); headErr == nil && head.Trusted {
				old, _ = contract.Parse(head.Section)
			}
		}
		var current *contract.Contract
		if refusal.ref == "" {
			current, _ = contract.Load(ws.Path)
		} else {
			raw := gitOut(ws.Path, "show", refusal.ref+":"+contract.File)
			current, _ = contract.FromProjectFile([]byte(raw))
		}
		body += "\n\n" + describeTrustChanges(old, current)
	}

	if postErr := host.PostTrust(context.Background(), refusal.workspace, title, body); postErr != nil {
		log.Printf("file Dev flow Inbox review: %v", postErr)
		return fmt.Errorf("%w. Could not file %q in your Inbox", err, trustReviewTitle)
	}
	if saveErr := writeAtomic(marker, nil, 0o600); saveErr != nil {
		log.Printf("save Dev flow Inbox review record: %v", saveErr)
		if s.unsavedReviews == nil {
			s.unsavedReviews = make(map[string]bool)
		}
		s.unsavedReviews[marker] = true
	}
	return review
}

const (
	maxTrustChanges = 8 << 10 // Leave room for JSON escaping under the Host API's 64 KiB body limit.
	maxTrustCommand = 512
)

var (
	markdownPunctuation   = regexp.MustCompile(`[[:punct:]]`)
	commandURLCredentials = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s"']+@`)
	commandBearer         = regexp.MustCompile(`(?i)(\bBearer[ \t]+)[^ \t"';|&<>]+`)
	commandCredential     = regexp.MustCompile(
		`(?i)(\b(?:[a-z0-9_]*(?:token|password|passwd|secret|api_?key|access_?key|private_?key|credentials?)|key)=|--(?:password|passwd|token|secret|api-key|access-key|client-secret)(?:=|[ \t]+))` +
			`(?:"(?:\\.|[^"\\])*"|'[^']*'|\\.|[^\s"';&|<>\\])+`)
)

func reviewRef(ref string) string {
	return markdownPunctuation.ReplaceAllStringFunc(clipTrustText(ref, 256), func(p string) string { return "\\" + p })
}

func describeTrustChanges(old, current *contract.Contract) string {
	if old == nil || current == nil {
		return "A comparison needs both the last trusted and current Dev flow settings. Review the current commands and checks in Scripts."
	}
	var changes []string
	compare := func(label, before, after string) {
		if before != after {
			changes = append(changes, fmt.Sprintf("%s changed from %s to %s.", label, describeCommand(before), describeCommand(after)))
		}
	}

	if old.Review.BlockOn != current.Review.BlockOn {
		if current.Review.BlockOn {
			changes = append(changes, "P3 findings will block Close.")
		} else {
			changes = append(changes, "P3 findings will become notes.")
		}
	}
	if old.Review != current.Review {
		if current.Review.Provider == "" {
			changes = append(changes, "Close will stop requiring a review.")
		} else {
			changes = append(changes, fmt.Sprintf("Close will require PASS from %s and may use your model quota.", current.Review.Provider))
		}
	}
	compare("Land command", old.Land, current.Land)
	compare("Full check command", old.Full, current.Full)
	compare("Command that lists the project's line for heavy work", old.WorkLine, current.WorkLine)
	limit := func(c *contract.Contract) int { return contract.Check{TimeoutMin: c.FullTimeoutMin}.Limit() }
	usual := contract.Check{}.Limit()
	switch before, after := limit(old), limit(current); {
	case current.Full == "":
	case old.Full == "" && after != usual:
		changes = append(changes, fmt.Sprintf("Full check time limit is %d minutes, not the usual %d.", after, usual))
	case old.Full != "" && before != after:
		changes = append(changes, fmt.Sprintf("Full check time limit changed from %d to %d minutes.", before, after))
	}
	if words := current.WaitLine; words != old.WaitLine {
		if words == "" {
			changes = append(changes, "A check or close will keep its place while it only waits.")
		} else {
			changes = append(changes, fmt.Sprintf("A check or close will give its place to the next one while the last line of its check has %q in it.", words))
		}
	}
	names := make([]string, 0, len(old.Checks)+len(current.Checks))
	for name := range old.Checks {
		names = append(names, name)
	}
	for name := range current.Checks {
		if _, exists := old.Checks[name]; !exists {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		before, existed := old.Checks[name]
		after, exists := current.Checks[name]
		label := fmt.Sprintf("Check %q", name)
		compare(label, before.Run, after.Run)
		compare(label+" affected command", before.Affected, after.Affected)
		if !existed && after.Limit() != usual {
			changes = append(changes, fmt.Sprintf("%s has a time limit of %d minutes, not the usual %d.", label, after.Limit(), usual))
		}
		if existed && exists {
			before.Run, before.Affected = "", ""
			after.Run, after.Affected = "", ""
			if before.After != after.After {
				when := "before the review"
				if after.After != "" {
					when = "only after the review passed"
				}
				changes = append(changes, label+" will run "+when+" in a Close.")
				before.After = after.After
			}
			if !reflect.DeepEqual(before, after) {
				changes = append(changes, label+" also has changes to its check settings.")
			}
		}
	}
	for i := 0; i < max(len(old.Generated), len(current.Generated)); i++ {
		var before, after string
		if i < len(old.Generated) {
			before = old.Generated[i].Run
		}
		if i < len(current.Generated) {
			after = current.Generated[i].Run
		}
		compare(fmt.Sprintf("Generated files command (generated[%d].run)", i), before, after)
	}
	var before, after contract.Queue
	if old.Queue != nil {
		before = *old.Queue
	}
	if current.Queue != nil {
		after = *current.Queue
	}
	compare("Queue list command", before.List, after.List)
	compare("Queue move command", before.Move, after.Move)
	compare("Queue drop command", before.Drop, after.Drop)

	if len(changes) == 0 {
		return "The commands and check settings match the last trusted settings. Review the rest of .picode.json in Scripts."
	}
	// Indented Markdown keeps project-controlled commands and names as text.
	var summary strings.Builder
	summary.WriteString("Changes since the last trusted Dev flow settings:\n")
	for i, change := range changes {
		const omissionSpace = 96
		if summary.Len()+5+len(change)+omissionSpace > maxTrustChanges {
			fmt.Fprintf(&summary, "\n\n+%d more changes. See the complete contract in Scripts.", len(changes)-i)
			break
		}
		summary.WriteString("\n    " + change)
	}
	return summary.String()
}

func describeCommand(command string) string {
	if command == "" {
		return "no command"
	}
	command = commandURLCredentials.ReplaceAllString(command, "${1}[redacted]@")
	command = commandBearer.ReplaceAllString(command, "${1}[redacted]")
	command = commandCredential.ReplaceAllString(command, "${1}[redacted]")
	return clipTrustText(fmt.Sprintf("%q", command), maxTrustCommand)
}

func clipTrustText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit] + "… [truncated]"
}
