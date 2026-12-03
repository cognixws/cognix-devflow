package main

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// prepareLand resolves branch names only within the caller's repository.
func prepareLand(req *startReq) error {
	repo, err := gitx.Open(req.WorkDir)
	if err != nil {
		return err
	}
	req.WorkDir = repo.Root
	req.repository, err = filepath.EvalSymlinks(repo.CommonDir)
	if err != nil {
		return err
	}
	if req.Agent == "" && !req.person {
		return errors.New("a land request needs a caller identity")
	}
	branch := req.Branch
	if branch == "" {
		branch = repo.Branch()
	} else {
		path := ""
		for _, tree := range worktrees(repo.Root) {
			if tree.Branch == branch {
				if path != "" {
					return fmt.Errorf("branch %q has more than one checkout", branch)
				}
				path = tree.Path
			}
		}
		if path == "" {
			return fmt.Errorf("branch %q has no worktree in this repository", branch)
		}
		req.WorkDir = path
	}
	req.owner = req.Agent
	named := req.Branch != ""
	if named {
		if err := landWorkspaceRepository(req.Workspace, req.repository); err != nil {
			return err
		}
		req.owner, err = namedLandOwner(req.Workspace, branch, req.Agent, req.person)
		if err != nil {
			return err
		}
	}
	target, err := workspaceLandTarget(req.Workspace)
	if err != nil {
		return err
	}
	session, err := openSessionIn(req.WorkDir, false, target)
	if err != nil {
		return err
	}
	config, _, err := targetContract(session, named, req.Workspace)
	if err != nil {
		return err
	}
	if err := allowLandMode(config.LandMode, named); err != nil {
		return err
	}
	if named && config.Land == "" {
		return errors.New("set landCommand in the target contract to land a named branch through Dev flow")
	}

	req.resolvedBranch = branch
	req.Args = []string{"--expect-branch=" + branch, "--target=" + session.c.Main}
	if named {
		req.Args = append(req.Args, "--delegated")
	}
	return nil
}

func landWorkspaceRepository(workspace, repository string) error {
	host := hostapi.FromEnv()
	if host == nil {
		return errors.New("branch ownership is unavailable")
	}
	ws, err := host.Workspace(workspace)
	if err != nil {
		return fmt.Errorf("could not read the landing workspace: %w", err)
	}
	if !ws.ExtensionOn {
		return errors.New("Dev flow is off in the landing workspace")
	}
	repo, err := gitx.Open(ws.Path)
	if err != nil {
		return err
	}
	common, err := filepath.EvalSymlinks(repo.CommonDir)
	if err != nil {
		return err
	}
	if common != repository {
		return errors.New("the caller's checkout is outside the landing workspace's repository")
	}
	return nil
}

func workspaceLandTarget(workspace string) (string, error) {
	host := hostapi.FromEnv()
	if host == nil || workspace == "" {
		return "", nil
	}
	project, err := host.Project(workspace, "")
	if err != nil {
		return "", fmt.Errorf("could not read the workspace's Dev flow contract: %w", err)
	}
	if !project.Found {
		return "", nil
	}
	if !project.Trusted {
		return "", errors.New("the workspace's Dev flow contract must be trusted before landing")
	}
	if len(project.Section) == 0 || string(project.Section) == "null" {
		return "", nil
	}
	c, err := contract.Parse(project.Section)
	if err != nil {
		return "", err
	}
	return c.Main, nil
}

func namedLandOwner(workspace, branch, caller string, person bool) (string, error) {
	host := hostapi.FromEnv()
	if host == nil {
		return "", errors.New("branch ownership is unavailable")
	}
	streams, err := host.WorkStreams()
	if err != nil {
		return "", fmt.Errorf("could not read branch ownership: %w", err)
	}
	return landOwner(streams, workspace, branch, caller, person)
}

func landOwner(streams []hostapi.WorkStream, workspace, branch, caller string, person bool) (string, error) {
	var owner, creator string
	for _, stream := range streams {
		if stream.WorkspaceID != workspace || stream.Branch != branch || stream.AgentID == "" {
			continue
		}
		if owner != "" && owner != stream.AgentID {
			return "", fmt.Errorf("branch %q has more than one agent in this workspace", branch)
		}
		owner, creator = stream.AgentID, stream.Creator
	}
	if !person && (owner == "" || caller == "" || creator != caller) {
		return "", fmt.Errorf("only the creator of the agent that owns branch %q or the person can land it by name", branch)
	}
	return owner, nil
}

func notifyLand(run *Run) string {
	host := hostapi.FromEnv()
	if host == nil {
		return ""
	}
	text := fmt.Sprintf("Dev flow land %s (run %s)\n%s", run.Branch, run.ID, runResult(run).Content[0].Text)
	// Keep the verdict and log reference first. The Messages door bounds text.
	if len([]rune(text)) > 1800 {
		text = string([]rune(text)[:1800]) + "\nSee the run log for the rest."
	}
	var failures []string
	for _, agent := range []string{run.Agent, run.Owner} {
		if agent == "" {
			continue
		}
		if err := host.SendMessage(agent, text); err != nil {
			failures = append(failures, fmt.Sprintf("agent %s: %v", agent, err))
		}
		if run.Agent == run.Owner {
			break
		}
	}
	if run.Agent == "" {
		if err := host.LandReceipt(run.Workspace, "Dev flow land finished", text); err != nil {
			failures = append(failures, fmt.Sprintf("Inbox: %v", err))
		}
	}
	if len(failures) == 0 {
		return ""
	}
	msg := "Land receipt delivery failed for " + strings.Join(failures, "; ")
	log.Print(msg)
	return msg
}
