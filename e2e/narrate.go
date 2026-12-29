//go:build e2e

// Package e2e is the end-to-end suite: the opamp-server deployed from this
// tree, real collectors (the OpAMP supervisor and otelcol-contrib) beside it,
// and each scenario narrated as it runs (e2e/README.md).
package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Report is one run's narration: every line goes to stdout and to
// report.txt in the run folder, and every step to report.jsonl.
type Report struct {
	Dir    string
	Target string

	mu    sync.Mutex
	text  io.Writer
	jsonl *json.Encoder
	files []*os.File
}

// NewReport makes the run folder .e2e/runs/<UTC time>-<target>/ under root,
// and points .e2e/runs/latest at it.
func NewReport(root, target string) (*Report, error) {
	runs := filepath.Join(root, ".e2e", "runs")
	dir := filepath.Join(runs, time.Now().UTC().Format("20060102-150405")+"-"+target)
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
		return nil, err
	}
	latest := filepath.Join(runs, "latest")
	_ = os.Remove(latest)
	_ = os.Symlink(filepath.Base(dir), latest)
	txt, err := os.Create(filepath.Join(dir, "report.txt"))
	if err != nil {
		return nil, err
	}
	js, err := os.Create(filepath.Join(dir, "report.jsonl"))
	if err != nil {
		txt.Close()
		return nil, err
	}
	return &Report{Dir: dir, Target: target, text: io.MultiWriter(os.Stdout, txt),
		jsonl: json.NewEncoder(js), files: []*os.File{txt, js}}, nil
}

// Close closes the report's files.
func (r *Report) Close() {
	for _, f := range r.files {
		f.Close()
	}
}

// Printf writes a line of the narration.
func (r *Report) Printf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Fprintf(r.text, format+"\n", args...)
}

type stepRecord struct {
	Test     string  `json:"test"`
	Target   string  `json:"target"`
	Kind     string  `json:"kind"`
	Text     string  `json:"text"`
	Outcome  string  `json:"outcome"`
	Detail   string  `json:"detail,omitempty"`
	Started  string  `json:"started"`
	Duration float64 `json:"durationSeconds"`
}

func (r *Report) record(s stepRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = r.jsonl.Encode(s)
}

// The kinds of narration line.
const (
	kindIntent  = "INTENT"
	kindCovers  = "COVERS"
	kindSetup   = "SETUP"
	kindSetupDB = "SETUP (database)"
	kindAction  = "ACTION"
	kindWait    = "WAIT"
	kindVerify  = "VERIFY"
	kindNote    = "NOTE"
)

// Scenario is one test's narration: its intent, the branches it covers, then
// each step as it runs.
type Scenario struct {
	T      *testing.T
	Report *Report
	start  time.Time
}

// NewScenario starts a test's narration with its intent and the diagram
// branches it covers.
func NewScenario(t *testing.T, r *Report, intent string, covers ...string) *Scenario {
	t.Helper()
	s := &Scenario{T: t, Report: r, start: time.Now()}
	r.Printf("")
	r.Printf("=== %s   [%s]", t.Name(), r.Target)
	s.line(kindIntent, intent)
	if len(covers) > 0 {
		s.line(kindCovers, strings.Join(covers, ", "))
	}
	t.Cleanup(func() {
		outcome := "PASS"
		if t.Failed() {
			outcome = "FAIL"
		}
		r.Printf("--- %s %s (%.1fs)", outcome, t.Name(), time.Since(s.start).Seconds())
	})
	return s
}

// line writes "KIND     text", the text wrapped under itself.
func (s *Scenario) line(kind, text string) {
	pad := fmt.Sprintf("%-17s", kind)
	indent := strings.Repeat(" ", len(pad))
	s.Report.Printf("%s%s", pad, strings.ReplaceAll(text, "\n", "\n"+indent))
	s.Report.record(stepRecord{Test: s.T.Name(), Target: s.Report.Target, Kind: kind, Text: text,
		Outcome: "info", Started: time.Now().UTC().Format(time.RFC3339Nano)})
}

// Note writes a line of context that is neither an action nor a check.
func (s *Scenario) Note(text string) { s.line(kindNote, text) }

// Detail writes indented lines under the last step: what was seen.
func (s *Scenario) Detail(text string) {
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		s.Report.Printf("%s%s", strings.Repeat(" ", 19), l)
	}
}

// Setup runs a step that prepares the scenario.
func (s *Scenario) Setup(text string, fn func() (string, error)) string {
	s.T.Helper()
	return s.step(kindSetup, text, 0, fn)
}

// SetupDB runs a direct database edit. text must say what is changed and
// why, since the edit stands in for something the scenario doesn't wait for.
func (s *Scenario) SetupDB(text string, fn func() (string, error)) string {
	s.T.Helper()
	return s.step(kindSetupDB, text, 0, fn)
}

// Action runs a step that does what the scenario is about.
func (s *Scenario) Action(text string, fn func() (string, error)) string {
	s.T.Helper()
	return s.step(kindAction, text, 0, fn)
}

// Verify retries fn until it succeeds or within runs out; fn returns what it
// saw, printed under the step either way.
func (s *Scenario) Verify(text string, within time.Duration, fn func() (string, error)) string {
	s.T.Helper()
	return s.step(kindVerify, text, within, fn)
}

// Wait waits d on purpose, in real time.
func (s *Scenario) Wait(text string, d time.Duration) {
	s.line(kindWait, fmt.Sprintf("%s (%s)", text, d))
	time.Sleep(d)
}

func (s *Scenario) step(kind, text string, within time.Duration, fn func() (string, error)) string {
	s.T.Helper()
	pad := fmt.Sprintf("%-17s", kind)
	s.Report.Printf("%s%s", pad, text)
	started := time.Now()
	deadline := started.Add(within)
	var detail string
	var err error
	for {
		detail, err = fn()
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	took := time.Since(started).Seconds()
	rec := stepRecord{Test: s.T.Name(), Target: s.Report.Target, Kind: kind, Text: text,
		Detail: detail, Started: started.UTC().Format(time.RFC3339Nano), Duration: took}
	if err != nil {
		rec.Outcome = "fail"
		rec.Detail = strings.TrimSpace(detail + "\n" + err.Error())
		s.Report.record(rec)
		s.Report.Printf("%sFAIL after %.1fs: %v", strings.Repeat(" ", 17), took, err)
		if detail != "" {
			s.Detail("last seen:\n" + detail)
		}
		s.Detail("logs: " + filepath.Join(s.Report.Dir, "logs"))
		s.T.FailNow()
	}
	rec.Outcome = "ok"
	s.Report.record(rec)
	s.Report.Printf("%sok %.1fs", strings.Repeat(" ", 17), took)
	if detail != "" {
		s.Detail(detail)
	}
	return detail
}
