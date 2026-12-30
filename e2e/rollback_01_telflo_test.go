//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func readConfig(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "configs", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// onlyCollector is the fleet's one collector.
func onlyCollector(ctx context.Context, org, fleet string) (CollectorView, error) {
	cs, err := api.Collectors(ctx, org, fleet)
	if err != nil {
		return CollectorView{}, err
	}
	if len(cs) != 1 {
		return CollectorView{}, fmt.Errorf("the fleet has %d collectors, want 1", len(cs))
	}
	return cs[0], nil
}

func describe(c CollectorView, names map[string]string) string {
	eff := "none"
	if c.Effective != nil {
		eff = c.Effective.Status + " " + nameOf(c.Effective.SHA256, names) + " at " + c.Effective.At
	}
	served := "none"
	if c.Served != nil {
		served = nameOf(c.Served.SHA256, names)
	}
	return fmt.Sprintf("collector %s (%s): liveness %s, sync %s, served %s, effective %s",
		c.Name, c.ID, c.Liveness, c.Sync, served, eff)
}

// wantHistory checks the collector's config_hist is exactly want, each
// entry "<config name> <status>", oldest first.
func wantHistory(h []HistRow, names map[string]string, want ...string) error {
	got := make([]string, len(h))
	for i, r := range h {
		got[i] = names[r.Hash] + " " + r.Status
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		return fmt.Errorf("history is %v, want %v", got, want)
	}
	return nil
}

// The marker ports of the test configurations (testdata/configs).
const (
	portA = 13133 // good.yaml
	portC = 13134 // good-c.yaml
)

// rolledBack is a collector in a telflo_rollback fleet that ran A, failed on
// B, and was rolled back to A: what failAndRollBack leaves.
type rolledBack struct {
	org           string
	fleet         Fleet
	configuration string // the configuration A and B are versions 1 and 2 of
	col           *Collector
	id            string // the collector's id
	names         map[string]string
	a, b          string // A's and B's hashes

	// Set by supervisorFailOnB for supervisorRollbackRecorded: v1 and v2
	// as they were before the rollback, and the FAILED for B.
	v1, v2  HistRow
	failure CollectorError
}

// failAndRollBack is telflo-rollback-workflow.drawio #1 to #6, on the target
// branch: a collector applies A, fails on B, and is sent A on the poll that
// reports the failure. container names the collector's container.
func failAndRollBack(ctx context.Context, t *testing.T, s *Scenario, container string) *rolledBack {
	t.Helper()
	good, broken := readConfig(t, "good.yaml"), readConfig(t, "broken-unknown-exporter.yaml")
	r := &rolledBack{a: SHA256(good), b: SHA256(broken), configuration: uuid.NewString()}
	r.names = map[string]string{r.a: "A", r.b: "B"}
	s.Note(fmt.Sprintf("A = testdata/configs/good.yaml (%s…), health check on %d\nB = testdata/configs/broken-unknown-exporter.yaml (%s…)",
		r.a[:12], portA, r.b[:12]))

	s.Setup("an organization and a fleet with configRollback telflo_rollback", func() (string, error) {
		var err error
		if r.org, err = api.CreateOrganization(ctx, "e2e "+t.Name()); err != nil {
			return "", err
		}
		r.fleet, err = api.CreateFleet(ctx, r.org, "rollback", "telflo_rollback")
		return fmt.Sprintf("organization %s\nfleet %s, Default group %s", r.org, r.fleet.ID, r.fleet.DefaultGroupID), err
	})

	s.Setup("publishing A as version 1 and assigning it to the Default group", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-rollback", 1, good)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})

	s.Action("starting a real collector (opampsupervisor and otelcol-contrib "+target.SupervisorVersion+") in the Default group", func() (string, error) {
		var err error
		r.col, err = startCollector(ctx, t, container, r.fleet.DefaultBearer, r.fleet.DefaultGroupID, "")
		if err != nil {
			return "", err
		}
		return "container " + r.col.Name, nil
	})

	s.Verify("the collector enrolls and applies A: history v1 is A, served_success", 2*time.Minute, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		r.id = c.ID
		h, err := db.History(ctx, c.ID)
		if err != nil {
			return describe(c, r.names), err
		}
		seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names)
		if c.Effective == nil || c.Effective.Status != "applied" || c.Effective.SHA256 != r.a {
			return seen, fmt.Errorf("the collector doesn't report APPLIED for A yet")
		}
		return seen, wantHistory(h, r.names, "A served_success")
	})

	s.Verify("the collector really runs A: A's health check answers", time.Minute, func() (string, error) {
		ok, seen := r.col.Healthy(portA)
		if !ok {
			return seen, fmt.Errorf("A's health check doesn't answer")
		}
		return seen, nil
	})

	s.Action("sending a bad configuration: publishing B (an exporter type that doesn't exist) as version 2 and assigning it", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-rollback", 2, broken)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})

	var failure CollectorError
	s.Verify("the collector reports FAILED for B (#2: the hash is the message's)", 90*time.Second, func() (string, error) {
		errs, err := api.Errors(ctx, r.org, r.fleet.ID, r.id)
		if err != nil {
			return "", err
		}
		for _, e := range errs {
			if e.ConfigSHA256 != nil && *e.ConfigSHA256 == r.b {
				failure = e
				msg := e.Message
				if len(msg) > 300 {
					msg = msg[:300] + "…"
				}
				return fmt.Sprintf("reported at %s (UTC)\nits error: %s", e.ReportedAt.UTC().Format("15:04:05.000"), msg), nil
			}
		}
		return fmt.Sprintf("%d errors so far, none for B", len(errs)), fmt.Errorf("no FAILED for B yet")
	})

	s.Verify("the rollback occurred on the poll that reported the failure (#3-#6): v2 B is rolled_back at that poll's time, and no row was added", 10*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if err := wantHistory(h, r.names, "A served_success", "B rolled_back"); err != nil {
			return seen, err
		}
		gap := h[1].ChangedAt.Sub(failure.ReportedAt)
		if gap < -time.Second || gap > time.Second {
			return seen, fmt.Errorf("v2 changed at %s, %s from the failure's report: not the same poll",
				h[1].ChangedAt.UTC().Format("15:04:05.000"), gap)
		}
		return seen + fmt.Sprintf("\nv2 changed %s after the failure was recorded: the same poll", gap), nil
	})

	s.Verify("the collector runs A again: it reports APPLIED for A, and A's health check answers", 90*time.Second, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		seen := describe(c, r.names)
		if c.Effective == nil || c.Effective.Status != "applied" || c.Effective.SHA256 != r.a {
			return seen, fmt.Errorf("the collector doesn't report APPLIED for A yet")
		}
		ok, health := r.col.Healthy(portA)
		seen += "\n" + health
		if !ok {
			return seen, fmt.Errorf("A's health check doesn't answer")
		}
		return seen, nil
	})

	s.Verify("the collector's sync reads rolledBack, and its history is unchanged", 10*time.Second, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		h, err := db.History(ctx, c.ID)
		if err != nil {
			return "", err
		}
		seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names)
		if c.Sync != "rolledBack" {
			return seen, fmt.Errorf("sync is %s, want rolledBack", c.Sync)
		}
		return seen, wantHistory(h, r.names, "A served_success", "B rolled_back")
	})
	return r
}

func (r *rolledBack) lookAround(s *Scenario) {
	s.Note(fmt.Sprintf("to look around: collector id %s, organization %s\n"+
		"  select * from opamp_server.config_hist where collector_instance_id = '%s' order by version;", r.id, r.org, r.id))
}

// The rollback itself: telflo-rollback-workflow.drawio #1 to #6, on the
// target branch.
func Test01_TelfloRollback_FailedConfigRollsBackToLastGood(t *testing.T) {
	s := NewScenario(t, report,
		"A collector in a telflo_rollback fleet that fails on a new configuration is sent its\n"+
			"last good configuration on the same poll that reports the failure, and its history\n"+
			"marks the new configuration rolled_back.",
		"telflo #1 poll", "#2 hash from the message", "#3 yes", "#4 yes", "#5 failed, offered", "#6 target pushed",
		"sync rolledBack")
	failAndRollBack(context.Background(), t, s, "rollback").lookAround(s)
}

// After a rollback, a new good configuration: telflo-rollback-workflow.drawio
// #3 no (the collector reports A, the latest row is B), #9-#11 (C is new: v3
// offered and pushed; B's row, rolled_back, isn't superseded), then C's
// APPLIED: #3 yes, #4 yes, #5 no, #7 and #8 (served_success).
func Test02_TelfloRollback_RollsForwardToNewConfigAfterRollback(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector rolled back to A (as in test 01) is sent a new valid configuration C\n"+
			"when C is assigned: it rolls forward, C's history row ends served_success, and the\n"+
			"rolled-back B's row is left as it was.",
		"test 01's", "then #3 no", "#9", "#10 no", "#11 new version pushed", "#3 yes", "#4 yes", "#5 no",
		"#7 offered + APPLIED", "#8 served_success", "sync inSync")
	r := failAndRollBack(ctx, t, s, "rollforward")
	rollForwardToC(ctx, t, s, r, telfloForward)
	r.lookAround(s)
}

// forward says how rollForwardToC runs: C's publication number, how long
// the collector may take to report APPLIED, the diagram steps its two checks
// name, and whether the row before C, still offered, becomes superseded.
type forward struct {
	pubNumber              int
	applyWithin            time.Duration
	offerSteps, applySteps string
	supersedes             bool
}

// The two modes' usual roll forward, after a rollback (C is version 3).
var (
	telfloForward     = forward{pubNumber: 3, applyWithin: 90 * time.Second, offerSteps: "#3 no, #9-#11", applySteps: "#7, #8"}
	supervisorForward = forward{pubNumber: 3, applyWithin: supervisorApplyTimeout + 90*time.Second, offerSteps: "#3 no, #7-#9", applySteps: "#3, #4, #5"}
)

// rollForwardToC publishes C as version f.pubNumber of r's configuration, assigns it,
// and checks the collector rolls forward to it: the next poll adds v3 and
// pushes it (#9-#11 in either diagram) leaving v2 rolled_back, the collector
// reports APPLIED for C within applyWithin of that (#7-#8, or the supervisor
// diagram's #3-#5) and really runs it, and sync reads inSync.
func rollForwardToC(ctx context.Context, t *testing.T, s *Scenario, r *rolledBack, f forward) {
	t.Helper()

	goodC := readConfig(t, "good-c.yaml")
	c := SHA256(goodC)
	r.names[c] = "C"
	s.Note(fmt.Sprintf("C = testdata/configs/good-c.yaml (%s…), health check on %d", c[:12], portC))

	// The history before C: its rows must be left as they are (but the last,
	// when f.supersedes), and C must be the one row added.
	before, err := db.History(ctx, r.id)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]string, 0, len(before)+1)
	for _, h := range before {
		want = append(want, r.names[h.Hash]+" "+h.Status)
	}
	vc := len(before) + 1
	unchanged := "the rows before it are unchanged"
	if f.supersedes {
		want[len(want)-1] = r.names[before[len(before)-1].Hash] + " superseded"
		unchanged = fmt.Sprintf("v%d, still offered, becomes superseded", vc-1)
	}

	s.Action(fmt.Sprintf("rolling forward: publishing C (valid) as version %d and assigning it to the Default group", f.pubNumber), func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-rollback", f.pubNumber, goodC)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})

	s.Verify(fmt.Sprintf("the next poll offers C (%s): v%d C is added and pushed, and %s", f.offerSteps, vc, unchanged), 60*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if len(h) < vc {
			return seen, fmt.Errorf("no v%d yet", vc)
		}
		if h[vc-1].Hash != c || h[vc-1].PushedAt == nil {
			return seen, fmt.Errorf("v%d isn't C, pushed", vc)
		}
		return seen, wantHistory(h[:vc-1], r.names, want...)
	})

	s.Verify(fmt.Sprintf("the collector applies C (%s): it reports APPLIED for C, and v%d is served_success", f.applySteps, vc), f.applyWithin, func() (string, error) {
		col, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return describe(col, r.names), err
		}
		seen := describe(col, r.names) + "\n" + FormatHistory(h, r.names)
		if col.Effective == nil || col.Effective.Status != "applied" || col.Effective.SHA256 != c {
			return seen, fmt.Errorf("the collector doesn't report APPLIED for C yet")
		}
		return seen, wantHistory(h, r.names, append(want, "C served_success")...)
	})

	s.Verify("the collector really runs C: C's health check answers and A's doesn't", time.Minute, func() (string, error) {
		okC, seenC := r.col.Healthy(portC)
		okA, seenA := r.col.Healthy(portA)
		seen := seenC + "\n" + seenA
		if !okC {
			return seen, fmt.Errorf("C's health check doesn't answer")
		}
		if okA {
			return seen, fmt.Errorf("A's health check still answers")
		}
		return seen, nil
	})

	s.Verify("the collector's sync reads inSync, served C", 30*time.Second, func() (string, error) {
		col, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		seen := describe(col, r.names)
		if col.Sync != "inSync" {
			return seen, fmt.Errorf("sync is %s, want inSync", col.Sync)
		}
		if col.Served == nil || col.Served.SHA256 != c {
			return seen, fmt.Errorf("served isn't C")
		}
		return seen, nil
	})
}
