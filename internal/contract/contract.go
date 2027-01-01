// Package contract reads the project's binding of the Dev flow verbs to its
// stack: the "extensions" → "devflow" section of .picode.json
// (ADR-0401 in the COGNIX[WS] repository). Unknown fields are refused, never
// ignored: a typo in a gate must not silently drop the gate.
package contract

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cognixws/cognix-devflow/internal/glob"
)

// ID is the extension id the section is keyed by.
const ID = "devflow"

// Formerly is the id the section was keyed by before 0.9.0. The host
// rewrites the workspace's own .picode.json when it moves the extension to
// ID, but a branch or a target ref committed before that still carries the
// old key; it is read only when the file has no section under ID.
const Formerly = "picode-devflow"

// File is the project file that carries the section.
const File = ".picode.json"

// ErrNoContract means the project declares no Dev flow section.
var ErrNoContract = errors.New("this project has no Dev flow contract: add extensions.devflow to .picode.json")

// Check is one named command and the paths that make it run.
type Check struct {
	Run        string   `json:"run"`
	When       []string `json:"when,omitempty"`
	Affected   string   `json:"affected,omitempty"`
	JUnit      string   `json:"junit,omitempty"`
	Only       string   `json:"only,omitempty"`
	After      string   `json:"after,omitempty"` // "review": in a Close, only once the review passed
	TimeoutMin int      `json:"timeoutMin,omitempty"`
}

// Limit is how many minutes the check has.
func (c Check) Limit() int { return cmp.Or(c.TimeoutMin, 45) }

// FullOnly reports whether the check runs only with the full gate.
func (c Check) FullOnly() bool { return c.Only == "full" }

// Phases splits what a Close runs around its review: first what the reviewer
// should not have to find, then the checks marked "after": "review". The full
// gate's command holds all of them, so it waits too, and the checks that do
// not wait run on their own before. With no review or no such mark, everything
// runs first.
func (c *Contract) Phases(selected []string) (first, rest []string) {
	waits := func(name string) bool { return c.Checks[name].After == "review" }
	if c.Review.Provider == "" || !slices.ContainsFunc(c.CheckNames(), waits) {
		return selected, nil
	}
	for _, name := range selected {
		switch {
		case name == "full" && c.Full != "":
			rest = append(rest, name)
			for _, n := range c.CheckNames() {
				if !waits(n) && !c.Checks[n].FullOnly() {
					first = append(first, n)
				}
			}
		case waits(name):
			rest = append(rest, name)
		default:
			first = append(first, name)
		}
	}
	return first, rest
}

// Rule is either "touching When needs one of Need" or "Refuse these paths
// unless they match Unless". Why is the sentence a refusal shows.
type Rule struct {
	When   []string `json:"when,omitempty"`
	Need   []string `json:"need,omitempty"`
	Refuse []string `json:"refuse,omitempty"`
	Unless []string `json:"unless,omitempty"`
	Why    string   `json:"why"`
}

// Generated is a command whose output must be committed.
type Generated struct {
	Run   string   `json:"run"`
	Files []string `json:"files"`
}

// Docs names the project's documentation folders.
type Docs struct {
	Notes     string `json:"notes,omitempty"`
	Topics    string `json:"topics,omitempty"`
	Changelog string `json:"changelog,omitempty"`
	Decisions string `json:"decisions,omitempty"`
	Books     string `json:"books,omitempty"`
}

// Review is an explicit, optional request to spend review quota on close.
// Decoding the value here distinguishes omission from null or an empty object.
type Review struct {
	BlockOn  Blocking `json:"blockOn,omitempty"`
	Provider string   `json:"provider"`
	On       string   `json:"on"`
	Require  string   `json:"require"`
}

// Blocking is comparable so the worktree and the trusted project must
// agree on the policy, regardless of the order of the severities.
type Blocking bool

func (b *Blocking) UnmarshalJSON(raw []byte) error {
	var values []string
	seen := map[string]bool{}
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	for _, v := range values {
		if seen[v] || v != "P0" && v != "P1" && v != "P2" && v != "P3" {
			return errors.New("blockOn accepts P0 through P3 once each")
		}
		seen[v] = true
	}
	if !seen["P0"] || !seen["P1"] || !seen["P2"] {
		return errors.New("blockOn must include P0, P1 and P2")
	}
	*b = Blocking(seen["P3"])
	return nil
}

func (b Blocking) MarshalJSON() ([]byte, error) {
	if b {
		return []byte(`["P0","P1","P2","P3"]`), nil
	}
	return []byte(`["P0","P1","P2"]`), nil
}

func (r *Review) UnmarshalJSON(b []byte) error {
	type fields Review
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var v fields
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("review: %w", err)
	}
	if !namePattern.MatchString(v.Provider) || v.Provider == ID || v.Provider == "off" || v.Provider == "builtin" || v.On != "close" || v.Require != "PASS" {
		return errors.New(`review needs a provider, "on":"close" and "require":"PASS"`)
	}
	*r = Review(v)
	return nil
}

// Contract is the parsed section.
type Contract struct {
	Flow           int              `json:"flow"`
	Main           string           `json:"main,omitempty"`
	Checks         map[string]Check `json:"checks,omitempty"`
	Full           string           `json:"full,omitempty"`
	FullTimeoutMin int              `json:"fullTimeoutMin,omitempty"` // absent or 0: 45
	WaitLine       string           `json:"waitLine,omitempty"`       // in the last line of a check that only waits in the project's own line
	WorkLine       string           `json:"workLine,omitempty"`       // prints the project's own line for heavy work, as JSON
	Everything     []string         `json:"everything,omitempty"`
	Rules          []Rule           `json:"rules,omitempty"`
	Generated      []Generated      `json:"generated,omitempty"`
	Docs           Docs             `json:"docs,omitempty"`
	Modules        []string         `json:"modules,omitempty"`
	Review         Review           `json:"review,omitempty"`
	Worktrees      string           `json:"worktrees,omitempty"`
	BranchPrefix   string           `json:"branchPrefix,omitempty"`
	NoteMaxLines   int              `json:"noteMaxLines,omitempty"`
	Quarantine     string           `json:"quarantine,omitempty"`
	// Land selects the landing mode (or holds a legacy command).
	LandSetting json.RawMessage `json:"land,omitempty"`
	Land        string          `json:"landCommand,omitempty"`
	LandMode    string          `json:"-"`
	// UI names the paths whose change owes a UI review (module ui-review);
	// empty means the usual front-end files.
	UI []string `json:"ui,omitempty"`
	// Queue is how the person sees and orders the project's own land queue
	// (the one Land feeds): absent, the Dev flow shows its own lands only.
	Queue *Queue `json:"queue,omitempty"`
	// Failure declares the project's layers and the boundary each keeps
	// (the failure-review gate): absent, nothing about it changes.
	Failure *Failure `json:"failure,omitempty"`
	// Audit is the project's defaults for COGNIX[WS]'s page audit (the
	// browser tool's audit verb reads them from here); the engine only
	// checks their shape.
	Audit *Audit `json:"audit,omitempty"`

	digest string
}

// Failure is the failure-review gate: a change to a layer's code owes, in
// the handoff note, a "failure-review: <layer>" line backed by a changed
// test of that layer, or an n/a with its reason.
type Failure struct {
	Layers []Layer `json:"layers"`
}

// Layer is one part of the application and the boundary that contains its
// failures. Paths are its code, Tests the files that prove the boundary,
// Check an optional command (a ratchet) run when the layer is touched.
type Layer struct {
	Name     string   `json:"name"`
	Paths    []string `json:"paths"`
	Boundary string   `json:"boundary"`
	Tests    []string `json:"tests"`
	Check    string   `json:"check,omitempty"`
}

// Audit is the page audit's per-project defaults: the tiny-text floor,
// selectors left out (a third-party widget) and the rules to run.
type Audit struct {
	MinFontPx *float64 `json:"minFontPx,omitempty"`
	Ignore    []string `json:"ignore,omitempty"`
	Rules     []string `json:"rules,omitempty"`
}

var auditRules = map[string]bool{"contrast": true, "placeholder-contrast": true, "clipped-text": true, "covered-text": true, "clipped-layer": true, "tiny-text": true, "page-overflow": true}

// FailureCheckPrefix names the check a layer's Check becomes.
const FailureCheckPrefix = "failure-"

// Queue binds the project's land queue: List prints it in order, Move and
// Drop change one ticket. Commands run from the main checkout through
// /bin/sh; {ticket} is a ticket List printed, {move} becomes --front,
// --before <ticket> or --after <ticket>. Red names a file whose presence
// means the target's own checks failed and the queue waits.
type Queue struct {
	List string `json:"list"`
	Move string `json:"move,omitempty"`
	Drop string `json:"drop,omitempty"`
	Red  string `json:"red,omitempty"`
}

// Modules the engine knows.
var knownModules = map[string]bool{"handoff": true, "changelog": true, "decisions": true, "books": true, "ui-review": true, "review": true}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// Load reads the section from root/.picode.json.
func Load(root string) (*Contract, error) {
	b, err := os.ReadFile(filepath.Join(root, File))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoContract
	}
	if err != nil {
		return nil, err
	}
	return FromProjectFile(b)
}

// FromProjectFile extracts and parses the section from a whole .picode.json.
func FromProjectFile(b []byte) (*Contract, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	raw, ok := top["extensions"]
	if !ok {
		return nil, ErrNoContract
	}
	var exts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &exts); err != nil {
		return nil, fmt.Errorf("%s: extensions: %w", File, err)
	}
	sec, ok := exts[ID]
	if !ok {
		if sec, ok = exts[Formerly]; !ok {
			return nil, ErrNoContract
		}
	}
	return Parse(sec)
}

// Parse parses and validates one section.
func Parse(section []byte) (*Contract, error) {
	dec := json.NewDecoder(bytes.NewReader(section))
	dec.DisallowUnknownFields()
	var c Contract
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("extensions.%s: %w", ID, err)
	}
	setting := "both"
	if len(c.LandSetting) != 0 {
		if bytes.Equal(c.LandSetting, []byte("null")) || json.Unmarshal(c.LandSetting, &setting) != nil {
			return nil, errors.New("land must be agent, coordinator or both")
		}
	}
	switch setting {
	case "both":
		c.LandMode = "both"
	case "agent", "coordinator":
		c.LandMode = setting
	default:
		if c.Land != "" || !strings.Contains(setting, "{branch}") {
			return nil, errors.New("land must be agent, coordinator or both (put the command in landCommand)")
		}
		c.Land, c.LandMode = setting, "both"
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("extensions.%s: %w", ID, err)
	}
	c.defaults()
	var compact bytes.Buffer
	if err := json.Compact(&compact, section); err != nil {
		return nil, err
	}
	// COGNIX[WS] hands the section with & < > written as \u0026 and so on: the
	// same contract must have one digest, or nothing that passed is reused.
	var same bytes.Buffer
	json.HTMLEscape(&same, compact.Bytes())
	sum := sha256.Sum256(same.Bytes())
	c.digest = hex.EncodeToString(sum[:])
	return &c, nil
}

// Digest is the SHA-256 of the section's compact JSON, however it was escaped.
func (c *Contract) Digest() string { return c.digest }

// CheckNames lists the checks in name order.
func (c *Contract) CheckNames() []string {
	names := make([]string, 0, len(c.Checks))
	for n := range c.Checks {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// HasModule reports whether a module is on.
func (c *Contract) HasModule(m string) bool {
	for _, x := range c.Modules {
		if x == m {
			return true
		}
	}
	return false
}

func (c *Contract) defaults() {
	if c.Main == "" {
		c.Main = "main"
	}
	if c.Worktrees == "" {
		c.Worktrees = ".worktrees"
	}
	if c.BranchPrefix == "" {
		c.BranchPrefix = "feat/"
	}
	if c.NoteMaxLines == 0 {
		c.NoteMaxLines = 25
	}
	d := &c.Docs
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	def(&d.Notes, "docs/handoff")
	def(&d.Topics, "docs/handoff/open")
	def(&d.Changelog, "docs/changelog.d")
	def(&d.Decisions, "docs/decisions")
	def(&d.Books, "docs/books")
	// A layer's check is one more check, selected when its paths change.
	if c.Failure != nil {
		for _, l := range c.Failure.Layers {
			if l.Check == "" {
				continue
			}
			if c.Checks == nil {
				c.Checks = map[string]Check{}
			}
			c.Checks[FailureCheckPrefix+l.Name] = Check{Run: l.Check, When: append([]string(nil), l.Paths...)}
		}
	}
}

func oneLine(s string) bool { return strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "\r\n") }

func globs(field string, ps []string) error {
	for _, p := range ps {
		if !glob.Valid(p) {
			return fmt.Errorf("%s: %q is not a valid path pattern (relative, ** only as a whole segment)", field, p)
		}
	}
	return nil
}

func (c *Contract) validate() error {
	if c.Flow != 1 {
		return fmt.Errorf("flow must be 1 (got %d); a newer Dev flow is needed for other versions", c.Flow)
	}
	if len(c.Checks) == 0 && c.Full == "" {
		// A project with no stack yet: process validators only. Valid.
	}
	for name, ch := range c.Checks {
		if !namePattern.MatchString(name) {
			return fmt.Errorf("checks: %q is not a valid name (a-z, 0-9, dashes, at most 40)", name)
		}
		if name == "full" && c.Full != "" {
			return errors.New("checks.full: give this check another name, because \"full\" is the full gate's command")
		}
		if !oneLine(ch.Run) {
			return fmt.Errorf("checks.%s.run must be one non-empty line", name)
		}
		if ch.Only != "" && ch.Only != "full" {
			return fmt.Errorf("checks.%s.only must be \"full\" or absent", name)
		}
		if ch.After != "" && ch.After != "review" {
			return fmt.Errorf("checks.%s.after must be \"review\" or absent", name)
		}
		if ch.Affected != "" && !oneLine(ch.Affected) {
			return fmt.Errorf("checks.%s.affected must be one line", name)
		}
		if ch.TimeoutMin < 0 || ch.TimeoutMin > 240 {
			return fmt.Errorf("checks.%s.timeoutMin must be between 1 and 240", name)
		}
		if err := globs("checks."+name+".when", ch.When); err != nil {
			return err
		}
	}
	if c.Land != "" && (!oneLine(c.Land) || !strings.Contains(c.Land, "{branch}")) {
		return errors.New("landCommand must be one line naming {branch}")
	}
	if q := c.Queue; q != nil {
		if !oneLine(q.List) {
			return errors.New("queue.list must be one non-empty line")
		}
		if q.Move != "" && (!oneLine(q.Move) || !strings.Contains(q.Move, "{ticket}") || !strings.Contains(q.Move, "{move}")) {
			return errors.New("queue.move must be one line naming {ticket} and {move}")
		}
		if q.Drop != "" && (!oneLine(q.Drop) || !strings.Contains(q.Drop, "{ticket}")) {
			return errors.New("queue.drop must be one line naming {ticket}")
		}
		if q.Red != "" && (!oneLine(q.Red) || filepath.IsAbs(q.Red) || strings.Contains(q.Red, "..")) {
			return errors.New("queue.red must be a path relative to the repository")
		}
	}
	if c.Full != "" && !oneLine(c.Full) {
		return errors.New("full must be one line")
	}
	if c.FullTimeoutMin < 0 || c.FullTimeoutMin > 240 {
		return errors.New("fullTimeoutMin must be between 1 and 240")
	}
	if c.FullTimeoutMin != 0 && c.Full == "" {
		return errors.New("fullTimeoutMin is the time limit of the full command, and this contract has no full command")
	}
	// The last line is read without control characters and outer spaces, so
	// words that have them would never be found.
	if w := c.WaitLine; w != "" && (w != strings.TrimSpace(w) || strings.ContainsFunc(w, unicode.IsControl) || utf8.RuneCountInString(w) > 100) {
		return errors.New("waitLine must be words of one line, at most 100 characters, with no tab and no space around them")
	}
	if c.WorkLine != "" && !oneLine(c.WorkLine) {
		return errors.New("workLine must be one line")
	}
	if err := globs("everything", c.Everything); err != nil {
		return err
	}
	for i, r := range c.Rules {
		at := fmt.Sprintf("rules[%d]", i)
		if strings.TrimSpace(r.Why) == "" {
			return fmt.Errorf("%s.why is required: it is the sentence a refusal shows", at)
		}
		need, refuse := len(r.Need) > 0, len(r.Refuse) > 0
		if need == refuse {
			return fmt.Errorf("%s needs exactly one of need or refuse", at)
		}
		if need && len(r.When) == 0 {
			return fmt.Errorf("%s: need requires when", at)
		}
		for _, f := range []struct {
			n string
			p []string
		}{{"when", r.When}, {"need", r.Need}, {"refuse", r.Refuse}, {"unless", r.Unless}} {
			if err := globs(at+"."+f.n, f.p); err != nil {
				return err
			}
		}
	}
	for i, g := range c.Generated {
		if !oneLine(g.Run) || len(g.Files) == 0 {
			return fmt.Errorf("generated[%d] needs run and files", i)
		}
		if err := globs(fmt.Sprintf("generated[%d].files", i), g.Files); err != nil {
			return err
		}
	}
	if c.HasModule("review") && c.Review.Provider == "" {
		return errors.New("the review module needs a review configuration")
	}
	for _, m := range c.Modules {
		if !knownModules[m] {
			return fmt.Errorf("modules: %q is unknown (handoff, changelog, decisions, books, ui-review, review)", m)
		}
	}
	if c.HasModule("ui-review") && !c.HasModule("handoff") {
		return errors.New("modules: ui-review records its verdict in the handoff note, so it needs handoff too")
	}
	if err := globs("ui", c.UI); err != nil {
		return err
	}
	if c.NoteMaxLines < 0 {
		return errors.New("noteMaxLines must be positive")
	}
	if a := c.Audit; a != nil {
		if a.MinFontPx != nil && (*a.MinFontPx < 1 || *a.MinFontPx > 48) {
			return errors.New("audit.minFontPx must be from 1 to 48")
		}
		if len(a.Ignore) > 20 {
			return errors.New("audit.ignore takes at most 20 selectors")
		}
		for i, s := range a.Ignore {
			if !oneLine(s) || len(s) > 200 {
				return fmt.Errorf("audit.ignore[%d] must be one CSS selector of at most 200 characters", i)
			}
		}
		for _, r := range a.Rules {
			if !auditRules[r] {
				return fmt.Errorf("audit.rules: %q is unknown (contrast, placeholder-contrast, clipped-text, covered-text, clipped-layer, tiny-text, page-overflow)", r)
			}
		}
	}
	if f := c.Failure; f != nil {
		if !c.HasModule("handoff") {
			return errors.New("failure: its review lines live in the handoff note, so it needs the handoff module")
		}
		if len(f.Layers) == 0 {
			return errors.New("failure.layers must name at least one layer")
		}
		seen := map[string]bool{}
		for i, l := range f.Layers {
			at := fmt.Sprintf("failure.layers[%d]", i)
			if !namePattern.MatchString(l.Name) || len(l.Name) > 32 {
				return fmt.Errorf("%s.name: %q is not a valid name (a-z, 0-9, dashes, at most 32)", at, l.Name)
			}
			if seen[l.Name] {
				return fmt.Errorf("%s.name: %q appears twice", at, l.Name)
			}
			seen[l.Name] = true
			if len(l.Paths) == 0 || len(l.Tests) == 0 {
				return fmt.Errorf("%s needs paths and tests", at)
			}
			if !oneLine(l.Boundary) {
				return fmt.Errorf("%s.boundary must be one non-empty line: the boundary this layer keeps", at)
			}
			if err := globs(at+".paths", l.Paths); err != nil {
				return err
			}
			if err := globs(at+".tests", l.Tests); err != nil {
				return err
			}
			if l.Check != "" {
				if !oneLine(l.Check) {
					return fmt.Errorf("%s.check must be one line", at)
				}
				if _, clash := c.Checks[FailureCheckPrefix+l.Name]; clash {
					return fmt.Errorf("%s.check becomes the check %q, which checks already names", at, FailureCheckPrefix+l.Name)
				}
			}
		}
	}
	return nil
}
