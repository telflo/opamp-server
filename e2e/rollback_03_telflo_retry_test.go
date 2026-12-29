//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A retry between the rollback and the roll forward: the retry route offers
// the rolled-back B again as v3, the next poll pushes it
// (telflo-rollback-workflow.drawio #16: a retry not yet pushed), the
// collector fails on it again and is rolled back to A again (#3-#6, the
// target still v1), then C rolls it forward as in test 02.
func Test05_TelfloRollback_RetryFailsAgainThenRollsForward(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector rolled back to A (as in test 01) is retried on B: the retry offers B's\n"+
			"exact bytes again as a new history row, the collector fails on it again and is rolled\n"+
			"back to A again, and a new valid configuration C then rolls it forward (as in test 02).",
		"test 01's", "then retry", "#12 no", "#14 no", "#16 retry pushed", "#3 yes", "#4 yes", "#5 failed, offered",
		"#6 target pushed (v1 again)", "then test 02's roll forward")
	r := failAndRollBack(ctx, t, s, "retry")

	var retried time.Time
	var version int
	s.Action("retrying B: POST …/collectors/{id}/retry", func() (string, error) {
		retried = time.Now()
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
	s.Verify("the next poll pushes the retry (#12 no, #14 no, #16: a retry not yet pushed)", 30*time.Second, func() (string, error) {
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
	s.Verify("the collector fails on B again: it reports FAILED for B after the retry's push", 90*time.Second, func() (string, error) {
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
		if n != 2 {
			return fmt.Sprintf("%d failures for B in its error history", n), fmt.Errorf("want 2 failures for B: the first push's and the retry's")
		}
		return fmt.Sprintf("reported at %s (UTC); the error history holds both failures for B (the first push's and the retry's)",
			failure.ReportedAt.UTC().Format("15:04:05.000")), nil
	})

	s.Verify("the rollback occurred again on that poll (#3-#6): v3 is rolled_back, A (v1) is the target again, and no row was added", 10*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if err := wantHistory(h, r.names, "A served_success", "B rolled_back", "B rolled_back"); err != nil {
			return seen, err
		}
		gap := h[2].ChangedAt.Sub(failure.ReportedAt)
		if gap < -time.Second || gap > time.Second {
			return seen, fmt.Errorf("v3 changed %s from the failure's report: not the same poll", gap)
		}
		return seen + fmt.Sprintf("\nv3 changed %s after the failure was recorded: the same poll", gap), nil
	})

	s.Verify("the collector runs A again: it reports APPLIED for A, A's health check answers, and sync reads rolledBack", 90*time.Second, func() (string, error) {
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
		if c.Sync != "rolledBack" {
			return seen, fmt.Errorf("sync is %s, want rolledBack", c.Sync)
		}
		return seen, nil
	})
	s.Note(fmt.Sprintf("the retry was asked at %s (UTC)", retried.UTC().Format("15:04:05.000")))

	rollForwardToC(ctx, t, s, r, telfloForward)
	r.lookAround(s)
}
