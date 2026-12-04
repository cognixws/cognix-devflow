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
	"sort"
	"strings"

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
	where := "in this workspace"
	if e.ref != "" {
		where = "on " + e.ref
	}
	return "the Dev flow contract " + where + " is not trusted. Review .picode.json in the workspace's Settings › Scripts"
}

func (s *server) checkWorkspaceTrust(workspace string) error {
	host := hostapi.FromEnv()
	if workspace == "" || host == nil {
		return nil
	}
	p, err := host.Project(workspace, "")
	if err != nil {
		return fmt.Errorf("could not read the workspace's Dev flow contract: %w", err)
	}
	switch {
	case p.Found && !p.Trusted:
		return s.reportTrustRefusal(newTrustError(workspace, "", p))
	case p.Trusted:
		s.rememberTrusted(workspace, p)
	}
	return nil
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
	identity, _ := host.Identity()
	link := strings.TrimRight(identity.PublicURL, "/") + "/#/workspaces/" + url.PathEscape(refusal.workspace) + "/settings?section=scripts"
	body := "[Open workspace Settings › Scripts](" + link + ")\n\n" + refusal.Error() + "."
	oldBytes, _ := os.ReadFile(filepath.Join(dir, "last-trusted.json"))
	old, _ := contract.Parse(oldBytes)
	if ws, wsErr := host.Workspace(refusal.workspace); wsErr == nil {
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

	if postErr := host.PostInbox(context.Background(), refusal.workspace, trustReviewTitle, body); postErr != nil {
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

func describeTrustChanges(old, current *contract.Contract) string {
	if old == nil || current == nil {
		return "A comparison needs both the last trusted and current Dev flow settings. Review the current commands and checks in Scripts."
	}
	var changes []string
	if old.Land != current.Land {
		changes = append(changes, fmt.Sprintf("Land command changed from %s to %s.", describeCommand(old.Land), describeCommand(current.Land)))
	}
	if old.Full != current.Full {
		changes = append(changes, fmt.Sprintf("Full check command changed from %s to %s.", describeCommand(old.Full), describeCommand(current.Full)))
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
		switch {
		case !existed:
			changes = append(changes, fmt.Sprintf("Added check %q, which runs %s.", name, describeCommand(after.Run)))
		case !exists:
			changes = append(changes, fmt.Sprintf("Removed check %q, which ran %s.", name, describeCommand(before.Run)))
		case before.Run != after.Run:
			changes = append(changes, fmt.Sprintf("Check %q changed from %s to %s.", name, describeCommand(before.Run), describeCommand(after.Run)))
		case !reflect.DeepEqual(before, after):
			changes = append(changes, fmt.Sprintf("Check %q still runs %s and its settings changed. Review when it runs and how its result is read in Scripts.", name, describeCommand(after.Run)))
		}
	}
	if len(changes) == 0 {
		return "The land command and checks match the last trusted settings. Review the rest of .picode.json in Scripts."
	}
	// Indented Markdown keeps project-controlled commands and names as text.
	return "Changes since the last trusted Dev flow settings:\n\n    " + strings.Join(changes, "\n    ")
}

func describeCommand(command string) string {
	if command == "" {
		return "no command"
	}
	return fmt.Sprintf("%q", command)
}
