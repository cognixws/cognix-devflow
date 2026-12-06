package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

func TestLandSubmissionReturnsFirstPosition(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/runs" {
			t.Errorf("submission must not wait: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(Run{ID: "land-1", Kind: "land", State: "running", Position: 1})
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	data := t.TempDir()
	info, _ := json.Marshal(serveInfo{Port: port})
	if err := os.WriteFile(filepath.Join(data, "serve.json"), info, 0600); err != nil {
		t.Fatal(err)
	}
	result := submitRun(data, startReq{Kind: "land"})
	if result.IsError || result.StructuredContent["position"] != 1 || result.StructuredContent["run"] != "land-1" {
		t.Fatalf("submission: %+v", result)
	}
}

func TestLandReceiptReadsBeyondTailAndIgnoresUnknownRecords(t *testing.T) {
	hash := strings.Repeat("a", 40)
	valid := fmt.Sprintf(`%s{"version":1,"branch":"feat/a","status":"landed","revision":"%s"}`, landReceiptPrefix, hash)
	tests := []struct{ name, log, want string }{
		{"legacy", "land: main moved", ""},
		{"wrong branch", strings.Replace(valid, "feat/a", "feat/b", 1), ""},
		{"wrong version", strings.Replace(valid, ":1", ":2", 1), ""},
		{"malformed revision", strings.Replace(valid, hash, "deadbeef", 1), ""},
		{"full transcript", strings.Repeat("x", 128*1024) + "\n" + valid + "\n" + strings.Repeat("push output\n", 100), hash},
	}
	for _, row := range tests {
		t.Run(row.name, func(t *testing.T) {
			record := decodeLandReceipt(strings.NewReader(row.log), "feat/a")
			if row.want == "" {
				if record != nil {
					t.Fatalf("unexpected receipt: %+v", record)
				}
				return
			}
			if record == nil || record.Revision != row.want {
				t.Fatalf("wrong receipt: %+v", record)
			}
		})
	}
}

func TestLandedReceiptKeepsRevisionWithReason(t *testing.T) {
	revision := strings.Repeat("a", 40)
	receipt := landReceipt{Status: "landed", Revision: revision, Reason: "Already integrated."}
	if got := receipt.summary("feat/a"); got != "Already integrated.\nIntegrated revision: "+revision {
		t.Fatalf("wrong summary: %s", got)
	}
}

func TestLandReceiptExceedsReadBuffer(t *testing.T) {
	reason := strings.Repeat("conflicting-path.txt ", 5000)
	raw, err := json.Marshal(landReceipt{Version: 1, Branch: "feat/a", Status: "conflict", Reason: reason})
	if err != nil {
		t.Fatal(err)
	}
	receipt := decodeLandReceipt(strings.NewReader(landReceiptPrefix+string(raw)+"\n"), "feat/a")
	if receipt == nil || receipt.Reason != reason {
		t.Fatal("lost the long receipt")
	}
}

func TestLandReceiptRecoversTestsFromCloseTranscript(t *testing.T) {
	log := "--- FAIL: TestClose (0.01s)\n✖ closes the branch (3.0ms)\nnot ok 7 - closes the branch\nnot ok 8 - pending # TODO\n"
	log += landReceiptPrefix + `{"version":1,"branch":"feat/a","status":"failed","reason":"make close FAILED"}` + "\n"
	record := decodeLandReceipt(strings.NewReader(log), "feat/a")
	if record == nil || !reflect.DeepEqual(record.Tests, []string{"TestClose", "closes the branch"}) {
		t.Fatalf("wrong close receipt: %+v", record)
	}
}

func TestLandReceiptDecisionTable(t *testing.T) {
	for _, status := range []string{"landed", "failed", "conflict", "timeout", "cancelled"} {
		for _, requesterLive := range []bool{false, true} {
			for _, ownerLive := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/requester-%t/owner-%t", status, requesterLive, ownerLive), func(t *testing.T) {
					testLandReceiptDelivery(t, status, requesterLive, ownerLive, "requester")
				})
			}
		}
	}
	t.Run("same agent", func(t *testing.T) { testLandReceiptDelivery(t, "failed", true, true, "owner") })
	t.Run("person inbox", func(t *testing.T) { testLandReceiptDelivery(t, "failed", false, true, "") })
}

func testLandReceiptDelivery(t *testing.T, status string, requesterLive, ownerLive bool, requester string) {
	deliveries := make(chan map[string]string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ext/v1/agents":
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []hostapi.Agent{
				{ID: "requester", Running: requesterLive}, {ID: "owner", Running: ownerLive},
			}})
			return
		case "/api/ext/v1/messages", "/api/ext/v1/inbox":
			var delivery map[string]string
			_ = json.NewDecoder(r.Body).Decode(&delivery)
			deliveries <- delivery
		default:
			t.Errorf("unexpected host endpoint %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("PICODE_URL", server.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	recipe := landReceipt{Status: status, Reason: "exact reason", GateLog: "/repo/var/land.log", Tests: []string{"TestBadTree"}}
	run := Run{ID: "run", Workspace: "workspace", Branch: "branch", Kind: "land", Agent: requester, Owner: "owner", ExitCode: 1}
	if status == "landed" {
		recipe = landReceipt{Status: status, Revision: strings.Repeat("a", 40)}
		run.ExitCode = 0
	}
	summary := recipe.summary(run.Branch)
	run.Result, _ = json.Marshal(landOut{OK: status == "landed", Receipt: &recipe, Log: "/run.log", Next: summary})
	if err := notifyLand(context.Background(), hostapi.FromEnv(), &run); err != "" {
		t.Fatal(err)
	}
	close(deliveries)
	var got []string
	for delivery := range deliveries {
		recipient, text := delivery["to"], delivery["text"]
		if recipient == "" {
			recipient, text = "inbox", delivery["body"]
		}
		got = append(got, recipient)
		if !strings.Contains(text, summary) || !strings.Contains(text, "/run.log") {
			t.Fatalf("incomplete receipt to %s: %s", recipient, text)
		}
	}
	var want []string
	if requester != "" {
		want = append(want, requester)
	}
	if requester == "" {
		want = append(want, "inbox")
	}
	if ownerLive && requester != "owner" && status != "landed" {
		want = append(want, "owner")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recipients = %v, want %v", got, want)
	}
}
