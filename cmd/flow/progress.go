package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// runInfo is the run that a check belongs to. A command in a terminal has only
// a kind.
type runInfo struct {
	ID   string
	Kind string // check | close | land
	now  string // the file that says which check it is at
}

const (
	runID   = "FLOW_RUN"
	runKind = "FLOW_KIND"
	nowFile = "FLOW_NOW"
)

type runKey struct{}

func (r runInfo) in(ctx context.Context) context.Context {
	return context.WithValue(ctx, runKey{}, r)
}

func runIn(ctx context.Context) runInfo {
	r, _ := ctx.Value(runKey{}).(runInfo)
	return r
}

// env tells a check's command which run started it: a hint for a project that
// orders its own heavy work. Nothing checks it, so it grants nothing.
func (r runInfo) env() []string {
	env := []string{runKind + "=" + r.Kind}
	if r.ID != "" {
		env = append(env, runID+"="+r.ID)
	}
	return env
}

// progress is the check a run is at.
type progress struct {
	Check string    `json:"check"`
	Since time.Time `json:"since"`
	Log   string    `json:"log"`
	Line  string    `json:"line,omitempty"` // the last one of the log, in answers only
	whole string    // that line, not cut
}

// at says which check the run is at, for the background process to read. ""
// says that it is between two.
func (r runInfo) at(check, log string) {
	switch {
	case r.now == "":
	case check == "":
		_ = os.Remove(r.now)
	default:
		if abs, err := filepath.Abs(log); err == nil {
			log = abs
		}
		b, _ := json.Marshal(progress{Check: check, Since: time.Now().UTC(), Log: log})
		_ = writeAtomic(r.now, b, 0o600)
	}
}

func (s *server) nowPath(id string) string {
	if s.data == "" {
		return ""
	}
	return filepath.Join(s.runDir(), id+".now")
}

// info is the run as its checks are told of it.
func (s *server) info(run *Run) runInfo {
	return runInfo{ID: run.ID, Kind: run.Kind, now: s.nowPath(run.ID)}
}

// now reads which check a run is at, with the last line of its log.
func (s *server) now(run *Run) *progress {
	if run.State != "running" {
		return nil
	}
	b, err := os.ReadFile(s.nowPath(run.ID))
	var p progress
	if err != nil || json.Unmarshal(b, &p) != nil || p.Check == "" {
		return nil
	}
	p.whole = wholeLastLine(p.Log)
	p.Line = clip(p.whole, maxLine)
	return &p
}

// line is the progress as one more line of an answer.
func (p *progress) line() string {
	if p == nil {
		return ""
	}
	out := "\n  At " + p.Check + " for " + time.Since(p.Since).Round(time.Second).String()
	if p.Line != "" {
		out += ": " + p.Line
	}
	return out
}

const maxLine = 200

// Terminal sequences: colours and cursor moves, titles, and the short ones.
var terminalCodes = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(\x07|\x1b\\\\)?|\x1b[ -/]*[0-~]")

// lastLine is wholeLastLine cut to maxLine.
func lastLine(path string) string { return clip(wholeLastLine(path), maxLine) }

// wholeLastLine is the last line of a log with text in it. The first line of a
// log only repeats the command.
func wholeLastLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	const room = 8 << 10
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return ""
	}
	if _, err := f.Seek(max(0, size-room), io.SeekStart); err != nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, room))
	_, text, more := strings.Cut(string(b), "\n") // the command, or half a line
	if !more {
		if size <= room {
			return ""
		}
		text = string(b) // one line longer than what was read
	}
	// A progress bar writes over its own line.
	lines := strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' })
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.Map(func(r rune) rune {
			switch {
			case r == '\t':
				return ' '
			case unicode.IsControl(r) || r == unicode.ReplacementChar || unicode.Is(unicode.Cf, r):
				return -1
			}
			return r
		}, terminalCodes.ReplaceAllString(strings.ToValidUTF8(lines[i], ""), ""))
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}
