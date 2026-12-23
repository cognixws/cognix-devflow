package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"unicode/utf8"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

const proofHeader = "X-Flow-Caller-Proof"

// Only the daemon can attest to a tool call. A queue
// token lets the executor reach this process, never name a caller (ADR-0439).
func verifiedStart(ctx context.Context, kind, proof string) (startReq, error) {
	refused := errors.New("use the " + kind + " tool in COGNIX[WS] with a fresh caller proof")
	host := hostapi.FromEnv()
	if host == nil || len(proof) != 64 {
		return startReq{}, refused
	}
	c, err := host.VerifyCaller(ctx, proof)
	if err != nil || c.Capability != "flow" || c.Tool != kind || c.Workspace == "" || c.Agent == "" || c.RequestID == "" || !filepath.IsAbs(c.WorkDir) {
		return startReq{}, refused
	}
	req := startReq{Kind: c.Tool, Workspace: c.Workspace, Agent: c.Agent, WorkDir: c.WorkDir, RequestID: c.RequestID}
	var args map[string]any
	if json.Unmarshal(c.Arguments, &args) != nil || args == nil {
		return startReq{}, refused
	}
	if kind == "wait" || kind == "cancel" || kind == "next" {
		id, ok := args["run"].(string)
		if !ok || len(args) != 1 || id == "" || utf8.RuneCountInString(id) > 64 {
			return startReq{}, refused
		}
		req.waitID = id
		return req, nil
	}
	for key, value := range args {
		switch {
		case kind == "land" && key == "branches":
			list, ok := value.([]any)
			if !ok || len(args) != 1 || len(list) == 0 || len(list) > 32 {
				return startReq{}, refused
			}
			seen := map[string]bool{}
			for _, item := range list {
				name, ok := item.(string)
				if !ok || !validLandName(name) || seen[name] {
					return startReq{}, refused
				}
				seen[name] = true
				req.branches = append(req.branches, name)
			}
		case kind == "land" && key == "branch":
			branch, ok := value.(string)
			if !ok || branch == "" {
				return startReq{}, refused
			}
			req.Branch = branch
		case kind == "check" && key == "only":
			only, ok := value.(string)
			if !ok {
				return startReq{}, refused
			}
			if only != "" {
				req.Args = append(req.Args, "--only="+only)
			}
		case kind == "close" && key == "strict", kind == "check" && key == "full":
			enabled, ok := value.(bool)
			if !ok {
				return startReq{}, refused
			}
			if enabled {
				req.Args = append(req.Args, "--"+key)
			}
		default:
			return startReq{}, refused
		}
	}
	sort.Strings(req.Args)
	return req, nil
}
