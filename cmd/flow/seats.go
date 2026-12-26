package main

import (
	"cmp"
	"context"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/cognixws/cognix-devflow/internal/contract"
	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// How many checks and closes run at once, and when one that runs gives its
// place back for a while.

const (
	placesSetting = "parallel" // in picode-extension.json, with the same choices
	defaultPlaces = 2
	mostPlaces    = 6
	mostLent      = 12 // runs that lend their place at once: words that are in every line must not free every place
)

// placesIn is the person's choice. Anything else than one of the choices is the
// default: in a project without a line of its own, the places are all that
// limits its heavy work.
func placesIn(values map[string]any) int {
	text, _ := values[placesSetting].(string)
	if n, err := strconv.Atoi(text); err == nil && n >= 1 && n <= mostPlaces {
		return n
	}
	return defaultPlaces
}

// askPlaces reads the person's choice, and asks until the app answers. One run
// goes at a time meanwhile, because the choice can be 1 and nothing stops a run
// that started.
func (s *server) askPlaces(host *hostapi.Client) {
	host = host.Patient(s.lifetime())
	values, err := host.Settings()
	for told := false; err != nil; values, err = host.Settings() {
		if !told {
			log.Printf("read Dev flow's settings: %v; one check or close runs at a time until the app answers", err)
			told = true
		}
		select {
		case <-time.After(cmp.Or(s.askPause, askAgain)):
		case <-s.lifetime().Done():
			return
		}
	}
	s.mu.Lock()
	s.places = placesIn(values)
	started := s.callNext()
	s.mu.Unlock()
	for _, run := range started {
		s.announce(run)
	}
}

// askAgain is the pause before the app is asked again after it refused.
const askAgain = 15 * time.Second

// waitLook is the time between two looks at a check that may only be waiting.
const waitLook = time.Second

// waitLine is what the trusted contract says a check prints while it waits for
// its turn in the project's own line. A branch cannot change it for itself.
func waitLine(p hostapi.Project) string {
	if !p.Trusted {
		return ""
	}
	c, err := contract.Parse(p.Section)
	if err != nil {
		return ""
	}
	return c.WaitLine
}

// follow gives the place of a run back while the last line of its check has
// words in it. The func it returns ends that, and the run holds its place again.
func (s *server) follow(run *Run, words string) (end func()) {
	if words == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(s.during(run.ID))
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		tick := time.NewTicker(waitLook)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				at := s.now(run)
				s.lend(run.ID, at != nil && strings.Contains(at.whole, words))
			case <-ctx.Done():
				s.lend(run.ID, false)
				return
			}
		}
	}()
	return func() { cancel(); <-ended }
}

// lentNow counts the runs without their place; under mu.
func (s *server) lentNow() (n int) {
	for _, a := range s.active {
		if a.lent {
			n++
		}
	}
	return n
}

// lend gives the place of a run back when it only waits, and takes one again
// when it goes on. It never waits a second time for that: with every place
// taken by then, more run than there are places, and the next one in the list
// starts only when fewer do.
func (s *server) lend(id string, waits bool) {
	s.mu.Lock()
	var started []*Run
	switch a := s.active[id]; {
	case a == nil || a.cancelled || a.lent == waits:
	case !waits:
		a.lent, a.place = false, true
		s.taken++
	case a.place && s.lentNow() < mostLent:
		a.lent = true
		started = s.giveBack(a)
	}
	s.mu.Unlock()
	for _, run := range started {
		s.announce(run)
	}
}
