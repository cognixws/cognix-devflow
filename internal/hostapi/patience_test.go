package hostapi

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A client for a run waits for an app that does not answer. It never waits
// for a refusal, and it never repeats a request the app may have acted on.
func TestPatientClient(t *testing.T) {
	patience, pause := Patience, Pause
	Patience, Pause = 400*time.Millisecond, 5*time.Millisecond
	defer func() { Patience, Pause = patience, pause }()

	cut := func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}
	for _, tc := range []struct {
		name  string
		plain bool
		post  bool
		// answer says how try n is answered: a status, or 0 to cut the line.
		answer func(n int32) int
		tries  int32 // 0: more than two
		away   bool
		ok     bool
	}{
		{"read, line cut twice", false, false, func(n int32) int { return map[bool]int{true: 0, false: 200}[n < 3] }, 3, false, true},
		{"read, app starting", false, false, func(n int32) int { return map[bool]int{true: 503, false: 200}[n < 3] }, 3, false, true},
		{"read, refused", false, false, func(int32) int { return 403 }, 1, false, false},
		{"read, unknown", false, false, func(int32) int { return 404 }, 1, false, false},
		{"read, away for longer", false, false, func(int32) int { return 0 }, 0, true, false},
		{"read by the page", true, false, func(int32) int { return 0 }, 1, false, false},
		{"start, line cut after it was sent", false, true, func(int32) int { return 0 }, 1, false, false},
		{"start, the provider did not accept", false, true, func(int32) int { return 502 }, 1, false, false},
		{"start, accepted", false, true, func(int32) int { return 201 }, 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tries atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				code := tc.answer(tries.Add(1))
				if code == 0 {
					cut(w)
					return
				}
				w.WriteHeader(code)
				w.Write([]byte(`{"run":{"id":"review_1"},"providers":["review"]}`))
			}))
			defer srv.Close()
			c := &Client{base: srv.URL, token: "t", http: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}}
			if !tc.plain {
				c = c.Patient(context.Background())
			}
			var err error
			started := time.Now()
			if tc.post {
				_, err = c.RequestCheck("review", "a1", "head", false)
			} else if _, err = c.Providers("w1"); tc.ok {
				if run, e := c.ReadCheck(context.Background(), "review", "review_1"); e != nil || run.ID != "review_1" {
					t.Fatalf("read check: %+v %v", run, e)
				}
				tries.Add(-1)
			}
			if (err == nil) != tc.ok || errors.Is(err, ErrAway) != tc.away {
				t.Fatalf("err = %v", err)
			}
			if took := time.Since(started); took > 4*Patience {
				t.Fatalf("waited %s", took)
			}
			if n := tries.Load(); tc.tries > 0 && n != tc.tries || tc.tries == 0 && n < 3 {
				t.Fatalf("%d tries, want %d", n, tc.tries)
			}
		})
	}

	t.Run("nothing listens, then the app is back", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		var starts atomic.Int32
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			starts.Add(1)
			w.WriteHeader(201)
			w.Write([]byte(`{"run":{"id":"review_1"}}`))
		})}
		defer srv.Close()
		go func() {
			time.Sleep(60 * time.Millisecond)
			if ln, err := net.Listen("tcp", addr); err == nil {
				srv.Serve(ln)
			}
		}()
		c := &Client{base: "http://" + addr, token: "t", http: &http.Client{}}
		if _, err := c.RequestCheck("review", "a1", "head", false); err == nil {
			t.Fatal("the plain client waited")
		}
		if run, err := c.Patient(context.Background()).RequestCheck("review", "a1", "head", false); err != nil || run.ID != "review_1" || starts.Load() != 1 {
			t.Fatalf("%+v %v, %d starts", run, err, starts.Load())
		}
	})

	t.Run("an address it cannot trust is not away", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		defer srv.Close()
		srv.Config.ErrorLog = nil
		c := (&Client{base: srv.URL, token: "t", http: &http.Client{}}).Patient(context.Background())
		if _, err := c.Providers("w1"); err == nil || errors.Is(err, ErrAway) { // away is what it says after waiting
			t.Fatal(err)
		}
	})

	t.Run("the caller's deadline ends the wait", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cut(w) }))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		c := (&Client{base: srv.URL, token: "t", http: &http.Client{}}).Patient(context.Background())
		if _, err := c.ReadCheck(ctx, "review", "review_1"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})

	t.Run("the run's end ends the wait, not a request that left", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				cut(w)
				return
			}
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"run":{"id":"review_1"}}`))
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		c := (&Client{base: srv.URL, token: "t", http: &http.Client{}}).Patient(ctx)
		if run, err := c.RequestCheck("review", "a1", "head", false); err != nil || run.ID != "review_1" {
			t.Fatalf("a review the app began was lost: %+v %v", run, err)
		}
		if _, err := c.Providers("w1"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})

	t.Run("only the time without an answer is waited", func(t *testing.T) {
		var tries atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tries.Add(1) <= 3 {
				time.Sleep(20 * time.Millisecond)
				cut(w)
				return
			}
			time.Sleep(150 * time.Millisecond)
			w.Write([]byte(`{"providers":["review"]}`))
		}))
		defer srv.Close()
		c := (&Client{base: srv.URL, token: "t", http: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}}).Patient(context.Background())
		for range 2 {
			if _, err := c.Providers("w1"); err != nil {
				t.Fatal(err)
			}
		}
		if w := c.Waited(); w < 60*time.Millisecond || w > 150*time.Millisecond {
			t.Fatalf("waited %s for three misses of 20 ms; the two answers took 150 ms each", w)
		}
	})

	if (*Client)(nil).Patient(context.Background()) != nil {
		t.Error("no app, but a patient client")
	}
	Patience = 2 * time.Minute
	if err := (&Client{wait: time.Nanosecond}).patiently(context.Background(), func(error) bool { return true }, func() error { time.Sleep(time.Millisecond); return errors.New("x") }); !strings.HasPrefix(err.Error(), "COGNIX[WS] did not answer for ") || spell(Patience) != "2 minutes" {
		t.Error(err)
	}
}
