//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Documented in docs/STATE_MODEL.md (from spike E5b): a supervisor restarted
// inside its apply-timeout window, after restoring A and before reporting
// APPLIED for it, reports FAILED for B from its stored state and never
// APPLIED for A. The row stays offered and the collector reads failed until a
// retry or a new configuration: C here, which supersedes the row. Meanwhile
// the collector runs A, the restored configuration.
// supervisor_rollback only: in telflo_rollback the server rolls back on the
// FAILED itself, with no window.
func Test20_SupervisorRollback_RestartInsideRestoreWindow(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose supervisor restored A after failing on B is restarted inside its 30 s\n"+
			"window, before it reports APPLIED for A: as documented, it reports FAILED for B from its\n"+
			"stored state and never APPLIED for A, so B's row stays offered and the collector reads\n"+
			"failed though it runs A, until a new valid configuration C supersedes the row.",
		"test 03's first half", "then a restart", "#4 FAILED goes on", "#12 yes", "#13 nothing", "sync failed",
		"then #3 yes, #4 FAILED goes on, #7, #8 no, #9 (v2 superseded)", "#3-#5")
	r := supervisorFailOnB(ctx, t, s, "supervisor-restart")

	s.Wait("letting the restored A run, to mid-window", 10*time.Second)
	var restarted time.Time
	s.Action("restarting the collector's container inside the window (the supervisor keeps its stored state)", func() (string, error) {
		since := time.Since(r.failure.ReportedAt)
		if err := target.RestartCollector(ctx, r.col); err != nil {
			return "", err
		}
		restarted = time.Now()
		return fmt.Sprintf("restarted %.1fs after the FAILED for B, before its 30 s apply timeout ran out", since.Seconds()), nil
	})

	s.Wait("watching past the window: the APPLIED for A would have come by now", supervisorApplyTimeout+10*time.Second)
	s.Verify("no APPLIED for A came: v2 B is still offered, the collector reports FAILED for B and reads failed, though it runs A (A's health check answers); nothing was pushed", 0, func() (string, error) {
		c, desc, err := storedStatus(ctx, r)
		if err != nil {
			return desc, err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return desc, err
		}
		seen := desc + "\n" + FormatHistory(h, r.names)
		pushes, err := noPushSince(restarted)()
		seen += "\n" + pushes
		if err != nil {
			return seen, err
		}
		ok, health := r.col.Healthy(portA)
		seen += "\n" + health
		if !ok {
			return seen, fmt.Errorf("A's health check doesn't answer: the collector doesn't run A")
		}
		if err := wantHistory(h, r.names, "A served_success", "B offered"); err != nil {
			return seen, err
		}
		if c.Effective == nil || c.Effective.Status != "failed" || c.Effective.SHA256 != r.b {
			return seen, fmt.Errorf("the collector doesn't report FAILED for B")
		}
		if c.Sync != "failed" {
			return seen, fmt.Errorf("sync is %s, want failed", c.Sync)
		}
		return seen, nil
	})

	rollForwardToC(ctx, t, s, r, forward{pubNumber: 3, applyWithin: supervisorApplyTimeout + 90*time.Second,
		offerSteps: "#3 yes, #4 FAILED goes on, #7, #8 no, #9", applySteps: "#3, #4, #5", supersedes: true})
	r.lookAround(s)
}
