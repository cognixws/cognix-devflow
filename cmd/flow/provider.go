package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"

	"github.com/cognixws/cognix-devflow/internal/hostapi"
)

// Dev flow answers the check named "review" (checkProvider in the manifest).
// COGNIX[WS] chooses the reviewer, stages the work, starts the sealed session
// and takes the verdict from it alone. This process only writes the brief and
// asks for that launch: it never sees or sends a verdict, also when its own
// Close asked for the check. Whoever asks for a review must not grade it.

// checkAssignment is what the host hands the provider for one check.
type checkAssignment struct {
	RunID       string            `json:"runId"`
	WorkspaceID string            `json:"workspaceId"`
	ReportKey   string            `json:"reportKey"`
	Reviewer    *hostapi.Reviewer `json:"reviewer"`
	Eligible    []string          `json:"eligible"`
	DoneWhen    string            `json:"doneWhen"`
	Labels      []string          `json:"labels"`
	BlockP3     bool              `json:"blockP3"`
	Text        *string           `json:"text"`
	Subject     struct {
		Kind    string `json:"kind"`
		Version string `json:"version"`
	} `json:"subject"`
}

// valid says whether this is a check Dev flow can brief. Only a text subject
// carries its content.
func (a checkAssignment) valid() bool {
	_, known := reviewBriefs[a.Subject.Kind]
	return known && checkID.MatchString(a.RunID) && a.WorkspaceID != "" && a.ReportKey != "" &&
		(a.Subject.Kind == "text") == (a.Text != nil)
}

// checkStart briefs the reviewer the host chose from the person's settings
// and asks the host to launch it. It takes no run slot and no server lock:
// the Close that asked for this check holds a slot until the verdict.
func (s *server) checkStart(w http.ResponseWriter, r *http.Request) {
	if !fromHost(r) {
		checkAnswer(w, http.StatusForbidden, false)
		return
	}
	var a checkAssignment
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&a); err != nil || !a.valid() {
		checkAnswer(w, http.StatusBadRequest, false)
		return
	}
	// The key is bound to this reviewer: no other launch would be accepted.
	if a.Reviewer == nil || a.Reviewer.CLI == "" || !slices.Contains(a.Eligible, a.Reviewer.CLI) {
		checkAnswer(w, http.StatusConflict, false)
		return
	}
	host := hostapi.FromEnv()
	if host == nil {
		checkAnswer(w, http.StatusBadGateway, false)
		return
	}
	launch := hostapi.CheckLaunch{ReportKey: a.ReportKey, Version: a.Subject.Version, Reviewer: *a.Reviewer,
		Brief: reviewBrief(a.Subject.Kind, a.BlockP3, slices.Contains(a.Labels, "security"), a.DoneWhen)}
	if a.Text != nil {
		// The host staged nothing for a text yet: it checks this copy against
		// the check's digest before the reviewer sees it.
		launch.Text = *a.Text
	}
	if err := host.LaunchReviewer(a.RunID, launch); err != nil {
		// The host tells the requester only that the provider did not accept.
		fmt.Fprintf(os.Stderr, "flow: check %s: %v\n", a.RunID, err)
		checkAnswer(w, http.StatusBadGateway, false)
		return
	}
	checkAnswer(w, http.StatusOK, true)
}

// checkCancel has nothing to stop: the host ends the check and its reviewer
// before it says so, and a waiting Close reads the ended check.
func (s *server) checkCancel(w http.ResponseWriter, r *http.Request) {
	if !fromHost(r) {
		checkAnswer(w, http.StatusForbidden, false)
		return
	}
	checkAnswer(w, http.StatusOK, false)
}

func checkAnswer(w http.ResponseWriter, code int, accepted bool) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]bool{"accepted": accepted})
}
