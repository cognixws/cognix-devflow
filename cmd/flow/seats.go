package main

import (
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

// askPlaces reads the person's choice. Until the app answers one run goes at a
// time, because the choice can be 1 and nothing stops a run that started.
func (s *server) askPlaces(host *hostapi.Client) {
	values, err := host.Patient().Settings()
	if err != nil {
		log.Printf("read Dev flow's settings: %v; %d checks and closes run at once", err, defaultPlaces)
	}
	s.mu.Lock()
	s.places = placesIn(values)
	started := s.callNext()
	s.mu.Unlock()
	for _, run := range started {
		s.announce(run)
	}
}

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
				s.lend(run.ID, at != nil && strings.Contains(at.Line, words))
			case <-ctx.Done():
				s.lend(run.ID, false)
				return
			}
		}
	}()
	return func() { cancel(); <-ended }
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
	case a.place:
		a.lent = true
		started = s.giveBack(a)
	}
	s.mu.Unlock()
	for _, run := range started {
		s.announce(run)
	}
}
