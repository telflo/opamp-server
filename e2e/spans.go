//go:build e2e

package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Spans reads the agent endpoint's spans that the trace sink wrote
// (e2e/telemetry/otelcol.yaml): one OTLP JSON export request per line.
type Spans struct{ Path string }

// PushOutcomes are the poll outcomes that send the collector a
// configuration (handlers/agent.go).
var PushOutcomes = []string{"config_pushed", "config_repushed", "rollback_target_pushed", "config_rolled_back"}

// Poll is one agent poll's span: when it started and its opamp.outcome.
type Poll struct {
	At      time.Time
	Outcome string
}

// Polls returns the polls that started at or after since, oldest first.
// Spans don't name the collector: only one collector polls at a time
// (each test stops its own when it ends).
func (s *Spans) Polls(since time.Time) ([]Poll, error) {
	f, err := os.Open(s.Path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var polls []Poll
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		var req struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []struct {
						StartTimeUnixNano string `json:"startTimeUnixNano"`
						Attributes        []struct {
							Key   string `json:"key"`
							Value struct {
								StringValue string `json:"stringValue"`
							} `json:"value"`
						} `json:"attributes"`
					} `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue // a line still being written
		}
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					outcome := ""
					for _, a := range sp.Attributes {
						if a.Key == "opamp.outcome" {
							outcome = a.Value.StringValue
						}
					}
					if outcome == "" {
						continue
					}
					ns, err := strconv.ParseInt(sp.StartTimeUnixNano, 10, 64)
					if err != nil {
						continue
					}
					at := time.Unix(0, ns)
					if !at.Before(since) {
						polls = append(polls, Poll{At: at, Outcome: outcome})
					}
				}
			}
		}
	}
	sort.Slice(polls, func(i, j int) bool { return polls[i].At.Before(polls[j].At) })
	return polls, sc.Err()
}

// Pushes returns the polls since that pushed a configuration.
func (s *Spans) Pushes(since time.Time) ([]Poll, error) {
	polls, err := s.Polls(since)
	var pushes []Poll
	for _, p := range polls {
		for _, o := range PushOutcomes {
			if p.Outcome == o {
				pushes = append(pushes, p)
			}
		}
	}
	return pushes, err
}

// FormatPolls prints polls one per line, times in UTC; a run of three or
// more with the same outcome is one line with its count.
func FormatPolls(polls []Poll) string {
	if len(polls) == 0 {
		return "polls: none"
	}
	var b strings.Builder
	b.WriteString("polls (from the agent endpoint's spans):")
	for i := 0; i < len(polls); {
		j := i
		for j+1 < len(polls) && polls[j+1].Outcome == polls[i].Outcome {
			j++
		}
		if n := j - i + 1; n >= 3 {
			fmt.Fprintf(&b, "\n  %s to %s  %s ×%d", polls[i].At.UTC().Format("15:04:05.000"),
				polls[j].At.UTC().Format("15:04:05.000"), polls[i].Outcome, n)
			i = j + 1
			continue
		}
		fmt.Fprintf(&b, "\n  %s  %s", polls[i].At.UTC().Format("15:04:05.000"), polls[i].Outcome)
		i++
	}
	return b.String()
}
