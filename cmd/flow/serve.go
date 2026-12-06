package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// Run is one long command the background process ran for an agent or a
// person: check, close or land in a checkout.
type Run struct {
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	WorkDir      string          `json:"workDir"`
	Branch       string          `json:"branch,omitempty"`
	Agent        string          `json:"agent,omitempty"`
	Workspace    string          `json:"workspace,omitempty"`
	Owner        string          `json:"owner,omitempty"`
	Position     int             `json:"position,omitempty"`
	ReceiptError string          `json:"receiptError,omitempty"`
	Args         []string        `json:"args"`
	State        string          `json:"state"` // running | done | interrupted
	ExitCode     int             `json:"exitCode"`
	StartedAt    time.Time       `json:"startedAt"`
	EndedAt      *time.Time      `json:"endedAt,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Stderr       string          `json:"stderr,omitempty"`
}

var runKinds = map[string]bool{"check": true, "close": true, "land": true}

type server struct {
	data           string
	token          string
	landKey        []byte
	exe            string
	sem            chan struct{}
	mu             sync.Mutex
	trustMu        sync.Mutex
	unsavedReviews map[string]bool
	runs           map[string]*Run
	done           map[string]chan struct{}
	lands          map[string][]*Run
	landRequests   map[string]int64
}

// serveInfo is what tool calls read to reach the process.
type serveInfo struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

// The executor and serve share a private file. The HTTP access token alone
// authenticates access to the queue, so it is kept separate from this key.
const landKeyFile = "land-request.key"
const landRequestTTL = 60 * time.Second
const landSignatureHeader = "X-Flow-Land-Signature"

func landSignature(key []byte, req startReq) []byte {
	body, _ := json.Marshal(req)
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return mac.Sum(nil)
}

func cmdServe(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	port := fs.Int("port", envInt("PICODE_EXT_PORT", 0), "loopback port (default: PICODE_EXT_PORT or any free port)")
	data := fs.String("data", os.Getenv("PICODE_EXT_DATA"), "data folder (default: PICODE_EXT_DATA)")
	parallel := fs.Int("parallel", 2, "runs at once")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *data == "" {
		return errors.New("serve needs --data or PICODE_EXT_DATA")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	s := &server{data: *data, exe: exe, sem: make(chan struct{}, max(1, *parallel)), runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	if err := os.MkdirAll(s.runDir(), 0o755); err != nil {
		return err
	}
	s.load()
	tok := make([]byte, 32)
	rand.Read(tok)
	s.token = hex.EncodeToString(tok)
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(*port))
	if err != nil {
		return err
	}
	defer ln.Close()
	s.landKey = make([]byte, 32)
	if _, err := rand.Read(s.landKey); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(s.data, landKeyFile), s.landKey, 0o600); err != nil {
		return err
	}
	info := serveInfo{Port: ln.Addr().(*net.TCPAddr).Port, Token: s.token, PID: os.Getpid()}
	b, _ := json.Marshal(info)
	if err := writeAtomic(filepath.Join(s.data, "serve.json"), b, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "flow serve on 127.0.0.1:%d\n", info.Port)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /runs", s.auth(s.start))
	mux.HandleFunc("GET /runs/{id}", s.auth(s.get))
	mux.HandleFunc("GET /runs", s.auth(s.list))
	mux.HandleFunc("GET /page/workspaces", s.pageWorkspaces)
	mux.HandleFunc("GET /page/board", s.page(s.pageBoard))
	mux.HandleFunc("GET /page/checks", s.page(s.pageChecks))
	mux.HandleFunc("GET /page/activity", s.page(s.pageActivity))
	mux.HandleFunc("POST /page/hooks", s.page(s.pageHooks))
	mux.HandleFunc("GET /page/queue", s.page(s.pageQueue))
	mux.HandleFunc("POST /page/queue", s.page(s.pageQueueChange))
	mux.HandleFunc("POST /page/run", s.page(s.pageRun))
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() { <-ctx.Done(); srv.Close() }()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *server) runDir() string { return filepath.Join(s.data, "runs") }

// load reads earlier runs; one still marked running was cut by a restart.
func (s *server) load() {
	ents, _ := os.ReadDir(s.runDir())
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(s.runDir(), e.Name()))
		if err != nil {
			continue
		}
		var r Run
		if json.Unmarshal(b, &r) != nil || r.ID == "" {
			continue
		}
		if r.State == "running" {
			r.State, r.Position = "interrupted", 0
			now := time.Now().UTC()
			r.EndedAt = &now
			s.save(&r)
		}
		s.runs[r.ID] = &r
	}
}

func (s *server) save(r *Run) {
	b, _ := json.Marshal(r)
	_ = writeAtomic(filepath.Join(s.runDir(), r.ID+".json"), b, 0o644)
}

func (s *server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Flow-Token")), []byte(s.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

type startReq struct {
	WorkDir        string   `json:"workDir"`
	Kind           string   `json:"kind"`
	Args           []string `json:"args"`
	Agent          string   `json:"agent,omitempty"` // the agent that asked, for a land through the core
	Workspace      string   `json:"workspace,omitempty"`
	Branch         string   `json:"branch,omitempty"`
	RequestID      string   `json:"requestId,omitempty"`
	ExpiresAt      int64    `json:"expiresAt,omitempty"`
	person         bool
	repository     string
	owner          string
	resolvedBranch string
}

func (s *server) start(w http.ResponseWriter, r *http.Request) {
	var req startReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || !runKinds[req.Kind] || !filepath.IsAbs(req.WorkDir) {
		http.Error(w, "need an absolute workDir and kind check, close or land", http.StatusBadRequest)
		return
	}
	for _, a := range req.Args {
		if !strings.HasPrefix(a, "--") || strings.ContainsAny(a, " \n") {
			http.Error(w, "args must be flags", http.StatusBadRequest)
			return
		}
	}
	if st, err := os.Stat(req.WorkDir); err != nil || !st.IsDir() {
		http.Error(w, "workDir is not a folder", http.StatusBadRequest)
		return
	}
	signature := r.Header.Get(landSignatureHeader)
	if signature == "" {
		req.Agent, req.RequestID, req.ExpiresAt = "", "", 0
	} else {
		proof, err := hex.DecodeString(signature)
		if err != nil || req.Kind != "land" || req.Agent == "" || len(s.landKey) == 0 ||
			!hmac.Equal(proof, landSignature(s.landKey, req)) {
			http.Error(w, "invalid land request signature", http.StatusForbidden)
			return
		}
		if !s.acceptLandRequest(req) {
			http.Error(w, "missing, expired or already used land request", http.StatusForbidden)
			return
		}
	}
	if req.Kind != "land" {
		if err := s.checkWorkspaceTrust(req.Workspace); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	if req.Kind == "land" {
		if req.Agent == "" {
			agent, err := landCaller(req.Workspace, req.WorkDir)
			if err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			req.Agent = agent
		}
		if err := s.prepareLand(&req); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	writeJSON(w, s.startRun(req))
}

// acceptLandRequest consumes a verified request ID for the lifetime of its proof.
func (s *server) acceptLandRequest(req startReq) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if req.RequestID == "" || req.ExpiresAt <= now.UnixMilli() || req.ExpiresAt > now.Add(landRequestTTL).UnixMilli() {
		return false
	}
	if s.landRequests == nil {
		s.landRequests = make(map[string]int64)
	}
	for id, expiry := range s.landRequests {
		if expiry <= now.UnixMilli() {
			delete(s.landRequests, id)
		}
	}
	if _, used := s.landRequests[req.RequestID]; used {
		return false
	}
	s.landRequests[req.RequestID] = now.Add(landRequestTTL).UnixMilli()
	return true
}

// startRun starts a run or returns a snapshot of an equivalent pending run.
func (s *server) startRun(req startReq) *Run {
	branch := req.resolvedBranch
	if req.Kind != "land" {
		branch = branchOf(req.WorkDir)
	}
	s.mu.Lock()
	if req.Kind == "land" {
		for _, pending := range s.lands[req.repository] {
			if pending.Branch == branch {
				snapshot := *pending
				s.mu.Unlock()
				return &snapshot
			}
		}
	}
	for _, x := range s.runs {
		if req.Kind != "land" && x.State == "running" && x.WorkDir == req.WorkDir && x.Kind == req.Kind && strings.Join(x.Args, " ") == strings.Join(req.Args, " ") {
			snapshot := *x
			s.mu.Unlock()
			return &snapshot
		}
	}
	id := time.Now().UTC().Format("20060102T150405") + "-" + randHex(3)
	run := &Run{ID: id, Kind: req.Kind, WorkDir: req.WorkDir, Branch: branch, Args: append([]string{}, req.Args...), Agent: req.Agent, Owner: req.owner, Workspace: req.Workspace, State: "running", StartedAt: time.Now().UTC()}
	s.runs[id] = run
	done := make(chan struct{})
	s.done[id] = done
	var previous chan struct{}
	if req.Kind == "land" {
		if s.lands == nil {
			s.lands = map[string][]*Run{}
		}
		queue := s.lands[req.repository]
		if len(queue) > 0 {
			previous = s.done[queue[len(queue)-1].ID]
		}
		run.Position = len(queue) + 1
		s.lands[req.repository] = append(queue, run)
	}
	snapshot := *run
	s.save(run)
	s.mu.Unlock()
	s.announce(run)
	go s.execute(run, done, previous, req, s.runCommand)
	return &snapshot
}

func (s *server) execute(run *Run, done, previous chan struct{}, request startReq, command func(*Run, startReq)) {
	if previous != nil {
		<-previous
	}
	s.mu.Lock()
	finished := *run
	s.mu.Unlock()
	defer func() {
		if failure := recover(); failure != nil {
			finished.ExitCode = 1
			finished.Stderr = fmt.Sprintf("run panicked: %v", failure)
		}
		now := time.Now().UTC()
		finished.State, finished.EndedAt, finished.Position = "done", &now, 0
		s.finishRun(run, done, request.repository, finished)
	}()
	s.sem <- struct{}{}
	defer func() { <-s.sem }()

	command(&finished, request)
}

func (s *server) runCommand(finished *Run, request startReq) {
	if request.Branch != "" {
		owner, err := namedLandOwner(finished.Workspace, request.Branch, finished.Agent, request.person)
		if err == nil && owner != finished.Owner {
			err = errors.New("the queued branch's ownership changed; start a new land")
		}
		if err != nil {
			finished.ExitCode, finished.Stderr = 1, err.Error()
			return
		}
	}
	if request.Branch == "" && request.RequestID != "" {
		if err := verifySelfLandOwner(finished.Workspace, finished.Branch, finished.Agent, request.repository); err != nil {
			finished.ExitCode, finished.Stderr = 1, err.Error()
			return
		}
	}
	args := append([]string{"--json"}, finished.Args...)
	var stdout, stderr bytes.Buffer
	var err error
	if err = s.checkWorkspaceTrust(finished.Workspace); err != nil {
		finished.ExitCode, finished.Stderr = 1, err.Error()
		return
	}
	if finished.Kind == "land" {
		// Keep Host API credentials in the server process.
		err = cmdLandWithTrust(finished.WorkDir, finished.Workspace, finished.Agent, finished.ID, args, &stdout, s.reportTrustRefusal)
	} else {
		cmd := exec.Command(s.exe, append([]string{finished.Kind}, args...)...)
		cmd.Dir = finished.WorkDir
		cmd.Env = childenv.Flow()
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err = cmd.Run()
	}
	if err != nil {
		var landExit exitError
		var childExit *exec.ExitError
		switch {
		case errors.As(err, &landExit):
			finished.ExitCode = landExit.code
		case errors.As(err, &childExit):
			finished.ExitCode = childExit.ExitCode()
		default:
			finished.ExitCode = 1
			if stderr.Len() == 0 {
				stderr.WriteString(err.Error())
			}
		}
	}
	if out := bytes.TrimSpace(stdout.Bytes()); json.Valid(out) {
		finished.Result = out
	}
	finished.Stderr = strings.Join(lastLines(strings.TrimSpace(stderr.String()), 20), "\n")
}

func (s *server) finishRun(run *Run, done chan struct{}, repository string, finished Run) {
	s.mu.Lock()
	*run = finished
	if finished.Kind == "land" {
		queue := s.lands[repository][1:]
		if len(queue) == 0 {
			delete(s.lands, repository)
		} else {
			for i, next := range queue {
				next.Position = i + 1
			}
			s.lands[repository] = queue
		}
	}
	s.save(run)
	delete(s.done, finished.ID)
	close(done)
	s.mu.Unlock()
	s.announce(run)
	if host := hostapi.FromEnv(); finished.Kind == "land" && host != nil {
		go func() {
			// Requester, live-owner lookup, then owner each have the host's
			// network timeout. A slow requester cannot exhaust the whole budget.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if failure := notifyLand(ctx, host, &finished); failure != "" {
				s.mu.Lock()
				run.ReceiptError = failure
				s.save(run)
				s.mu.Unlock()
				s.announce(run)
			}
		}()
	}
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	if wait > 50 {
		wait = 50
	}
	s.mu.Lock()
	run, ok := s.runs[id]
	done := s.done[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "no such run", http.StatusNotFound)
		return
	}
	if done != nil && wait > 0 {
		select {
		case <-done:
		case <-time.After(time.Duration(wait) * time.Second):
		case <-r.Context().Done():
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, run)
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	dir := r.URL.Query().Get("workDir")
	s.mu.Lock()
	out := []*Run{}
	for _, x := range s.runs {
		if dir == "" || x.WorkDir == dir {
			snapshot := *x
			out = append(out, &snapshot)
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	if len(out) > 50 {
		out = out[:50]
	}
	writeJSON(w, out)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp-" + randHex(4)
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

// announce tells open Dev flow pages a run started or ended, so they read
// again instead of waiting for their next look.
func (s *server) announce(run *Run) {
	if h := hostapi.FromEnv(); h != nil {
		s.mu.Lock()
		data := map[string]any{"id": run.ID, "kind": run.Kind, "state": run.State, "workDir": run.WorkDir}
		s.mu.Unlock()
		go h.Publish("runs", data)
	}
}
