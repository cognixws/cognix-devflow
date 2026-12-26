package hostapi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// Patience is how long a patient client waits for an app that does not
// answer, counted from its first missed answer: longer than the app has been
// seen to hang (14 minutes, 2026-12-26). Whoever waits meanwhile needs the app
// too. Pause is the time between two tries. They are variables for the tests.
var (
	Patience = 20 * time.Minute
	Pause    = 2 * time.Second
)

// ErrAway is an app that did not answer for the whole wait. It is not a
// refusal: nothing is known about what the app would have said.
var ErrAway = errors.New("COGNIX[WS] did not answer")

// Patient returns a client for a run nobody is holding a request open for. It
// waits while the app restarts or changes its address, and it still returns
// every refusal at once. The page and the tools keep the plain client: they
// owe their caller a quick answer. The wait ends with ctx, the run's own: one
// that is cancelled or stopped must not hold its place for an app that is away.
// One goroutine uses it at a time.
func (c *Client) Patient(ctx context.Context) *Client {
	if c == nil {
		return nil
	}
	p := *c
	p.wait, p.ctx, p.waited = Patience, ctx, 0
	return &p
}

// Waited is the time this client's calls lost on an app that did not answer,
// until it did. A slow answer is an answer: its own time is not in it.
func (c *Client) Waited() time.Duration { return c.waited }

func (c *Client) context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

func (c *Client) patiently(ctx context.Context, again func(error) bool, call func() error) error {
	var first time.Time
	began := time.Now()
	for {
		try := time.Now()
		err := call()
		if err == nil || c.wait == 0 || !again(err) {
			if !first.IsZero() {
				c.waited += try.Sub(began)
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if first.IsZero() {
			first = time.Now()
		}
		if time.Since(first) >= c.wait {
			return fmt.Errorf("%w for %s (%v)", ErrAway, spell(c.wait), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(Pause):
		}
	}
}

func spell(d time.Duration) string {
	if d >= 2*time.Minute {
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	return d.String()
}

// away says no app answered a read: nothing listens, the connection broke,
// or it is starting or stopping. A certificate it cannot trust is an answer.
func away(err error) bool {
	var status ErrStatus
	if errors.As(err, &status) {
		return status.Code == http.StatusBadGateway || status.Code == http.StatusServiceUnavailable || status.Code == http.StatusGatewayTimeout
	}
	var wire *url.Error
	var cert *tls.CertificateVerificationError
	return errors.As(err, &wire) && !errors.As(err, &cert)
}

// unsent says a request never left: no connection was made. A request that
// starts something is only repeated then. Any later failure may come after
// the app began the work.
func unsent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}
