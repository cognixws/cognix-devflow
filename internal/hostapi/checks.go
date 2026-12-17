package hostapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
)

// CheckRun is door U's public record. A requester has no reporting key.
type CheckRun struct {
	ID, Provider, Revision, State, Verdict string
	Subject                                struct{ Kind, Ref, Version string }
}

func (c *Client) Providers(workspace string) ([]string, error) {
	var list struct{ Providers []string }
	err := c.get("/api/ext/v1/checks?workspace="+url.QueryEscape(workspace), &list)
	return list.Providers, err
}

func (c *Client) RequestCheck(provider, agent, revision string) (CheckRun, error) {
	body, _ := json.Marshal(map[string]string{"agentId": agent, "revision": revision})
	return c.check(context.Background(), http.MethodPost, url.PathEscape(provider)+"/runs", body, http.StatusCreated)
}

func (c *Client) ReadCheck(ctx context.Context, provider, id string) (CheckRun, error) {
	return c.check(ctx, http.MethodGet, url.PathEscape(provider)+"/runs/"+url.PathEscape(id), nil, http.StatusOK)
}

func (c *Client) check(ctx context.Context, method, path string, body []byte, status int) (CheckRun, error) {
	var out struct{ Run CheckRun }
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/ext/v1/checks/"+path, bytes.NewReader(body))
	if err != nil {
		return CheckRun{}, err
	}
	req.Header.Set("X-PiCode-Extension-Token", c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return CheckRun{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		return CheckRun{}, ErrStatus{resp.StatusCode, "check unavailable"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &out) != nil {
		return CheckRun{}, errors.New("invalid check record")
	}
	return out.Run, nil
}
