//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// firstPoll is the first poll since since with the outcome, if any.
func firstPoll(since time.Time, outcome string) (Poll, bool, string, error) {
	polls, err := spans.Polls(since)
	if err != nil {
		return Poll{}, false, "", err
	}
	for _, p := range polls {
		if p.Outcome == outcome {
			return p, true, FormatPolls(polls), nil
		}
	}
	return Poll{}, false, FormatPolls(polls), nil
}

// storedStatus is the collector's stored status as the API shows it.
func storedStatus(ctx context.Context, r *rolledBack) (CollectorView, string, error) {
	c, err := onlyCollector(ctx, r.org, r.fleet.ID)
	if err != nil {
		return c, "", err
	}
	return c, describe(c, r.names), nil
}

// telflo-rollback-workflow.drawio #6 in a no_rollback fleet, then #13 for a
// failed row: B fails, its row is marked failed and nothing is pushed; 3
// minutes after B's push (real time) the poll pushes it again asking for the
// full state, then not again for 3 minutes; C recovers the collector.
func Test15_NoRollback_FailedConfigIsRepushedEveryThreeMinutes(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector in a no_rollback fleet that fails on B is not rolled back: B's row is marked\n"+
			"failed and nothing is pushed. 3 minutes after B's push (waited in real time) a poll pushes\n"+
			"B again, asking for the full state, and not again for 3 more minutes; a new valid\n"+
			"configuration C then recovers the collector.",
		"telflo #3 yes", "#4 yes", "#5 failed, offered", "#6 no_rollback: marked failed", "#12 yes (failed)",
		"#13 within 3 minutes: nothing", "#13 after 3 minutes: pushed again with full state", "sync failed",
		"then #3 yes, #5 no, #7 no, #9-#11", "#7, #8")
	r := onA(ctx, t, s, "no_rollback", "no-rollback")
	broken := readConfig(t, "broken-unknown-exporter.yaml")
	s.Note(fmt.Sprintf("B = testdata/configs/broken-unknown-exporter.yaml (%s…)", r.b[:12]))

	s.Action("sending a bad configuration: publishing B as version 2 and assigning it", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-stale", 2, broken)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})

	var failure CollectorError
	var pushedB time.Time
	s.Verify("the collector reports FAILED for B, and that poll marks v2 failed and pushes nothing (#3-#5, #6: no_rollback)", 90*time.Second, func() (string, error) {
		errs, err := api.Errors(ctx, r.org, r.fleet.ID, r.id)
		if err != nil {
			return "", err
		}
		found := false
		for _, e := range errs {
			if e.ConfigSHA256 != nil && *e.ConfigSHA256 == r.b {
				failure, found = e, true
			}
		}
		if !found {
			return "", fmt.Errorf("no FAILED for B yet")
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		_, marked, polls, err := firstPoll(failure.ReportedAt.Add(-time.Second), "config_marked_failed")
		if err != nil {
			return "", err
		}
		seen := fmt.Sprintf("FAILED reported at %s (UTC)\n%s\n%s", failure.ReportedAt.UTC().Format("15:04:05.000"),
			FormatHistory(h, r.names), polls)
		if err := wantHistory(h, r.names, "A served_success", "B failed"); err != nil {
			return seen, err
		}
		if !marked {
			return seen, fmt.Errorf("no config_marked_failed poll")
		}
		pushedB = *h[1].PushedAt
		return seen, nil
	})

	s.Wait("letting the collector crash on B", heartbeat)
	s.Verify("nobody rolls it back: nothing pushed since the failure, the collector is left down, and sync reads failed", 0, func() (string, error) {
		seen, err := noPushSince(failure.ReportedAt.Add(time.Millisecond))()
		if err != nil {
			return seen, err
		}
		down, err := collectorDown(r)
		seen += "\n" + down
		if err != nil {
			return seen, err
		}
		c, desc, err := storedStatus(ctx, r)
		seen += "\n" + desc
		if err != nil {
			return seen, err
		}
		if c.Sync != "failed" {
			return seen, fmt.Errorf("sync is %s, want failed", c.Sync)
		}
		return seen, nil
	})

	var repush Poll
	s.Verify("3 minutes after B's push (real time), a poll pushes B again, asking for the full state (#12 yes, #13: failed)", 4*time.Minute, func() (string, error) {
		p, ok, polls, err := firstPoll(failure.ReportedAt.Add(time.Millisecond), "config_repushed")
		if err != nil {
			return "", err
		}
		if !ok {
			return fmt.Sprintf("%.0fs since B's push", time.Since(pushedB).Seconds()), fmt.Errorf("no config_repushed poll yet")
		}
		repush = p
		asked, err := db.FullStateRequestedAt(ctx, r.id)
		if err != nil {
			return polls, err
		}
		seen := polls + fmt.Sprintf("\nre-pushed %.1fs after B's push", p.At.Sub(pushedB).Seconds())
		if p.At.Sub(pushedB) < 3*time.Minute {
			return seen, fmt.Errorf("re-pushed before 3 minutes")
		}
		if asked == nil || asked.Before(p.At.Add(-time.Second)) {
			return seen, fmt.Errorf("no full-state ask with the re-push")
		}
		return seen + "\nfull state asked at " + asked.UTC().Format("15:04:05.000"), nil
	})

	s.Wait("letting the collector answer the re-push", heartbeat)
	s.Verify("still failing on B after the re-push: v2 stays failed, the collector reports FAILED for B, and sync reads failed", 30*time.Second, func() (string, error) {
		c, seen, err := storedStatus(ctx, r)
		if err != nil {
			return seen, err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return seen, err
		}
		seen += "\n" + FormatHistory(h, r.names)
		if c.Effective == nil || c.Effective.Status != "failed" || c.Effective.SHA256 != r.b {
			return seen, fmt.Errorf("the collector doesn't report FAILED for B")
		}
		if c.Sync != "failed" {
			return seen, fmt.Errorf("sync is %s, want failed", c.Sync)
		}
		return seen, wantHistory(h, r.names, "A served_success", "B failed")
	})

	s.Wait("watching two more polls", 2*heartbeat+5*time.Second)
	s.Verify("not again within 3 minutes (#13: at most every 3 minutes): no push since the re-push", 0, noPushSince(repush.At.Add(time.Millisecond)))

	rollForwardToC(ctx, t, s, r, forward{pubNumber: 3, applyWithin: 90 * time.Second,
		offerSteps: "#3 yes, #4 yes, #5 no (failed, not offered), #7 no, #9-#11", applySteps: "#7, #8"})
	r.lookAround(s)
}

// supervisor-rollback-workflow.drawio #14 and #15: an offered row already
// pushed and not answered is never pushed again; the poll asks for the full
// state, with no configuration, at most every 3 minutes. Built on test 14's
// state (a bad first config: the row stays offered), with the collector's
// reports on B made lost in the database.
func Test16_SupervisorRollback_UnansweredPushGetsFullStateAskEveryThreeMinutes(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose push went unanswered (its reports on B lost, its row still offered) is\n"+
			"never pushed B again: the poll asks for its full state, with no configuration, at most\n"+
			"every 3 minutes (the second ask waited for in real time).",
		"test 14's start", "then #3 no", "#7", "#8 yes", "#10 no", "#12 no", "#14 yes", "#15 full-state ask, no config",
		"#15 throttled for 3 minutes")
	r, _ := badFirst(ctx, t, s, "supervisor_rollback", "supervisor-unanswered")
	r.names[staleHash] = "X"

	var pushedB time.Time
	s.Verify("v1 B stays offered (#4 FAILED goes on)", 10*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		pushedB = *h[0].PushedAt
		return FormatHistory(h, r.names), wantHistory(h, r.names, "B offered")
	})

	unanswered := func() (string, error) {
		return "", db.SetStoredStatus(ctx, r.id, staleHash, "applied", pushedB.Add(-time.Second))
	}
	edited := time.Now()
	s.SetupDB("making B's push unanswered: the stored status becomes APPLIED for X, recorded before B's push, as if everything the collector sent about B had been lost; and forgetting the last full-state ask, so one is due now", func() (string, error) {
		if _, err := unanswered(); err != nil {
			return "", err
		}
		return "", db.ClearFullStateRequest(ctx, r.id)
	})

	var firstAsk time.Time
	s.Verify("the next poll asks for the full state, with no configuration (#3 no, #8 yes, #10 no, #12 no, #14 yes, #15)", 30*time.Second, func() (string, error) {
		asked, err := db.FullStateRequestedAt(ctx, r.id)
		if err != nil {
			return "", err
		}
		if asked == nil || asked.Before(edited) {
			return "no full-state ask yet", fmt.Errorf("no full-state ask since the edit")
		}
		firstAsk = *asked
		seen, err := noPushSince(edited)()
		return seen + "\nfull state asked at " + asked.UTC().Format("15:04:05.000"), err
	})

	s.Verify("the collector answers: its stored status is FAILED for B again", 30*time.Second, func() (string, error) {
		c, seen, err := storedStatus(ctx, r)
		if err != nil {
			return seen, err
		}
		if c.Effective == nil || c.Effective.Status != "failed" || c.Effective.SHA256 != r.b {
			return seen, fmt.Errorf("its stored status is still X")
		}
		return seen, nil
	})

	reEdited := time.Now()
	s.SetupDB("making B's push unanswered again (APPLIED for X before B's push), keeping the last ask's time", func() (string, error) {
		return unanswered()
	})

	s.Verify("no ask for 3 minutes after the first (real time): the next full-state ask comes at least 3 minutes after it, and nothing is pushed meanwhile (#15: at most every 3 minutes, never a config)", 4*time.Minute, func() (string, error) {
		asked, err := db.FullStateRequestedAt(ctx, r.id)
		if err != nil {
			return "", err
		}
		if asked == nil || !asked.After(firstAsk) {
			return fmt.Sprintf("still only the first ask, %.0fs ago", time.Since(firstAsk).Seconds()), fmt.Errorf("no second ask yet")
		}
		seen, err := noPushSince(reEdited)()
		seen += fmt.Sprintf("\nsecond ask at %s, %.1fs after the first", asked.UTC().Format("15:04:05.000"), asked.Sub(firstAsk).Seconds())
		if err != nil {
			return seen, err
		}
		if asked.Sub(firstAsk) < 3*time.Minute {
			return seen, fmt.Errorf("asked again before 3 minutes")
		}
		return seen, nil
	})

	s.Verify("the collector answers again: FAILED for B; v1 B is still offered, pushed once", 30*time.Second, func() (string, error) {
		c, seen, err := storedStatus(ctx, r)
		if err != nil {
			return seen, err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return seen, err
		}
		seen += "\n" + FormatHistory(h, r.names)
		if c.Effective == nil || c.Effective.Status != "failed" || c.Effective.SHA256 != r.b {
			return seen, fmt.Errorf("its stored status is still X")
		}
		if !h[0].PushedAt.Equal(pushedB) {
			return seen, fmt.Errorf("v1 was pushed again")
		}
		return seen, wantHistory(h, r.names, "B offered")
	})
	r.lookAround(s)
}
