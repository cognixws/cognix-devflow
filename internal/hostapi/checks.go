package hostapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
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

// LaunchWait bounds a check request: the host copies the repository
// before it answers.
const LaunchWait = 50 * time.Second

// reviewerWait bounds a reviewer launch. The host waits 45 s for the provider
// that asks for it, so this ends first and the provider can still answer.
const reviewerWait = 42 * time.Second

// Reviewer is one reviewer as the host names it. An empty model or effort is
// the CLI's own default.
type Reviewer struct {
	CLI    string `json:"cli"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// CheckLaunch asks for the sealed reviewer of one assigned check. ReportKey is
// the assignment's single-use key; Text only goes with a text subject.
type CheckLaunch struct {
	Reviewer
	ReportKey string `json:"reportKey"`
	Version   string `json:"version"`
	Brief     string `json:"brief"`
	Text      string `json:"text,omitempty"`
}

// LaunchReviewer starts the reviewer the host chose for check id. It does not
// follow the caller's context: a launch the host has begun must be allowed to
// finish, or the attempt is spent with no reviewer.
func (c *Client) LaunchReviewer(id string, launch CheckLaunch) error {
	body, err := json.Marshal(launch)
	if err != nil {
		return err
	}
	resp, done, err := c.request(context.Background(), http.MethodPost, "review/runs/"+url.PathEscape(id)+"/launch", body, reviewerWait)
	if err != nil {
		return err
	}
	defer done()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return ErrStatus{resp.StatusCode, refusal(resp.Body)}
	}
	run, err := checkRecord(resp.Body)
	if err == nil && run.ID != id {
		err = errors.New("the host launched another check")
	}
	return err
}

var ErrAttempts = errors.New("the 3 sealed attempts on this branch are used up; the owner decides")

// attemptsError is ErrAttempts in the app's words: which branch and review
// stop this one, and who decides.
type attemptsError string

func (e attemptsError) Error() string        { return string(e) }
func (e attemptsError) Is(target error) bool { return target == ErrAttempts }

func (c *Client) RequestCheck(provider, agent, revision string, strict bool) (CheckRun, error) {
	request := map[string]any{"agentId": agent, "revision": revision}
	if strict {
		request["blockP3"] = true
	}
	body, _ := json.Marshal(request)
	return c.check(c.context(), http.MethodPost, url.PathEscape(provider)+"/runs", body, http.StatusCreated)
}

func (c *Client) ReadCheck(ctx context.Context, provider, id string) (CheckRun, error) {
	return c.check(ctx, http.MethodGet, url.PathEscape(provider)+"/runs/"+url.PathEscape(id), nil, http.StatusOK)
}

func (c *Client) check(ctx context.Context, method, path string, body []byte, status int) (CheckRun, error) {
	again, during := away, ctx
	if method != http.MethodGet {
		// The wait for the app ends with ctx. A request that left does not: the
		// app may have begun the review, and only its answer names it.
		again, during = unsent, context.WithoutCancel(ctx)
	}
	var run CheckRun
	err := c.patiently(ctx, again, func() (err error) {
		run, err = c.checkOnce(during, method, path, body, status)
		return err
	})
	return run, err
}

func (c *Client) checkOnce(ctx context.Context, method, path string, body []byte, status int) (CheckRun, error) {
	// Only a request waits for the repository copy.
	var wait time.Duration
	if method == http.MethodPost {
		wait = LaunchWait
	}
	resp, done, err := c.request(ctx, method, path, body, wait)
	if err != nil {
		return CheckRun{}, err
	}
	defer done()
	if method == http.MethodPost && resp.StatusCode == http.StatusTooManyRequests {
		if why := refusal(resp.Body); why != noReason {
			return CheckRun{}, attemptsError(why)
		}
		return CheckRun{}, ErrAttempts
	}
	if resp.StatusCode != status {
		return CheckRun{}, ErrStatus{resp.StatusCode, refusal(resp.Body)}
	}
	return checkRecord(resp.Body)
}

// request calls a check route. A wait replaces the client's usual limit for this
// one call. The caller runs done when it has read the answer.
func (c *Client) request(ctx context.Context, method, path string, body []byte, wait time.Duration) (*http.Response, func(), error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/ext/v1/checks/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("X-PiCode-Extension-Token", c.token)
	req.Header.Set("Content-Type", "application/json")
	client, idle := c.http, func() {}
	if tr, ok := client.Transport.(*http.Transport); ok && wait > 0 {
		clone := *client
		transport := tr.Clone()
		transport.ResponseHeaderTimeout = wait
		clone.Timeout = wait
		clone.Transport = transport
		client, idle = &clone, transport.CloseIdleConnections
	}
	resp, err := client.Do(req)
	if err != nil {
		idle()
		return nil, nil, err
	}
	return resp, func() { resp.Body.Close(); idle() }, nil
}

func checkRecord(body io.Reader) (CheckRun, error) {
	var out struct{ Run CheckRun }
	data, err := io.ReadAll(io.LimitReader(body, 65537))
	if err != nil {
		return CheckRun{}, &url.Error{Op: "Read", URL: "checks", Err: err}
	}
	if len(data) > 65536 || json.Unmarshal(data, &out) != nil {
		return CheckRun{}, errors.New("invalid check record")
	}
	return out.Run, nil
}

const noReason = "check unavailable"

// refusal reads the host's one-line reason. It is shown to the person, so
// keep it short and printable; an unreadable body says so.
func refusal(body io.Reader) string {
	var why struct{ Error string }
	if json.NewDecoder(io.LimitReader(body, 4096)).Decode(&why) != nil {
		return noReason
	}
	msg := strings.Join(strings.FieldsFunc(why.Error, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }), " ")
	if msg == "" {
		return noReason
	}
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}
