package main

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cognixws/cognix-devflow/internal/childenv"
	"github.com/cognixws/cognix-devflow/internal/group"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
	"github.com/cognixws/cognix-devflow/internal/runner"
)

// Run is one long command the background process ran for an agent or a
// person: check, close or land in a checkout.
type Run struct {
	owners map[string]string // branch recipients for this live batch only

	Branches []string `json:"branches,omitempty"`
	// In answers only, never in a run's file.
	QueueInfo  *queueInfo `json:"queueInfo,omitempty"`
	Runs       []runLine  `json:"runs,omitempty"`
	StatusNext string     `json:"statusNext,omitempty"`
	Now        *progress  `json:"now,omitempty"`
	Note       string     `json:"note,omitempty"`

	person       bool            // only the requester may share a pending run
	resume       *resume         // while a check or close runs; see resume.go
	cut          bool            // stopped with the process: it has no result
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	WorkDir      string          `json:"workDir"`
	Branch       string          `json:"branch,omitempty"`
	Agent        string          `json:"agent,omitempty"`
	Workspace    string          `json:"workspace,omitempty"`
	Owner        string          `json:"owner,omitempty"`
	Position     int             `json:"position,omitempty"`    // in its list: 0 for a check or close that runs, 1 for a land
	CancelledBy  string          `json:"cancelledBy,omitempty"` // the agent's name; "" for the person
	ReceiptError string          `json:"receiptError,omitempty"`
	Args         []string        `json:"args"`
	State        string          `json:"state"` // running (or waiting to) | done | cancelled | interrupted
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
	exe            string
	places         int                // checks and closes that run at once
	askPause       time.Duration      // 0: askAgain
	taken          int                // how many of them run
	workNews       chan struct{}      // a run started, moved or ended; see work.go
	waiting        []*Run             // the checks and closes that wait, in order
	active         map[string]*active // the runs that have not ended
	mu             sync.Mutex
	trustMu        sync.Mutex
	unsavedReviews map[string]bool
	runs           map[string]*Run
	done           map[string]chan struct{}
	lands          map[string][]*Run
	life           context.Context // ends when the process is told to stop
	end            context.CancelFunc
	left           []*leftover            // commands of an earlier process
	children       map[*os.Process]string // and the run of each
}

// serveInfo is what tool calls read to reach the process.
type serveInfo struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func cmdServe(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	port := fs.Int("port", envInt("PICODE_EXT_PORT", 0), "loopback port (default: PICODE_EXT_PORT or any free port)")
	data := fs.String("data", os.Getenv("PICODE_EXT_DATA"), "data folder (default: PICODE_EXT_DATA)")
	parallel := fs.Int("parallel", 0, "checks and closes at once (default: the extension's setting)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *data == "" {
		return errors.New("serve needs --data or PICODE_EXT_DATA")
	}
	// Its commands run in other folders and write there.
	if abs, err := filepath.Abs(*data); err == nil {
		*data = abs
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	s := &server{data: *data, exe: exe, places: *parallel, workNews: make(chan struct{}, 1), runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	s.life, s.end = context.WithCancel(context.Background())
	s.life = group.With(s.life, group.Life{Records: s.recordsDir(), End: s.end})
	if err := os.MkdirAll(s.runDir(), 0o755); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if os.Getenv("PICODE_EXT_PORT") != "" { // started by COGNIX[WS]: it ends with it
		watchParent(ctx, stop, os.Getppid())
	}
	lock, err := lockData(ctx, s.data, lockWait)
	if err != nil {
		return err
	}
	defer lock.Close()
	tok := make([]byte, 32)
	rand.Read(tok)
	s.token = hex.EncodeToString(tok)
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(*port))
	if err != nil {
		return err
	}
	defer ln.Close()
	// Only a start that can serve reads the runs: it counts as one resume.
	left, err := group.Take(s.recordsDir())
	if err != nil {
		return err
	}
	for _, r := range left {
		s.left = append(s.left, &leftover{r, make(chan struct{})})
	}
	cut := s.load()
	if s.places < 1 {
		s.places = defaultPlaces
		if host := hostapi.FromEnv(); host != nil {
			s.places = 1
			go s.askPlaces(host)
		}
	}
	if host := hostapi.FromEnv(); host != nil {
		go newWork(s, host).show(s.life)
	}
	info := serveInfo{Port: ln.Addr().(*net.TCPAddr).Port, Token: s.token, PID: os.Getpid()}
	b, _ := json.Marshal(info)
	if err := writeAtomic(filepath.Join(s.data, "serve.json"), b, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "flow serve on 127.0.0.1:%d\n", info.Port)
	srv := &http.Server{Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go s.settle()
	s.goOn(cut)
	go func() {
		select {
		case <-ctx.Done():
		case <-s.life.Done(): // see errTookOver
		}
		s.stopRuns()
		srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if ctx.Err() == nil {
		return errTookOver
	}
	return nil
}

// errTookOver ends a process that finds another start has taken the commands it
// runs. The lock on the data folder prevents that, unless somebody removed its
// file. This process accepts no result any more, so it must not stay and answer.
var errTookOver = errors.New("Another start took over this data folder, so this process ends.")

// routes are the calls the daemon and the agents' tools make to the process.
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /runs", s.auth(s.start))
	mux.HandleFunc("GET /page/workspaces", s.pageWorkspaces)
	mux.HandleFunc("GET /page/board", s.page(s.pageBoard))
	mux.HandleFunc("GET /page/checks", s.page(s.pageChecks))
	mux.HandleFunc("GET /page/activity", s.page(s.pageActivity))
	mux.HandleFunc("POST /page/hooks", s.page(s.pageHooks))
	mux.HandleFunc("GET /page/queue", s.page(s.pageQueue))
	mux.HandleFunc("POST /page/queue", s.page(s.pageQueueChange))
	mux.HandleFunc("POST /page/run", s.page(s.pageRun))
	mux.HandleFunc("POST /page/runs", s.page(s.pageRunChange))
	mux.HandleFunc("POST /check/start", s.checkStart)
	mux.HandleFunc("POST /check/cancel", s.checkCancel)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	return mux
}

func (s *server) runDir() string { return filepath.Join(s.data, "runs") }

// load reads earlier runs. One still marked running was cut by a restart: it
// returns those that can go on and marks the others interrupted.
func (s *server) load() (cut []*Run) {
	now := time.Now().UTC()
	ents, _ := os.ReadDir(s.runDir())
	for _, e := range ents {
		if filepath.Ext(e.Name()) != ".json" {
			continue // left by a write that was cut: the run's file is whole
		}
		b, err := os.ReadFile(filepath.Join(s.runDir(), e.Name()))
		if err != nil {
			continue
		}
		r, ok := readRun(b)
		if !ok {
			continue
		}
		switch {
		case r.resumable(now):
			r.resume.Times++
			r.person = r.resume.Person
			s.save(r)
			cut = append(cut, r)
		case r.State == "running":
			r.State, r.Position, r.EndedAt = "interrupted", 0, &now
			if a := r.resume; a != nil && a.Review != nil && r.Kind == "close" {
				// It can have passed: the next close of the commit reads it.
				r.resume = &resume{Review: a.Review}
			} else {
				r.resume = nil
			}
			s.save(r)
		}
		s.runs[r.ID] = r
	}
	return cut
}

// save writes a run's file, which holds all that a next start knows of it.
func (s *server) save(r *Run) {
	if r.State != "running" {
		_ = os.Remove(s.nowPath(r.ID))
	}
	if r.State != "running" && r.State != "cancelled" { // see adoptGenerated
		_ = os.Remove(s.generatingPath(r.ID))
	}
	b, _ := json.Marshal(savedRun{r, r.resume})
	_ = writeAtomic(filepath.Join(s.runDir(), r.ID+".json"), b, 0o600)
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
	target   string
	branches []string
	members  []startReq

	WorkDir        string   `json:"workDir"`
	Kind           string   `json:"kind"`
	Args           []string `json:"args"`
	Agent          string   `json:"agent,omitempty"` // the verified requester
	Workspace      string   `json:"workspace,omitempty"`
	Branch         string   `json:"branch,omitempty"`
	RequestID      string   `json:"-"`
	proof          string
	waitID         string
	admitted       *hostapi.Project
	person         bool
	repository     string
	owner          string
	resolvedBranch string
}

func (s *server) start(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	var body struct{ Kind string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || !runKinds[body.Kind] && !slices.Contains([]string{"wait", "status", "cancel", "next"}, body.Kind) {
		http.Error(w, "need kind check, close, land, wait, cancel or next", http.StatusBadRequest)
		return
	}
	req, err := verifiedStart(r.Context(), body.Kind, r.Header.Get(proofHeader))
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	switch req.Kind {
	case "status":
		writeJSON(w, Run{QueueInfo: s.discover(req.WorkDir, req.Workspace), Runs: s.actionable(s.actor(req.Agent, req.Workspace)), StatusNext: s.statusNext(req)})
		return
	case "cancel", "next":
		act := s.cancel
		if req.Kind == "next" {
			act = s.next
		}
		run, err := act(req.waitID, s.actor(req.Agent, req.Workspace))
		if errors.Is(err, errNoRun) {
			http.Error(w, err.Error(), http.StatusNotFound)
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
		} else {
			writeJSON(w, run)
		}
		return
	}
	if req.Kind == "wait" {
		s.waitForRun(w, r, req.waitID, req.Agent, req.Workspace, started)
		return
	}
	if !filepath.IsAbs(req.WorkDir) {
		http.Error(w, "need an absolute workDir", http.StatusBadRequest)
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
	if req.Kind != "land" {
		if req.Branch != "" {
			http.Error(w, "branch selection is only available for land", http.StatusBadRequest)
			return
		}
		project, err := s.workspaceProject(req.Workspace)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		req.admitted = &project
	}
	if req.Kind == "land" {
		if err := s.prepareRequest(&req); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	var info *queueInfo
	if req.Kind == "land" {
		info = s.discover(req.WorkDir, req.Workspace)
		if len(req.members) > 1 && (info == nil || len(req.members) > info.BatchMax) {
			http.Error(w, "The trusted project queue cannot accept this batch size.", http.StatusConflict)
			return
		}
	}
	// Admission and waiting share one request so the proof is consumed once.
	if r.Context().Err() != nil || time.Since(started) >= 45*time.Second {
		http.Error(w, "admission took too long; no run started", http.StatusRequestTimeout)
		return
	}
	run := s.startRun(req)
	if req.Kind == "land" {
		if req.resolvedBranch != run.Branch || !slices.Equal(req.branches, run.Branches) {
			http.Error(w, "a requested branch is already queued", http.StatusConflict)
			return
		}
		run.QueueInfo = info
		if info != nil {
			info.Ready = slices.DeleteFunc(info.Ready, func(b string) bool { return slices.Contains(run.landNames(), b) })
		}
	}
	if run.Agent != req.Agent || run.Workspace != req.Workspace || run.person {
		// Preserve deduplication without returning another caller's run ID.
		http.Error(w, "another "+req.Kind+" is already pending for this checkout", http.StatusConflict)
		return
	}
	if req.Kind != "land" && r.URL.Query().Get("wait") != "" {
		s.waitForRun(w, r, run.ID, req.Agent, req.Workspace, started)
		return
	}
	writeJSON(w, run)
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
			if slices.Contains(pending.landNames(), branch) || slices.ContainsFunc(req.branches, func(b string) bool { return slices.Contains(pending.landNames(), b) }) {
				snapshot := *pending
				s.mu.Unlock()
				return &snapshot
			}
		}
	}
	for _, x := range s.runs {
		if req.Kind != "land" && (req.Kind != "close" || x.Workspace == req.Workspace && x.Agent == req.Agent && x.person == req.person) && x.State == "running" && x.WorkDir == req.WorkDir && x.Kind == req.Kind && strings.Join(x.Args, " ") == strings.Join(req.Args, " ") {
			snapshot := *x
			s.mu.Unlock()
			return &snapshot
		}
	}
	id := time.Now().UTC().Format("20060102T150405") + "-" + randHex(3)
	run := &Run{Branches: req.branches, person: req.person, ID: id, Kind: req.Kind, WorkDir: req.WorkDir, Branch: branch, Args: append([]string{}, req.Args...), Agent: req.Agent, Owner: req.owner, Workspace: req.Workspace, State: "running", StartedAt: time.Now().UTC()}
	if len(req.members) > 0 {
		run.owners = map[string]string{}
		for _, m := range req.members {
			run.owners[m.Branch] = m.owner
		}
	}
	if req.Kind != "land" {
		run.resume = &resume{Person: req.person, Project: req.admitted}
	}
	s.runs[id] = run
	done := make(chan struct{})
	s.done[id] = done
	var turn chan struct{} // nil: at once
	if req.Kind == "land" {
		s.enter(run)
		if s.lands == nil {
			s.lands = map[string][]*Run{}
		}
		queue := s.lands[req.repository]
		if len(queue) > 0 {
			turn = s.done[queue[len(queue)-1].ID]
		}
		run.Position = len(queue) + 1
		s.lands[req.repository] = append(queue, run)
	} else {
		turn = s.queue(run).turn
		s.callNext()
	}
	snapshot := *run
	s.save(run)
	s.mu.Unlock()
	s.announce(run)
	go s.execute(run, done, turn, req, s.runCommand)
	return &snapshot
}

// execute runs a run once turn is closed: a place for a check or close, the end
// of the land before it for a land.
func (s *server) execute(run *Run, done, turn chan struct{}, request startReq, command func(*Run, startReq)) {
	s.mu.Lock()
	ctx := s.enter(run).ctx
	s.mu.Unlock()
	defer s.leave(run.ID)
	if turn != nil {
		select {
		case <-turn:
		case <-ctx.Done():
		}
	}
	s.mu.Lock()
	finished := *run
	s.mu.Unlock()
	defer func() {
		if failure := recover(); failure != nil {
			finished.ExitCode = 1
			finished.Stderr = fmt.Sprintf("run panicked: %v", failure)
		}
		if finished.cut {
			return // cancelled, or its file still says running: the next start decides
		}
		now := time.Now().UTC()
		finished.State, finished.EndedAt, finished.Position, finished.resume = "done", &now, 0, finished.unnamed()
		s.finishRun(run, done, request.repository, finished)
	}()
	if ctx.Err() != nil {
		finished.cut = true
		return
	}

	command(&finished, request)
}

func (s *server) runCommand(finished *Run, request startReq) {
	dirs := []string{finished.WorkDir}
	for _, m := range request.members {
		dirs = append(dirs, m.WorkDir)
	}
	err := s.awaitCancelled(finished.ID, dirs...)
	if err == nil {
		err = s.awaitLeft(s.during(finished.ID), finished.Kind, dirs...)
	}
	if err != nil {
		finished.cut = err == errStopped
		finished.ExitCode, finished.Stderr = 1, err.Error()
		return
	}
	if len(request.members) > 1 {
		if err := s.runBatch(finished, request); err != nil {
			finished.cut = s.isStopping()
			finished.ExitCode, finished.Stderr = 1, err.Error()
		}
		return
	}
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
	if finished.Kind == "land" && request.Branch == "" && request.RequestID != "" {
		if err := verifySelfLandOwner(finished.Workspace, finished.Branch, finished.Agent, request.repository); err != nil {
			finished.ExitCode, finished.Stderr = 1, err.Error()
			return
		}
	}
	args := append([]string{"--json"}, finished.Args...)
	var stdout, stderr bytes.Buffer
	var child func(args ...string) error // runs a check or close command
	during := s.during(finished.ID)
	project, err := s.waitProject(during, finished.Workspace)
	if err != nil {
		finished.cut = during.Err() != nil // cancelled or stopped while it waited for the app
		finished.ExitCode, finished.Stderr = 1, err.Error()
		return
	}
	if finished.Kind == "land" {
		// Keep Host API credentials in the server process.
		err = cmdLandWithTrust(s.info(finished).in(s.lifetime()), finished.WorkDir, finished.Workspace, finished.Agent, finished.ID, args, &stdout, s.reportTrustRefusal)
		if err != nil && s.isStopping() {
			finished.cut = true // cut before it could land, or no longer sure
			return
		}
	} else {
		env := append(childenv.Flow(), runID+"="+finished.ID, nowFile+"="+s.nowPath(finished.ID))
		if finished.Kind == "close" {
			s.adoptGenerated(finished)
			env = append(env, generatingMark+"="+s.generatingPath(finished.ID))
			marker, err := closeMarker()
			if err != nil {
				finished.ExitCode, finished.Stderr = 1, "Cannot mark active close: "+err.Error()
				return
			}
			defer removeMarker(marker)
			env = append(env, "PICODE_CLOSE_MARKER="+filepath.Base(marker.Name()))
		}
		child = func(args ...string) (err error) {
			stdout.Reset()
			stderr.Reset()
			cmd := exec.Command(s.exe, append([]string{finished.Kind}, args...)...)
			cmd.Dir = finished.WorkDir
			cmd.Env = slices.Clone(env)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			_ = os.Remove(s.nowPath(finished.ID)) // left by a kill: it names a check that is over
			end := s.follow(finished, waitLine(project))
			finished.cut, err = s.runChild(finished.ID, cmd)
			end()
			if sig := runner.Killed(err); sig != "" {
				// It left no result, and nothing it printed says why.
				fmt.Fprintf(&stderr, "\nThe %s was killed (%s) before it ended, so it has no result. Start it again.", finished.Kind, sig)
			}
			return err
		}
		if err = child(args...); finished.cut {
			return
		}
	}
	if err != nil {
		var landExit exitError
		var childExit *exec.ExitError
		switch {
		case errors.As(err, &landExit):
			finished.ExitCode = landExit.code
		case errors.As(err, &childExit):
			finished.ExitCode = max(1, childExit.ExitCode()) // -1 when it was killed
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
	if finished.Kind == "close" && (finished.ExitCode == 0 || finished.ExitCode == reviewPending) {
		s.checkReview(finished, request, project, func(out *closeOut) error {
			err := child("--json", "--after-review")
			return finished.afterReview(out, stdout.Bytes(), stderr.String(), err)
		})
	}
}

func (s *server) finishRun(run *Run, done chan struct{}, repository string, finished Run) {
	s.mu.Lock()
	if run.State == "cancelled" {
		s.mu.Unlock()
		return // it was first: this result counts for nothing
	}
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

func (s *server) waitForRun(w http.ResponseWriter, r *http.Request, id, agent, workspace string, started time.Time) {
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	// Admission and the wait share one request. Keep the executor's
	// response margin even when the host was slow to verify ownership.
	remaining := time.Duration(min(40, max(0, wait)))*time.Second - time.Since(started)
	s.mu.Lock()
	run, ok := s.runs[id]
	ok = ok && !run.person && run.Agent == agent && run.Workspace == workspace
	done := s.done[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if done != nil && remaining > 0 {
		select {
		case <-done:
		case <-time.After(remaining):
		case <-r.Context().Done():
		}
	}
	s.mu.Lock()
	snapshot := *run
	s.mu.Unlock()
	snapshot.Now = s.now(&snapshot)
	if snapshot.Kind == "land" && snapshot.State == "running" {
		snapshot.QueueInfo = s.discover(snapshot.WorkDir, snapshot.Workspace)
	}
	writeJSON(w, &snapshot)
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
	s.tellWork()
	if h := hostapi.FromEnv(); h != nil {
		s.mu.Lock()
		data := map[string]any{"id": run.ID, "kind": run.Kind, "state": run.State, "workDir": run.WorkDir}
		s.mu.Unlock()
		go h.Publish("runs", data)
	}
}
