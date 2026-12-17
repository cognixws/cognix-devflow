package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

const proofHeader = "X-Flow-Caller-Proof"

// Only the daemon can authorize a quota-bearing close or a land. A queue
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
	for key, value := range args {
		switch {
		case kind == "land" && key == "branch":
			branch, ok := value.(string)
			if !ok || branch == "" {
				return startReq{}, refused
			}
			req.Branch = branch
		case kind == "close" && key == "strict":
			strict, ok := value.(bool)
			if !ok {
				return startReq{}, refused
			}
			if strict {
				req.Args = []string{"--strict"}
			}
		default:
			return startReq{}, refused
		}
	}
	return req, nil
}
