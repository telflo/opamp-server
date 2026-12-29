//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Test 05 in a supervisor_rollback fleet. The retry route offers the
// rolled-back B again as v3; the next poll pushes it
// (supervisor-rollback-workflow.drawio #16: a retry not yet pushed); the
// collector fails on it again, the supervisor restores A itself again, and
// its APPLIED for A marks v3 rolled_back (#4, #6); the server never pushes v3
// a second time (#14, #15). Then C rolls it forward as in test 04.
//
// A retry straight after a restore is restored again: this test showed the
// spec's earlier "it won't restore twice in a row" wrong (2026-12-27).
func Test06_SupervisorRollback_RetryFailsAgainThenRollsForward(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose supervisor rolled back to A (as in test 03) is retried on B: the retry\n"+
			"offers B's exact bytes again as a new history row, the collector fails on it again, the\n"+
			"supervisor restores A itself again and the server records it, and a new valid\n"+
			"configuration C then rolls it forward (as in test 04).",
		"test 03's", "then retry", "#3 no", "#8 yes", "#10 no", "#12 no", "#14 no", "#16 retry pushed",
		"#4 FAILED goes on", "#4 APPLIED another hash", "#6 rolled_back, nothing pushed", "then test 04's roll forward")
	r := supervisorFailAndRollBack(ctx, t, s, "supervisor-retry")

	var version int
	s.Action("retrying B: POST …/collectors/{id}/retry", func() (string, error) {
		var err error
		version, err = api.Retry(ctx, r.org, r.fleet.ID, r.id)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("201: the retry is history version %d", version), nil
	})

	s.Verify("the retry is v3: B's exact bytes (the same hash) offered again, and the rows before it are unchanged", 0, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if version != 3 {
			return seen, fmt.Errorf("the retry answered version %d, want 3", version)
		}
		if len(h) != 3 || h[2].Hash != r.b {
			return seen, fmt.Errorf("v3 isn't B")
		}
		if err := wantHistory(h[:2], r.names, "A served_success", "B rolled_back"); err != nil {
			return seen, err
		}
		state := "not pushed yet"
		if h[2].PushedAt != nil {
			state = "already pushed by a poll since"
		}
		return seen + "\nv3 is " + h[2].Status + ", " + state, nil
	})

	var v3Pushed time.Time
	s.Verify("the next poll pushes the retry (#3 no, #8 yes, #10 no, #12 no, #14 no, #16: a retry not yet pushed)", 30*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if len(h) < 3 || h[2].PushedAt == nil {
			return seen, fmt.Errorf("v3 isn't pushed yet")
		}
		v3Pushed = *h[2].PushedAt
		return seen, nil
	})

	var failure CollectorError
	s.Verify("the collector fails on B again: it reports FAILED for B after the retry's push, and v3 stays offered (#4 FAILED goes on)", 90*time.Second, func() (string, error) {
		errs, err := api.Errors(ctx, r.org, r.fleet.ID, r.id)
		if err != nil {
			return "", err
		}
		n, found := 0, false
		for _, e := range errs { // newest first
			if e.ConfigSHA256 != nil && *e.ConfigSHA256 == r.b {
				n++
				if !found && e.ReportedAt.After(v3Pushed) {
					failure, found = e, true
				}
			}
		}
		if !found {
			return fmt.Sprintf("%d failures for B so far, none after the retry's push", n), fmt.Errorf("no new FAILED for B yet")
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := fmt.Sprintf("reported at %s (UTC); %d failures for B in its error history\n%s",
			failure.ReportedAt.UTC().Format("15:04:05.000"), n, FormatHistory(h, r.names))
		if n != 2 {
			return seen, fmt.Errorf("want 2 failures for B: the first push's and the retry's")
		}
		return seen, wantHistory(h, r.names, "A served_success", "B rolled_back", "B offered")
	})

	s.Verify("the supervisor restored A itself again (a second restore, straight after the first): A's health check answers", 20*time.Second, func() (string, error) {
		ok, seen := r.col.Healthy(portA)
		if !ok {
			c, _ := onlyCollector(ctx, r.org, r.fleet.ID)
			return seen + "\n" + describe(c, r.names), fmt.Errorf("A's health check doesn't answer: the supervisor didn't restore A a second time")
		}
		return seen, nil
	})

	s.Verify("once its apply timeout runs out the supervisor reports APPLIED for A, and that poll marks v3 rolled_back (#4 another hash, #6)", 90*time.Second, func() (string, error) {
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
		if err := wantHistory(h, r.names, "A served_success", "B rolled_back", "B rolled_back"); err != nil {
			return seen, err
		}
		applied, err := time.Parse(time.RFC3339Nano, c.Effective.At)
		if err != nil {
			return seen, err
		}
		return seen + fmt.Sprintf("\nAPPLIED for A came %.1fs after the second FAILED for B",
			applied.Sub(failure.ReportedAt).Seconds()), nil
	})

	s.Verify("the server pushed the retry once (#14, #15 never push an offered row again): v3's pushed_at is still its first push; sync reads rolledBack", 10*time.Second, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return describe(c, r.names), err
		}
		seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names)
		if h[2].PushedAt == nil || !h[2].PushedAt.Equal(v3Pushed) {
			return seen, fmt.Errorf("v3's pushed_at moved from %s", v3Pushed.UTC().Format("15:04:05.000"))
		}
		if c.Sync != "rolledBack" {
			return seen, fmt.Errorf("sync is %s, want rolledBack", c.Sync)
		}
		return seen, nil
	})

	rollForwardToC(ctx, t, s, r, supervisorForward)
	r.lookAround(s)
}
