//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Test 07 in a supervisor_rollback fleet, and the case behind
// supervisor-rollback-workflow.drawio #11's rule: a second push of the
// failing B inside the supervisor's restore window (after it restored A,
// before its APPLIED for A). The server never does this itself (#14, #15
// push an offered row once); the database clears v2's pushed_at so the next
// poll's #16 pushes B again. Spike E6 saw a burst of such pushes leave the
// supervisor crash-looping on B; this is one push, at the poll's own pace.
func Test08_SupervisorRollback_SecondPushOfFailingConfigInRestoreWindow(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose supervisor just restored A after failing on B (as in test 03, inside its\n"+
			"30 s window) is pushed B a second time: does the supervisor restore A again, or is it left\n"+
			"crash-looping on B? The server never does this itself; the database forces it.",
		"test 03's first half", "then #3 no", "#8 yes", "#10 no", "#12 no", "#14 no", "#16 pushed again",
		"#4 FAILED goes on", "#4 APPLIED another hash", "#6 rolled_back")
	r := supervisorFailOnB(ctx, t, s, "supervisor-repush")

	s.SetupDB("clearing v2's (B's) pushed_at, the state of a row not yet pushed, so the next poll's #16 pushes B a second time inside the restore window", func() (string, error) {
		if err := db.ReofferUnpushed(ctx, r.id, 2); err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		return FormatHistory(h, r.names), err
	})

	var pushed time.Time
	s.Verify("the next poll pushes B again (#3 no, #8 yes, #10 no, #12 no, #14 no, #16), inside the 30 s window", 30*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if len(h) != 2 || h[1].PushedAt == nil {
			return seen, fmt.Errorf("v2 isn't pushed again yet")
		}
		pushed = *h[1].PushedAt
		after := pushed.Sub(r.failure.ReportedAt)
		seen += fmt.Sprintf("\npushed %.1fs after the first FAILED for B", after.Seconds())
		if after >= supervisorApplyTimeout {
			return seen, fmt.Errorf("the second push came after the restore window (%s)", supervisorApplyTimeout)
		}
		return seen, nil
	})

	var failure CollectorError
	s.Verify("the collector fails on B again after the second push", 90*time.Second, func() (string, error) {
		var seen string
		var err error
		failure, seen, err = failsAgainAfter(ctx, r, pushed, 2)
		return seen, err
	})

	s.Verify("the supervisor restores A again, not left crash-looping on B: A's health check answers", 20*time.Second, func() (string, error) {
		ok, seen := r.col.Healthy(portA)
		if !ok {
			c, _ := onlyCollector(ctx, r.org, r.fleet.ID)
			return seen + "\n" + describe(c, r.names), fmt.Errorf("A's health check doesn't answer: the supervisor hasn't restored A")
		}
		return seen, nil
	})

	s.Verify("once its apply timeout runs out the supervisor reports APPLIED for A, and that poll marks v2 rolled_back (#4 another hash, #6)", 90*time.Second, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return describe(c, r.names), err
		}
		seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names)
		if c.Effective == nil || c.Effective.Status != "applied" || c.Effective.SHA256 != r.a {
			return seen, fmt.Errorf("the collector doesn't report APPLIED for A yet")
		}
		if err := wantHistory(h, r.names, "A served_success", "B rolled_back"); err != nil {
			return seen, err
		}
		applied, err := time.Parse(time.RFC3339Nano, c.Effective.At)
		if err != nil {
			return seen, err
		}
		return seen + fmt.Sprintf("\nAPPLIED for A came %.1fs after the second FAILED for B",
			applied.Sub(failure.ReportedAt).Seconds()), nil
	})

	s.Verify("the server pushed B no third time (#14, #15): v2's pushed_at is still the second push; sync reads rolledBack", 10*time.Second, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return describe(c, r.names), err
		}
		seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names)
		if h[1].PushedAt == nil || !h[1].PushedAt.Equal(pushed) {
			return seen, fmt.Errorf("v2's pushed_at moved from %s", pushed.UTC().Format("15:04:05.000"))
		}
		if c.Sync != "rolledBack" {
			return seen, fmt.Errorf("sync is %s, want rolledBack", c.Sync)
		}
		return seen, nil
	})
	r.lookAround(s)
}
