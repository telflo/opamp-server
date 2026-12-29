//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// The read between a retry and the poll that sends it (decision 16): the
// retry's row is offered and never pushed while the collector still runs
// the rollback's target A, another hash than the one served (B), which
// read drifted before the fix. It reads pending, in the collector's sync
// and the fleet's summary, until the next poll sends the retry.
//
// The window is one heartbeat at most (10 s here), too short to read
// reliably, so the test freezes the collector's container (docker pause)
// before the retry and holds it open: no poll comes, and the collector
// resumes with the same state when unpaused. A restart would do the same
// for a telflo_rollback collector, but a supervisor replays its stored
// FAILED on restart (test 20), which isn't what this test is about.

// retryWaitsPending is the shared middle: freeze the rolled-back
// collector, retry B, and read pending (not drifted) while the retry waits,
// across more than two heartbeats; then unpause it and see the next poll
// push the retry. It returns when v3 is pushed.
func retryWaitsPending(ctx context.Context, t *testing.T, s *Scenario, r *rolledBack) {
	t.Helper()
	s.Action("freezing the collector (docker pause), so no poll comes until the test resumes it", func() (string, error) {
		if err := target.PauseCollector(ctx, r.col); err != nil {
			return "", err
		}
		t.Cleanup(func() { _ = target.UnpauseCollector(context.Background(), r.col) }) // before the stop
		return "container " + r.col.Name + " paused", nil
	})

	s.Action("retrying B: POST …/collectors/{id}/retry", func() (string, error) {
		version, err := api.Retry(ctx, r.org, r.fleet.ID, r.id)
		if err != nil {
			return "", err
		}
		if version != 3 {
			return "", fmt.Errorf("the retry answered version %d, want 3", version)
		}
		return "201: the retry is history version 3", nil
	})

	pending := func(when string) func() (string, error) {
		return func() (string, error) {
			c, err := onlyCollector(ctx, r.org, r.fleet.ID)
			if err != nil {
				return "", err
			}
			h, err := db.History(ctx, r.id)
			if err != nil {
				return describe(c, r.names), err
			}
			summary, err := api.Summary(ctx, r.org, r.fleet.ID)
			if err != nil {
				return describe(c, r.names), err
			}
			seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names) +
				fmt.Sprintf("\nfleet summary: %d collector(s), pending %d, drifted %d, rolledBack %d",
					summary.Collectors, summary.Pending, summary.Drifted, summary.RolledBack)
			if c.Effective != nil && c.Effective.Publication != nil {
				p := c.Effective.Publication
				seen += fmt.Sprintf("\neffective.publication: %s version %d", p.Configuration.Name, p.Version.Number)
			}
			if err := wantHistory(h, r.names, "A served_success", "B rolled_back", "B offered"); err != nil {
				return seen, err
			}
			if h[2].PushedAt != nil {
				return seen, fmt.Errorf("v3 was pushed %s: a poll came", when)
			}
			if c.Served == nil || c.Served.SHA256 != r.b {
				return seen, fmt.Errorf("served isn't B")
			}
			if c.Effective == nil || c.Effective.Status != "applied" || c.Effective.SHA256 != r.a {
				return seen, fmt.Errorf("the collector doesn't report APPLIED for A")
			}
			if p := c.Effective.Publication; p == nil || p.Version.Number != 1 {
				return seen, fmt.Errorf("effective.publication doesn't name version 1 (A)")
			}
			if c.Sync != "pending" {
				return seen, fmt.Errorf("sync is %s, want pending", c.Sync)
			}
			if summary.Pending != 1 || summary.Drifted != 0 || summary.RolledBack != 0 {
				return seen, fmt.Errorf("the fleet summary doesn't count it pending")
			}
			return seen, nil
		}
	}
	s.Verify("while the retry waits, the collector reads pending, not drifted: v3 B is offered and never pushed, served is B, "+
		"it runs A (APPLIED, effective.publication version 1), and the fleet summary counts it pending", 0, pending("already"))

	s.Wait("holding the window open past two heartbeats (10 s each)", 25*time.Second)
	s.Verify("it still reads pending, and v3 is still unpushed: the read holds for as long as the retry waits", 0, pending("while paused"))

	var resumed time.Time
	s.Action("resuming the collector (docker unpause)", func() (string, error) {
		if err := target.UnpauseCollector(ctx, r.col); err != nil {
			return "", err
		}
		resumed = time.Now()
		return "container " + r.col.Name + " running", nil
	})

	s.Verify("the next poll pushes the retry (#16: a retry not yet pushed)", 30*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if len(h) < 3 || h[2].PushedAt == nil {
			return seen, fmt.Errorf("v3 isn't pushed yet")
		}
		return seen + fmt.Sprintf("\nv3 pushed %.1fs after the collector resumed", h[2].PushedAt.Sub(resumed).Seconds()), nil
	})
}

// retriedRolledBackAgain is the end both modes share: B fails again, the
// collector is back on A, v3 is rolled_back and sync reads rolledBack.
func retriedRolledBackAgain(ctx context.Context, s *Scenario, r *rolledBack, who string, within time.Duration) {
	s.Verify("B fails again and "+who+": v3 is rolled_back, the collector reports APPLIED for A and reads rolledBack", within, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return describe(c, r.names), err
		}
		seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names)
		if err := wantHistory(h, r.names, "A served_success", "B rolled_back", "B rolled_back"); err != nil {
			return seen, err
		}
		if c.Effective == nil || c.Effective.Status != "applied" || c.Effective.SHA256 != r.a {
			return seen, fmt.Errorf("the collector doesn't report APPLIED for A yet")
		}
		if c.Sync != "rolledBack" {
			return seen, fmt.Errorf("sync is %s, want rolledBack", c.Sync)
		}
		ok, health := r.col.Healthy(portA)
		seen += "\n" + health
		if !ok {
			return seen, fmt.Errorf("A's health check doesn't answer")
		}
		return seen, nil
	})
}

func Test23_TelfloRollback_RetryReadsPendingUntilSent(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector rolled back to A (as in test 01) is retried on B while it can't poll: until\n"+
			"its next poll sends the retry it reads pending, not drifted, though it runs A and was\n"+
			"last served B. Resumed, it is sent B, fails, and is rolled back to A again.",
		"test 01's", "then retry", "sync pending (decision 16)", "#16 retry pushed", "#3-#6 rolled back again")
	r := failAndRollBack(ctx, t, s, "retry-pending")
	retryWaitsPending(ctx, t, s, r)
	retriedRolledBackAgain(ctx, s, r, "the server rolls it back to A (#3-#6)", 90*time.Second)
	r.lookAround(s)
}

func Test24_SupervisorRollback_RetryReadsPendingUntilSent(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"Test 23 in a supervisor_rollback fleet: a collector whose supervisor rolled back to A is\n"+
			"retried on B while it can't poll, and reads pending, not drifted, until its next poll\n"+
			"sends the retry. Resumed, it fails on B, and the supervisor restores A itself again.",
		"test 03's", "then retry", "sync pending (decision 16)", "#16 retry pushed", "#4 FAILED goes on",
		"#4 APPLIED another hash", "#6 rolled_back")
	r := supervisorFailAndRollBack(ctx, t, s, "supervisor-retry-pending")
	retryWaitsPending(ctx, t, s, r)
	retriedRolledBackAgain(ctx, s, r, "the supervisor restores A itself (#4, #6)", supervisorApplyTimeout+2*time.Minute)
	r.lookAround(s)
}
