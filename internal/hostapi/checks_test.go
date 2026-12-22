package hostapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A launch copies the repository before the host answers, so it outlives the
// client's usual limit. Other calls keep that limit.
func TestLaunchReviewerWaits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"run":{"id":"review_1"}}`))
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, token: "t", http: &http.Client{Timeout: 100 * time.Millisecond, Transport: &http.Transport{ResponseHeaderTimeout: 100 * time.Millisecond}}}
	if err := c.LaunchReviewer("review_1", CheckLaunch{}); err != nil {
		t.Error(err)
	}
	if _, err := c.Providers("ws"); err == nil {
		t.Error("another call lost its limit")
	}
	if reviewerWait >= 45*time.Second {
		t.Error("the host gives up on the provider first")
	}
}

func TestLaunchReviewerRefusal(t *testing.T) {
	status, body := 409, `{"error":"The builder changed."}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, token: "t", http: &http.Client{Transport: &http.Transport{}}}
	var refused ErrStatus
	if err := c.LaunchReviewer("review_1", CheckLaunch{}); !errors.As(err, &refused) || refused.Code != 409 || refused.Msg != "The builder changed." {
		t.Error(err)
	}
	status, body = 200, `{"run":{"id":"review_2"}}`
	if err := c.LaunchReviewer("review_1", CheckLaunch{}); err == nil || !strings.Contains(err.Error(), "another check") {
		t.Error(err)
	}
	body = `not a record`
	if err := c.LaunchReviewer("review_1", CheckLaunch{}); err == nil {
		t.Error("accepted an unreadable answer")
	}
}
