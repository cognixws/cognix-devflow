package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// Simulate the daemon. No executor secret or queue token can create proof.
var testProofs sync.Map

func issueProof(req startReq, args map[string]any) string {
	proof := randHex(32)
	if args == nil {
		args = map[string]any{}
		if req.Branch != "" {
			args["branch"] = req.Branch
		}
	}
	testProofs.Store(proof, map[string]any{"requestId": req.RequestID, "agent": req.Agent, "workspace": req.Workspace, "workDir": req.WorkDir, "capability": "flow", "tool": req.Kind, "arguments": args})
	return proof
}

func verifyProof(w http.ResponseWriter, r *http.Request) {
	var body struct{ CallerProof string }
	if r.Method != http.MethodPost || r.Header.Get("X-PiCode-Extension-Token") != "test" || json.NewDecoder(r.Body).Decode(&body) != nil {
		w.WriteHeader(401)
		return
	}
	claims, ok := testProofs.LoadAndDelete(body.CallerProof)
	if !ok {
		w.WriteHeader(403)
		return
	}
	writeJSON(w, claims)
}

func TestCloseCallerProof(t *testing.T) {
	dir := repo(t)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/tool-caller/verify":
			verifyProof(w, r)
		case "/api/ext/v1/workspaces/w1/project":
			writeJSON(w, hostapi.Project{Trusted: true, Found: true})
		default:
			w.WriteHeader(404)
		}
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	s := &server{data: t.TempDir(), exe: "/bin/true", sem: make(chan struct{}, 1), runs: map[string]*Run{}, done: map[string]chan struct{}{}}
	if err := os.MkdirAll(s.runDir(), 0700); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /runs", s.auth(s.start))
	mux.HandleFunc("GET /runs/{id}", s.auth(s.get))
	proc := httptest.NewServer(mux)
	defer proc.Close()
	port, _ := strconv.Atoi(strings.Split(proc.URL, ":")[2])
	info := serveInfo{Port: port, Token: "queue"}
	s.token = info.Token
	req := startReq{Kind: "close", WorkDir: dir, Workspace: "w1", Agent: "a1", RequestID: "one"}
	wrong := req
	wrong.Kind = "land"
	valid := issueProof(req, map[string]any{"strict": true})
	forged := req
	forged.Workspace = "other"
	forged.Agent = "other"
	forged.Args = []string{"--json=false"}
	for _, proof := range []string{"", info.Token, issueProof(wrong, nil), issueProof(req, map[string]any{"strict": "no"})} {
		if _, err := call(info, "POST", "/runs", forged, proof); err == nil {
			t.Errorf("accepted missing, forged or wrong proof")
		}
	}
	admitted, err := call(info, "POST", "/runs", forged, valid)
	if err != nil || admitted.Workspace != "w1" || admitted.Agent != "a1" || strings.Join(admitted.Args, " ") != "--strict" {
		t.Fatalf("did not use verified claims: %+v %v", admitted, err)
	}
	if _, err := call(info, "POST", "/runs", req, valid); err == nil {
		t.Error("replay")
	}
	recorded, err := call(info, "GET", "/runs/"+admitted.ID+"?wait=5", nil, "")
	if err != nil || recorded.State != "done" {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.runDir(), admitted.ID+".json"))
	if err != nil || strings.Contains(string(b), valid) {
		t.Fatal("persisted proof", err)
	}
}

func TestCloseReviewTrustNotice(t *testing.T) {
	old, _ := contract.Parse([]byte(`{"flow":1}`))
	current, _ := contract.Parse([]byte(reviewSection))
	if got := describeTrustChanges(old, current); !strings.Contains(got, "quota") {
		t.Fatal(got)
	}
}
