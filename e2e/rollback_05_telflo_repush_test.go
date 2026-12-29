//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// failsAgainAfter waits for a FAILED for B recorded after pushed, and checks
// B's error history then holds want failures.
func failsAgainAfter(ctx context.Context, r *rolledBack, pushed time.Time, want int) (CollectorError, string, error) {
	errs, err := api.Errors(ctx, r.org, r.fleet.ID, r.id)
	if err != nil {
		return CollectorError{}, "", err
	}
	var failure CollectorError
	n, found := 0, false
	for _, e := range errs { // newest first
		if e.ConfigSHA256 != nil && *e.ConfigSHA256 == r.b {
			n++
			if !found && e.ReportedAt.After(pushed) {
				failure, found = e, true
			}
		}
	}
	if !found {
		return failure, fmt.Sprintf("%d failures for B so far, none after the second push", n), fmt.Errorf("no new FAILED for B yet")
	}
	seen := fmt.Sprintf("reported at %s (UTC); %d failures for B in its error history",
		failure.ReportedAt.UTC().Format("15:04:05.000"), n)
	if n != want {
		return failure, seen, fmt.Errorf("want %d failures for B", want)
	}
	return failure, seen, nil
}

// A second push of the failing configuration soon after the rollback, in a
// telflo_rollback fleet: the database sets B's row back to offered and
// unpushed, the next poll pushes B again (telflo-rollback-workflow.drawio
// #3 no, #10 yes, #12 no, #14 no, #16), and the collector fails and is rolled
// back to A again (#3-#6). Test 08 is the same in a supervisor_rollback fleet.
func Test07_TelfloRollback_SecondPushOfFailingConfigRollsBackAgain(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector rolled back to A (as in test 01) is pushed the failing B a second time, about\n"+
			"10 s after the rollback: it fails again and is rolled back to A again, with no crash loop.\n"+
			"The server never does this itself; the database forces it, as stale state could.",
		"test 01's", "then #3 no", "#10 yes", "#12 no", "#14 no", "#16 pushed again", "#3 yes", "#4 yes",
		"#5 failed, offered", "#6 target pushed")
	r := failAndRollBack(ctx, t, s, "repush")

	s.SetupDB("setting v2 (B) back to offered with no pushed_at, the state of a row not yet pushed, so the next poll's #16 pushes B a second time", func() (string, error) {
		if err := db.ReofferUnpushed(ctx, r.id, 2); err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		return FormatHistory(h, r.names), err
	})

	var pushed time.Time
	s.Verify("the next poll pushes B again (#3 no, #10 yes, #12 no, #14 no, #16)", 30*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if len(h) != 2 || h[1].PushedAt == nil {
			return seen, fmt.Errorf("v2 isn't pushed again yet")
		}
		pushed = *h[1].PushedAt
		return seen, nil
	})

	var failure CollectorError
	s.Verify("the collector fails on B again after the second push", 90*time.Second, func() (string, error) {
		var seen string
		var err error
		failure, seen, err = failsAgainAfter(ctx, r, pushed, 2)
		return seen, err
	})

	s.Verify("the rollback occurred again on that poll (#3-#6): v2 is rolled_back again, and no row was added", 10*time.Second, func() (string, error) {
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
			return seen, fmt.Errorf("v2 changed %s from the failure's report: not the same poll", gap)
		}
		return seen + fmt.Sprintf("\nv2 changed %s after the failure was recorded: the same poll", gap), nil
	})

	s.Verify("the collector runs A again, not crash-looping on B: it reports APPLIED for A, A's health check answers, sync reads rolledBack", 90*time.Second, func() (string, error) {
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
	r.lookAround(s)
}
