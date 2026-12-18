package hostapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CheckRun is door U's public record. A requester has no reporting key.
type CheckRun struct {
	OwnerWaiver, AttemptsUsed, BlockP3, NoTargetRubric bool
	ID, Provider, Revision, State, Verdict             string
	Subject                                            struct{ Kind, Ref, Version string }
}

func (c *Client) Providers(workspace string) ([]string, error) {
	var list struct{ Providers []string }
	err := c.get("/api/ext/v1/checks?workspace="+url.QueryEscape(workspace), &list)
	return list.Providers, err
}

var ErrAttempts = errors.New("the 3 sealed attempts on this branch are used up; the owner decides")

func (c *Client) RequestCheck(provider, agent, revision string, strict bool) (CheckRun, error) {
	request := map[string]any{"agentId": agent, "revision": revision}
	if strict {
		request["blockP3"] = true
	}
	body, _ := json.Marshal(request)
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
	client := c.http
	// Only launch waits for the repository copy.
	if method == http.MethodPost {
		if tr, ok := client.Transport.(*http.Transport); ok {
			clone := *client
			transport := tr.Clone()
			transport.ResponseHeaderTimeout = 50 * time.Second
			clone.Timeout = 50 * time.Second
			clone.Transport = transport
			defer transport.CloseIdleConnections()
			client = &clone
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return CheckRun{}, err
	}
	defer resp.Body.Close()
	if method == http.MethodPost && resp.StatusCode == http.StatusTooManyRequests {
		var why struct{ Error string }
		if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&why) == nil {
			if suffix, ok := strings.CutPrefix(why.Error, ErrAttempts.Error()); ok && strings.HasPrefix(suffix, ` (review branch "`) && strings.HasSuffix(suffix, `")`) && !strings.ContainsAny(suffix, "\r\n") {
				return CheckRun{}, fmt.Errorf("%w%s", ErrAttempts, suffix)
			}
		}
		return CheckRun{}, ErrAttempts
	}
	if resp.StatusCode != status {
		return CheckRun{}, ErrStatus{resp.StatusCode, "check unavailable"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &out) != nil {
		return CheckRun{}, errors.New("invalid check record")
	}
	return out.Run, nil
}
