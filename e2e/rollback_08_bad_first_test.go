//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// badFirst starts a collector, in a fleet of mode, whose first configuration
// is B: it has nothing earlier to go back to. It returns once the collector
// reports FAILED for B, with that failure.
func badFirst(ctx context.Context, t *testing.T, s *Scenario, mode, container string) (*rolledBack, CollectorError) {
	t.Helper()
	broken := readConfig(t, "broken-unknown-exporter.yaml")
	r := &rolledBack{b: SHA256(broken), configuration: uuid.NewString()}
	r.names = map[string]string{r.b: "B"}
	supervisorFile := ""
	if mode == "supervisor_rollback" {
		supervisorFile = "supervisor-rollback.yaml"
	}
	s.Note(fmt.Sprintf("B = testdata/configs/broken-unknown-exporter.yaml (%s…), the collector's first configuration", r.b[:12]))

	s.Setup("an organization and a fleet with configRollback "+mode, func() (string, error) {
		var err error
		if r.org, err = api.CreateOrganization(ctx, "e2e "+t.Name()); err != nil {
			return "", err
		}
		r.fleet, err = api.CreateFleet(ctx, r.org, "bad-first", mode)
		return fmt.Sprintf("organization %s\nfleet %s, Default group %s", r.org, r.fleet.ID, r.fleet.DefaultGroupID), err
	})
	s.Setup("publishing B (an exporter type that doesn't exist) as version 1 and assigning it to the Default group", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-bad-first", 1, broken)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})
	s.Action("starting a real collector in the Default group: its first configuration is the bad B", func() (string, error) {
		var err error
		r.col, err = startCollector(ctx, t, container, r.fleet.DefaultBearer, r.fleet.DefaultGroupID, supervisorFile)
		if err != nil {
			return "", err
		}
		return "container " + r.col.Name, nil
	})
	var failure CollectorError
	s.Verify("the collector enrolls, is pushed B, and reports FAILED for it", 2*time.Minute, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		r.id = c.ID
		errs, err := api.Errors(ctx, r.org, r.fleet.ID, r.id)
		if err != nil {
			return describe(c, r.names), err
		}
		for _, e := range errs {
			if e.ConfigSHA256 != nil && *e.ConfigSHA256 == r.b {
				failure = e
				return fmt.Sprintf("reported at %s (UTC): %s", e.ReportedAt.UTC().Format("15:04:05.000"), e.Message), nil
			}
		}
		return describe(c, r.names), fmt.Errorf("no FAILED for B yet")
	})
	return r, failure
}

// collectorDown checks no test configuration's health check answers: the
// collector runs no configuration.
func collectorDown(r *rolledBack) (string, error) {
	okA, seenA := r.col.Healthy(portA)
	okC, seenC := r.col.Healthy(portC)
	seen := seenA + "\n" + seenC
	if okA || okC {
		return seen, fmt.Errorf("a health check answers: the collector runs a configuration")
	}
	return seen, nil
}

// telflo-rollback-workflow.drawio #6 with no target: the collector's first
// configuration fails, so there is nothing to roll back to. The row is marked
// failed and nothing is pushed; a good configuration C then recovers it.
func Test13_TelfloRollback_BadFirstConfigHasNoTarget(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector in a telflo_rollback fleet whose very first configuration fails has nothing to\n"+
			"roll back to: the row is marked failed, nothing is pushed, the collector is left down and\n"+
			"reads failed, until a new valid configuration C recovers it.",
		"telflo #1", "#2", "#3 yes", "#4 yes", "#5 failed, offered", "#6 no target: marked failed", "#12 yes (failed)",
		"#13 within 3 minutes: nothing", "sync failed", "then #3 yes, #5 no, #7 no, #9-#11", "#7, #8", "sync inSync")
	r, failure := badFirst(ctx, t, s, "telflo_rollback", "bad-first")

	s.Verify("the poll that reported the failure marks v1 failed and pushes nothing (#3-#5, #6: no target)", 10*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		polls, err := spans.Polls(failure.ReportedAt.Add(-time.Second))
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names) + "\n" + FormatPolls(polls)
		if err := wantHistory(h, r.names, "B failed"); err != nil {
			return seen, err
		}
		gap := h[0].ChangedAt.Sub(failure.ReportedAt)
		if gap < -time.Second || gap > time.Second {
			return seen, fmt.Errorf("v1 changed %s from the failure's report: not the same poll", gap)
		}
		marked := false
		for _, p := range polls {
			marked = marked || p.Outcome == "config_marked_failed"
		}
		if !marked {
			return seen, fmt.Errorf("no config_marked_failed poll")
		}
		return seen, nil
	})

	s.Wait("watching two more polls", 2*heartbeat+5*time.Second)
	s.Verify("nothing more is pushed (#12 yes: failed; #13 re-pushes a failed row only 3 minutes after its push), and the collector is left down: no health check answers, and sync reads failed", 0, func() (string, error) {
		seen, err := noPushSince(failure.ReportedAt.Add(time.Millisecond))()
		if err != nil {
			return seen, err
		}
		down, err := collectorDown(r)
		seen += "\n" + down
		if err != nil {
			return seen, err
		}
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return seen, err
		}
		seen += "\n" + describe(c, r.names)
		if c.Sync != "failed" {
			return seen, fmt.Errorf("sync is %s, want failed", c.Sync)
		}
		return seen, nil
	})

	rollForwardToC(ctx, t, s, r, forward{pubNumber: 2, applyWithin: 90 * time.Second,
		offerSteps: "#3 yes, #4 yes, #5 no (failed, not offered), #7 no, #9-#11", applySteps: "#7, #8"})
	r.lookAround(s)
}

// supervisor-rollback-workflow.drawio's no-restore case: the collector's
// first configuration fails, so its supervisor has nothing saved to restore.
// The row stays offered, nothing is pushed, the collector reads failed; a
// good configuration C then recovers it, and the offered row is superseded.
func Test14_SupervisorRollback_BadFirstConfigHasNothingToRestore(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose supervisor rolls back itself, and whose very first configuration fails,\n"+
			"has nothing saved to restore: the row stays offered, nothing is pushed, the collector is\n"+
			"left down and reads failed, until a new valid configuration C recovers it (and the\n"+
			"offered row is superseded).",
		"supervisor #1", "#2", "#3 yes", "#4 FAILED goes on", "#7", "#8 yes", "#10 no", "#12 yes", "#13 nothing",
		"sync failed", "then #3 yes", "#4 FAILED goes on", "#8 no", "#9 new version, previous superseded", "#3-#5", "sync inSync")
	r, failure := badFirst(ctx, t, s, "supervisor_rollback", "supervisor-bad-first")

	s.Verify("the server records the failure and pushes nothing (#4 FAILED goes on, #12 yes, #13): v1 B stays offered", 10*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		return seen, wantHistory(h, r.names, "B offered")
	})

	s.Wait("watching past the supervisor's 30 s apply timeout: with nothing saved, it has nothing to restore", supervisorApplyTimeout+10*time.Second)
	s.Verify("no restore: no APPLIED came, v1 B is still offered, nothing was pushed since the failure, the collector is left down, and sync reads failed", 0, func() (string, error) {
		seen, err := noPushSince(failure.ReportedAt.Add(time.Millisecond))()
		if err != nil {
			return seen, err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return seen, err
		}
		seen += "\n" + FormatHistory(h, r.names)
		if err := wantHistory(h, r.names, "B offered"); err != nil {
			return seen, err
		}
		down, err := collectorDown(r)
		seen += "\n" + down
		if err != nil {
			return seen, err
		}
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return seen, err
		}
		seen += "\n" + describe(c, r.names)
		if c.Effective == nil || c.Effective.Status != "failed" || c.Effective.SHA256 != r.b {
			return seen, fmt.Errorf("the collector doesn't report FAILED for B")
		}
		if c.Sync != "failed" {
			return seen, fmt.Errorf("sync is %s, want failed", c.Sync)
		}
		return seen, nil
	})

	rollForwardToC(ctx, t, s, r, forward{pubNumber: 2, applyWithin: supervisorApplyTimeout + 90*time.Second,
		offerSteps: "#3 yes, #4 FAILED goes on, #7, #8 no, #9", applySteps: "#3, #4, #5", supersedes: true})
	r.lookAround(s)
}
