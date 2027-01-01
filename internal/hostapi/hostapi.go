// Package hostapi is the little of the COGNIX[WS] Host API the background
// process needs: workspaces, the project's trusted section, agents. The
// daemon hands the process PICODE_URL, PICODE_EXT_TOKEN and, on HTTPS,
// PICODE_CA_FILE.
package hostapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Client calls the Host API.
type Client struct {
	base  string
	token string
	http  *http.Client
	wait  time.Duration // see Patient; 0 answers at once

	ctx    context.Context // the run's; nil is none
	waited time.Duration   // see Waited
}

// clients holds one client per daemon the process names, for the life of
// the process. A fresh transport per call would leave every connection
// idle in an abandoned transport — nothing closes it and the garbage
// collector cannot reclaim it (the connection's readLoop keeps the
// transport alive), so the sockets pile up until the ephemeral ports run
// out.
var (
	clientsMu sync.Mutex
	clients   = map[string]*Client{}
)

// FromEnv returns the process's client to the Host API; nil outside
// COGNIX[WS]. One client serves one daemon for the life of the process, so
// its connections are reused and their idle number stays bounded.
func FromEnv() *Client {
	base, tok := os.Getenv("PICODE_URL"), os.Getenv("PICODE_EXT_TOKEN")
	if base == "" || tok == "" {
		return nil
	}
	ca := os.Getenv("PICODE_CA_FILE")
	key := base + "\x00" + tok + "\x00" + ca
	clientsMu.Lock()
	defer clientsMu.Unlock()
	if c, ok := clients[key]; ok {
		return c
	}
	tr := &http.Transport{
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	if ca != "" {
		if pem, err := os.ReadFile(ca); err == nil {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(pem)
			tr.TLSClientConfig = &tls.Config{RootCAs: pool}
		}
	}
	c := &Client{base: base, token: tok, http: &http.Client{Timeout: 10 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	clients[key] = c
	return c
}

// Workspace is one workspace the process may read.
type Workspace struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	ExtensionOn bool   `json:"extensionOn"`
}

// Agent is one agent of a workspace.
type Agent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	CLI     string `json:"cli"`
	Running bool   `json:"running"`
	State   string `json:"state"`
	WorkDir string `json:"workDir"`
}

// Project is a workspace's .picode.json as the host sees it.
type Project struct {
	Found   bool            `json:"found"`
	Trusted bool            `json:"trusted"`
	Digest  string          `json:"digest"`
	Error   string          `json:"error"`
	Section json.RawMessage `json:"section"`
}

// ErrStatus is a non-200 answer.
type ErrStatus struct {
	Code int
	Msg  string
}

func (e ErrStatus) Error() string { return fmt.Sprintf("host %d: %s", e.Code, e.Msg) }

func (c *Client) get(path string, out any) error {
	return c.patiently(c.context(), away, func() error { return c.getOnce(path, out) })
}

func (c *Client) getOnce(path string, out any) error {
	req, err := http.NewRequestWithContext(c.context(), "GET", c.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-PiCode-Extension-Token", c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return &url.Error{Op: "Get", URL: path, Err: err}
	}
	if resp.StatusCode != 200 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		return ErrStatus{resp.StatusCode, e.Error}
	}
	return json.Unmarshal(b, out)
}

// Identity describes the host capabilities and its preferred link base.
// Older hosts omit hostApiVersion.
type Identity struct {
	APIVersion int    `json:"hostApiVersion"`
	PublicURL  string `json:"publicUrl"`
}

func (c *Client) Identity() (Identity, error) {
	var identity Identity
	err := c.get("/api/ext/v1/me", &identity)
	return identity, err
}

// Workspaces lists the workspaces the process may read.
func (c *Client) Workspaces() ([]Workspace, error) {
	var out struct {
		Workspaces []Workspace `json:"workspaces"`
	}
	err := c.get("/api/ext/v1/workspaces", &out)
	return out.Workspaces, err
}

// Workspace finds one workspace by id.
func (c *Client) Workspace(id string) (Workspace, error) {
	var out struct {
		Workspaces []Workspace `json:"workspaces"`
	}
	if err := c.get("/api/ext/v1/workspaces", &out); err != nil {
		return Workspace{}, err
	}
	for _, w := range out.Workspaces {
		if w.ID == id {
			return w, nil
		}
	}
	return Workspace{}, errors.New("no such workspace")
}

// Project reads the workspace's project file as trusted (ref optional).
func (c *Client) Project(id, ref string) (Project, error) {
	var p Project
	q := ""
	if ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	err := c.get("/api/ext/v1/workspaces/"+url.PathEscape(id)+"/project"+q, &p)
	return p, err
}

// Agents lists a workspace's agents.
func (c *Client) Agents(id string) ([]Agent, error) {
	var out struct {
		Agents []Agent `json:"agents"`
	}
	err := c.get("/api/ext/v1/agents?workspace="+url.QueryEscape(id), &out)
	return out.Agents, err
}

// WorkStream identifies an agent on a branch in an activated workspace.
type WorkStream struct {
	AgentName   string `json:"agentName"`
	WorkspaceID string `json:"workspaceId"`
	Branch      string `json:"branch"`
	AgentID     string `json:"agentId"`
	Creator     string `json:"creator"`
	Archived    bool   `json:"archived"`
	State       string `json:"state"`
}

func (c *Client) WorkStreams() ([]WorkStream, error) {
	var out struct {
		Streams []WorkStream `json:"streams"`
	}
	err := c.get("/api/ext/v1/work/streams", &out)
	return out.Streams, err
}

func (c *Client) SendMessage(ctx context.Context, to, text string) error {
	return c.send(ctx, "/api/ext/v1/messages", map[string]string{"to": to, "text": text})
}

func (c *Client) PostTrust(ctx context.Context, workspace, title, body string) error {
	return c.send(ctx, "/api/ext/v1/inbox", map[string]string{"workspaceId": workspace, "title": title, "body": body, "type": "project-trust"})
}

func (c *Client) PostInbox(ctx context.Context, workspace, title, body string) error {
	return c.send(ctx, "/api/ext/v1/inbox", map[string]string{"workspaceId": workspace, "title": title, "body": body})
}

// Publish sends the ephemeral feed event ext.<id>.<name> (events:publish).
func (c *Client) Publish(name string, data any) error {
	return c.send(context.Background(), "/api/ext/v1/events", map[string]any{"name": name, "data": data})
}

// WorkRow is one row of the app's Heavy work item (heavy-work:report).
type WorkRow struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`  // land, close, release, other
	State   string `json:"state"` // running, waiting
	Name    string `json:"name"`
	Label   string `json:"label,omitempty"`
	Project string `json:"project,omitempty"`
	Since   string `json:"since"`
	Why     string `json:"why,omitempty"`
	Place   int    `json:"place,omitempty"`
	Quiet   bool   `json:"quiet,omitempty"`
}

// ShowWork replaces the rows this extension shows in the app's status bar.
func (c *Client) ShowWork(ctx context.Context, rows []WorkRow) error {
	if rows == nil {
		rows = []WorkRow{}
	}
	return c.sendAs(ctx, "PUT", "/api/ext/v1/heavy-work", map[string]any{"rows": rows})
}

func (c *Client) send(ctx context.Context, path string, data any) error {
	return c.sendAs(ctx, "POST", path, data)
}

func (c *Client) sendAs(ctx context.Context, method, path string, data any) error {
	b, _ := json.Marshal(data)
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("X-PiCode-Extension-Token", c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 204 {
		return ErrStatus{resp.StatusCode, path + " refused"}
	}
	return nil
}

// MergeEntry is the part of a core merge entry the flow reads.
type MergeEntry struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Note        string `json:"note"`
	Branch      string `json:"branch"`
	Revision    string `json:"revision"`
	Target      string `json:"target"`
	RequestedBy string `json:"requestedBy"`
	// Rules and Conflict say why a change waits (ADR-0411 D5, D7): the
	// approval rules that hold it for the person (needs-you), and a
	// conflict with the target (needs-update).
	Rules    []RuleVerdict  `json:"rules,omitempty"`
	Conflict *QueueConflict `json:"conflict,omitempty"`
}

// RuleVerdict is one approval rule that holds a change, with its reason.
type RuleVerdict struct {
	Rule   string `json:"rule"`
	Reason string `json:"reason"`
}

// QueueConflict is a change's conflict with its target: the files, and who
// resolves it now — "agent" (AskedAgent was asked) or "person".
type QueueConflict struct {
	Files      []string `json:"files"`
	WaitsFor   string   `json:"waitsFor,omitempty"`
	AskedAgent string   `json:"askedAgent,omitempty"`
}

// RequestMerge asks the core to merge an agent's change (merge:request).
func (c *Client) RequestMerge(agentID string) (MergeEntry, error) {
	b, _ := json.Marshal(map[string]string{"agentId": agentID})
	req, _ := http.NewRequest("POST", c.base+"/api/ext/v1/merge", bytes.NewReader(b))
	req.Header.Set("X-PiCode-Extension-Token", c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return MergeEntry{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Entry MergeEntry `json:"entry"`
		Error string     `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != 200 {
		return MergeEntry{}, ErrStatus{resp.StatusCode, out.Error}
	}
	return out.Entry, nil
}

// MergeState reads one merge this extension asked for.
func (c *Client) MergeState(agentID, entryID string) (MergeEntry, error) {
	var out struct {
		Entry MergeEntry `json:"entry"`
	}
	err := c.get("/api/ext/v1/merge?agentId="+url.QueryEscape(agentID)+"&entry="+url.QueryEscape(entryID), &out)
	return out.Entry, err
}

// QueueEntry is one entry of a workspace's Merge queue, as the core's
// Merge screen reads it (ADR-0411): its place in line, the rules that hold
// it, a conflict, and the agent on its branch.
type QueueEntry struct {
	ID          string         `json:"id"`
	Branch      string         `json:"branch"`
	Target      string         `json:"target"`
	State       string         `json:"state"`
	Note        string         `json:"note"`
	RequestedBy string         `json:"requestedBy"`
	CreatedAt   string         `json:"createdAt"`
	StartedAt   string         `json:"startedAt"`
	UpdatedAt   string         `json:"updatedAt"`
	Position    int            `json:"position,omitempty"`
	Rules       []RuleVerdict  `json:"rules,omitempty"`
	Conflict    *QueueConflict `json:"conflict,omitempty"`
	Agent       *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"agent,omitempty"`
}

// Reasons joins the rules that hold an entry, in their own words.
func Reasons(rules []RuleVerdict) string {
	var rs []string
	for _, r := range rules {
		rs = append(rs, strings.TrimSuffix(r.Reason, "."))
	}
	return strings.Join(rs, "; ")
}

// MergeQueue reads the Merge queue of a workspace's repository
// (merge:request): the waiting and running entries in order, and the
// newest that ended.
func (c *Client) MergeQueue(workspace string) (active, ended []QueueEntry, err error) {
	var out struct {
		Entries []QueueEntry `json:"entries"`
		Ended   []QueueEntry `json:"ended"`
	}
	err = c.get("/api/ext/v1/merge/queue?workspace="+url.QueryEscape(workspace), &out)
	return out.Entries, out.Ended, err
}
