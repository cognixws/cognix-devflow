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
// owe their caller a quick answer.
func (c *Client) Patient() *Client {
	if c == nil {
		return nil
	}
	p := *c
	p.wait = Patience
	return &p
}

func (c *Client) patiently(ctx context.Context, again func(error) bool, call func() error) error {
	var first time.Time
	for {
		err := call()
		if err == nil || c.wait == 0 || !again(err) {
			return err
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
