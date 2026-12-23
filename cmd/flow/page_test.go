package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPersonPageActions(t *testing.T) {
	for _, row := range []struct {
		name, identity string
		marker         []string
		status         int
	}{
		{"released host omits version", "{}", nil, 400},
		{"API 29", `{"hostApiVersion":29}`, nil, 400},
		{"API 30 exact marker", `{"hostApiVersion":30}`, []string{"1"}, 400},
		{"API 30 missing marker", `{"hostApiVersion":30}`, nil, 403},
		{"API 30 incorrect marker", `{"hostApiVersion":30}`, []string{"true"}, 403},
		{"API 30 duplicate marker", `{"hostApiVersion":30}`, []string{"1", "1"}, 403},
		{"API 31 joined markers", `{"hostApiVersion":31}`, []string{"1, 1"}, 403},
		{"host unavailable", "", []string{"1"}, 502},
	} {
		t.Run(row.name, func(t *testing.T) {
			var lookups atomic.Int32
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ext/v1/me":
					if row.identity == "" {
						w.WriteHeader(500)
					} else {
						fmt.Fprint(w, row.identity)
					}
				case "/api/ext/v1/workspaces":
					lookups.Add(1)
					fmt.Fprint(w, `{"workspaces":[{"id":"w1"}]}`)
				default:
					t.Errorf("unexpected host request %s", r.URL.Path)
				}
			}))
			defer host.Close()
			t.Setenv("PICODE_URL", host.URL)
			t.Setenv("PICODE_EXT_TOKEN", "test")
			t.Setenv("PICODE_EXT_PROXY_SECRET", "relay")
			s := &server{}
			for path, handler := range map[string]func(http.ResponseWriter, *http.Request, pageWorkspace){
				"run": s.pageRun, "hooks": s.pageHooks, "queue": s.pageQueueChange, "runs": s.pageRunChange,
			} {
				req := httptest.NewRequest("POST", "/page/"+path+"?workspace=w1", strings.NewReader("{"))
				req.Header.Set("X-PiCode-Proxy-Secret", "relay")
				for _, value := range row.marker {
					req.Header.Add("X-PiCode-Person", value)
				}
				rec := httptest.NewRecorder()
				s.page(handler)(rec, req)
				if rec.Code != row.status {
					t.Errorf("%s: got %d, want %d (%s)", path, rec.Code, row.status, rec.Body)
				}
			}
			wantLookups := int32(0)
			if row.status == 400 {
				wantLookups = 4
			}
			if lookups.Load() != wantLookups {
				t.Errorf("workspace lookups before authorization: got %d, want %d", lookups.Load(), wantLookups)
			}
		})
	}
}

func TestPageReadWithoutPersonMarker(t *testing.T) {
	var identityRead atomic.Bool
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ext/v1/me" {
			identityRead.Store(true)
			fmt.Fprint(w, `{"hostApiVersion":30}`)
			return
		}
		fmt.Fprint(w, `{"workspaces":[{"id":"w1"}]}`)
	}))
	defer host.Close()
	t.Setenv("PICODE_URL", host.URL)
	t.Setenv("PICODE_EXT_TOKEN", "test")
	t.Setenv("PICODE_EXT_PROXY_SECRET", "relay")
	s := &server{}
	req := httptest.NewRequest("GET", "/page/queue?workspace=w1", nil)
	req.Header.Set("X-PiCode-Proxy-Secret", "relay")
	rec := httptest.NewRecorder()
	s.page(func(w http.ResponseWriter, _ *http.Request, _ pageWorkspace) {
		w.WriteHeader(http.StatusNoContent)
	})(rec, req)
	if rec.Code != http.StatusNoContent || identityRead.Load() {
		t.Fatalf("read changed: status %d, identity read %v", rec.Code, identityRead.Load())
	}
}
