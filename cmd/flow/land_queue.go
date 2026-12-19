package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/gitx"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// prepareLand resolves branch names only within the caller's repository.
func (s *server) prepareLand(req *startReq) error {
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
		req.WorkDir, err = branchCheckout(repo.Root, branch)
		if err != nil {
			return err
		}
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
	} else if req.RequestID != "" {
		if err := verifySelfLandOwner(req.Workspace, branch, req.Agent, req.repository); err != nil {
			return err
		}
	}
	target, err := s.workspaceLandTarget(req.Workspace)
	if err != nil {
		return err
	}
	session, err := openSessionIn(req.WorkDir, false, target)
	if err != nil {
		return err
	}
	config, _, err := targetContract(session, named, req.Workspace)
	if err != nil {
		return s.reportTrustRefusal(err)
	}
	if err := allowLandMode(config.LandMode, named); err != nil {
		return err
	}
	if named && config.Land == "" {
		return errors.New("set landCommand in the target contract to land a named branch through Dev flow")
	}

	req.target = session.c.Main
	req.resolvedBranch = branch
	req.Args = []string{"--expect-branch=" + branch, "--target=" + session.c.Main}
	if named {
		req.Args = append(req.Args, "--delegated")
	}
	return nil
}

func verifySelfLandOwner(workspace, branch, agent, repository string) error {
	if err := landWorkspaceRepository(workspace, repository); err != nil {
		return err
	}
	owner, err := checkoutLandOwner(workspace, branch)
	if err != nil {
		return err
	}
	if owner != agent {
		return fmt.Errorf("only the agent that owns branch %q can land it from its checkout", branch)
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

func (s *server) workspaceLandTarget(workspace string) (string, error) {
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
		return "", s.reportTrustRefusal(newTrustError(workspace, "", project))
	}
	s.rememberTrusted(workspace, project)
	if len(project.Section) == 0 || string(project.Section) == "null" {
		return "", nil
	}
	c, err := contract.Parse(project.Section)
	if err != nil {
		return "", err
	}
	return c.Main, nil
}

func branchCheckout(root, branch string) (string, error) {
	path := ""
	for _, tree := range worktrees(root) {
		if tree.Branch != branch {
			continue
		}
		if path != "" {
			return "", fmt.Errorf("branch %q has more than one checkout", branch)
		}
		path = tree.Path
	}
	if path == "" {
		return "", fmt.Errorf("branch %q has no worktree in this repository", branch)
	}
	return path, nil
}

func namedLandOwner(workspace, branch, caller string, person bool) (string, error) {
	streams, err := branchStreams(workspace, branch)
	if err != nil {
		return "", err
	}
	return landOwner(streams, caller, person)
}

func checkoutLandOwner(workspace, branch string) (string, error) {
	streams, err := branchStreams(workspace, branch)
	if err != nil {
		return "", err
	}
	var owner string
	for _, stream := range streams {
		if owner != "" && owner != stream.AgentID {
			return "", fmt.Errorf("branch %q has more than one agent in this workspace", branch)
		}
		owner = stream.AgentID
	}
	return owner, nil
}

func branchStreams(workspace, branch string) ([]hostapi.WorkStream, error) {
	host := hostapi.FromEnv()
	if host == nil {
		return nil, errors.New("branch ownership is unavailable")
	}
	streams, err := host.WorkStreams()
	if err != nil {
		return nil, fmt.Errorf("could not read branch ownership: %w", err)
	}
	return activeBranchStreams(streams, workspace, branch), nil
}

func activeBranchStreams(streams []hostapi.WorkStream, workspace, branch string) []hostapi.WorkStream {
	var active []hostapi.WorkStream
	for _, stream := range streams {
		if stream.WorkspaceID == workspace && stream.Branch == branch && stream.AgentID != "" && !stream.Archived && stream.State != "archived" {
			active = append(active, stream)
		}
	}
	return active
}

// The host omits creator for agents the person created. Keep one stable
// representative for the receipt and recheck every creator at execution.
func landOwner(streams []hostapi.WorkStream, caller string, person bool) (string, error) {
	var owner string
	for _, stream := range streams {
		if stream.Creator != caller {
			return "", namedLandRefusal(streams, caller)
		}
		if owner == "" || stream.AgentID < owner {
			owner = stream.AgentID
		}
	}
	if !person && (caller == "" || owner == "") {
		return "", namedLandRefusal(streams, caller)
	}
	return owner, nil
}

func namedLandRefusal(streams []hostapi.WorkStream, caller string) error {
	const rule = "only the creator of every active agent on the branch can land it by name"
	if len(streams) == 0 {
		return errors.New(rule + ". There is no active agent on this branch. Ask the workspace owner to land it.")
	}
	var blockers, others []string
	for _, stream := range streams {
		label := stream.AgentID
		if stream.AgentName != "" {
			label = fmt.Sprintf("%s (%s)", stream.AgentName, stream.AgentID)
		}
		label += " created by " + or(stream.Creator, "the person")
		if stream.Creator != caller {
			blockers = append(blockers, label)
		} else {
			others = append(others, label)
		}
	}
	sort.Strings(blockers)
	sort.Strings(others)
	agents := append(blockers, others...)
	// Reserve the JSON envelope, rule and omission notice. Count escaped
	// names so even a long roster fits the host's output budget.
	remaining := maxToolOutput - 1024
	for i, label := range agents {
		encoded, _ := json.Marshal(label)
		remaining -= len(encoded)
		if remaining < 0 {
			return fmt.Errorf("%s. %s. %d more omitted due to the tool output limit.", rule, strings.Join(agents[:i], ". "), len(agents)-i)
		}
	}
	return errors.New(rule + ". " + strings.Join(agents, ". "))
}

func notifyLand(ctx context.Context, host *hostapi.Client, run *Run) string {
	var out landOut
	_ = json.Unmarshal(run.Result, &out)
	text := fmt.Sprintf("Dev flow land %s (run %s)", strings.Join(run.landNames(), ", "), run.ID)
	if out.Receipt != nil || len(out.Receipts) > 0 {
		text += "\nRun log: " + out.Log + "\n" + out.Next
	} else if result := runResult(run); len(result.Content) > 0 {
		text += "\n" + result.Content[0].Text
	}
	// Keep the run's log reference within the Messages door's text bound.
	if len([]rune(text)) > 1800 {
		text = string([]rune(text)[:1800]) + "\nSee the run log for the rest."
	}
	var failures []string
	send := func(agent string) {
		if err := host.SendMessage(ctx, agent, text); err != nil {
			failures = append(failures, fmt.Sprintf("agent %s: %v", agent, err))
		}
	}
	if run.Agent == "" {
		if err := host.PostInbox(ctx, run.Workspace, "Dev flow land finished", text); err != nil {
			failures = append(failures, fmt.Sprintf("Inbox: %v", err))
		}
	} else {
		send(run.Agent)
	}
	// A mixed result goes to the requester. Each live branch agent sees
	// only the failure of their own member, never another checkout's tail.
	messages := map[string]string{}
	if run.ExitCode != 0 && len(run.owners) == 0 && run.Owner != "" && run.Owner != run.Agent {
		messages[run.Owner] = text
	}
	for _, receipt := range out.Receipts {
		owner := run.owners[receipt.Branch]
		if receipt.Status != "landed" && owner != "" && owner != run.Agent {
			messages[owner] = fmt.Sprintf("Dev flow land %s (run %s)\n%s", receipt.Branch, run.ID, receipt.summary(receipt.Branch))
		}
	}
	if len(messages) > 0 {
		agents, err := host.Agents(run.Workspace)
		if err != nil {
			failures = append(failures, fmt.Sprintf("could not check whether branch agent %s is running: %v", run.Owner, err))
		}
		for _, agent := range agents {
			if message, ok := messages[agent.ID]; ok && agent.Running && agent.State != "archived" {
				if err := host.SendMessage(ctx, agent.ID, clip(message, 1900)); err != nil {
					failures = append(failures, fmt.Sprintf("agent %s: %v", agent.ID, err))
				}
			}
		}
	}
	if len(failures) == 0 {
		return ""
	}
	msg := "Land receipt delivery failed for " + strings.Join(failures, "; ")
	log.Print(msg)
	return msg
}
