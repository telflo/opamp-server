//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// heartbeat is the agent endpoint's heartbeat in the suite
// (e2e/compose.e2e.yaml): a collector polls at least this often.
const heartbeat = 10 * time.Second

// staleHash is a hash no configuration has: a stored status for it stands
// in for a status report the server never received.
var staleHash = SHA256([]byte("e2e: a hash no configuration has"))

// onA starts a collector in a fleet of mode (telflo_rollback or
// supervisor_rollback) and waits until it runs A: history v1 is A,
// served_success.
func onA(ctx context.Context, t *testing.T, s *Scenario, mode, container string) *rolledBack {
	t.Helper()
	good, broken := readConfig(t, "good.yaml"), readConfig(t, "broken-unknown-exporter.yaml")
	r := &rolledBack{a: SHA256(good), b: SHA256(broken), configuration: uuid.NewString()}
	r.names = map[string]string{r.a: "A", r.b: "B", staleHash: "X"}
	supervisorFile, applied := "", "the collector enrolls and applies A: history v1 is A, served_success"
	if mode == "supervisor_rollback" {
		supervisorFile = "supervisor-rollback.yaml"
		applied = "the collector enrolls and applies A, reported after its apply timeout: history v1 is A, served_success"
	}
	s.Note(fmt.Sprintf("A = testdata/configs/good.yaml (%s…), health check on %d\nX = a hash no configuration has (%s…)", r.a[:12], portA, staleHash[:12]))

	s.Setup("an organization and a fleet with configRollback "+mode, func() (string, error) {
		var err error
		if r.org, err = api.CreateOrganization(ctx, "e2e "+t.Name()); err != nil {
			return "", err
		}
		r.fleet, err = api.CreateFleet(ctx, r.org, "stale", mode)
		return fmt.Sprintf("organization %s\nfleet %s, Default group %s", r.org, r.fleet.ID, r.fleet.DefaultGroupID), err
	})
	s.Setup("publishing A as version 1 and assigning it to the Default group", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-stale", 1, good)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})
	s.Action("starting a real collector in the Default group", func() (string, error) {
		var err error
		r.col, err = startCollector(ctx, t, container, r.fleet.DefaultBearer, r.fleet.DefaultGroupID, supervisorFile)
		if err != nil {
			return "", err
		}
		return "container " + r.col.Name, nil
	})
	s.Verify(applied, 2*time.Minute, func() (string, error) {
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
	return r
}

// reportsAgain waits for the collector's stored status to be APPLIED for
// hash again, and returns when that was recorded.
func reportsAgain(ctx context.Context, r *rolledBack, hash string, at *time.Time) func() (string, error) {
	return func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		seen := describe(c, r.names)
		if c.Effective == nil || c.Effective.Status != "applied" || c.Effective.SHA256 != hash {
			return seen, fmt.Errorf("its stored status is still stale")
		}
		*at, err = time.Parse(time.RFC3339Nano, c.Effective.At)
		return seen, err
	}
}

// noPushSince checks no poll pushed a configuration since since.
func noPushSince(since time.Time) func() (string, error) {
	return func() (string, error) {
		polls, err := spans.Polls(since)
		if err != nil {
			return "", err
		}
		pushes, _ := spans.Pushes(since)
		seen := FormatPolls(polls)
		if len(pushes) > 0 {
			return seen, fmt.Errorf("%d pushes since %s", len(pushes), since.UTC().Format("15:04:05.000"))
		}
		return seen, nil
	}
}

// staleLatest is tests 09 and 10: a collector running A whose stored status
// goes stale (APPLIED for X) is pushed A again with a full-state ask, answers
// it, and is pushed nothing more.
func staleLatest(t *testing.T, mode, container, steps string) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector running A whose stored status goes stale (as if its last status report had been\n"+
			"lost: its supervisor sends a status only when one changes) is pushed A again with a\n"+
			"full-state ask; it answers, its record is corrected, and nothing more is pushed.",
		steps, "then #14 yes", "#15 nothing pushed")
	r := onA(ctx, t, s, mode, container)

	edited := time.Now()
	s.SetupDB("making the collector's stored status stale: APPLIED for X, a hash no configuration has (it still runs A)", func() (string, error) {
		return "", db.SetStoredStatus(ctx, r.id, staleHash, "applied", time.Now())
	})

	s.Verify("the next poll pushes A again, asking for the full state ("+steps+")", 30*time.Second, func() (string, error) {
		polls, err := spans.Polls(edited)
		if err != nil {
			return "", err
		}
		at, err := db.FullStateRequestedAt(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatPolls(polls)
		repushed := false
		for _, p := range polls {
			repushed = repushed || p.Outcome == "config_repushed"
		}
		if !repushed {
			return seen, fmt.Errorf("no config_repushed poll yet")
		}
		if at == nil || at.Before(edited) {
			return seen, fmt.Errorf("no full-state ask since the edit")
		}
		return seen + "\nfull state asked at " + at.UTC().Format("15:04:05.000"), nil
	})

	var recovered time.Time
	s.Verify("the collector answers the full-state ask: its stored status is APPLIED for A again", 30*time.Second, reportsAgain(ctx, r, r.a, &recovered))
	s.Wait("watching two more polls", 2*heartbeat+5*time.Second)
	s.Verify("nothing more is pushed once it answered (#14 yes, #15)", 0, noPushSince(recovered.Add(time.Millisecond)))
	s.Verify("the collector's sync reads inSync, and its history is still v1 A served_success", 0, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := describe(c, r.names) + "\n" + FormatHistory(h, r.names)
		if c.Sync != "inSync" {
			return seen, fmt.Errorf("sync is %s, want inSync", c.Sync)
		}
		return seen, wantHistory(h, r.names, "A served_success")
	})
	r.lookAround(s)
}

// telflo-rollback-workflow.drawio #16 on a stale record: the latest row is
// served_success, the stored hash is another.
func Test09_TelfloRollback_StaleRecordIsRepushedWithFullState(t *testing.T) {
	staleLatest(t, "telflo_rollback", "stale", "#3 no, #9, #10 yes, #12 no, #14 no, #16 re-pushed with full state")
}

// supervisor-rollback-workflow.drawio #16 on a stale record: "a
// served_success row the collector no longer runs".
func Test10_SupervisorRollback_StaleRecordIsRepushedWithFullState(t *testing.T) {
	staleLatest(t, "supervisor_rollback", "supervisor-stale", "#3 no, #7, #8 yes, #10 no, #12 no, #14 no, #16 pushed with full state")
}

// telflo-rollback-workflow.drawio #13 on a stale record: after a rollback,
// the stored status still says FAILED for B though the collector runs A. #13
// pushes the target again on every poll without a full-state ask, which a
// collector already running A never answers (spike E4); the poll's general
// full-state ask for a status failed past StuckThreshold (3 minutes)
// corrects the record. Accepted as eventually correct (2026-12-27): this test
// waits the 3 minutes in real time.
func Test11_TelfloRollback_StaleRecordAfterRollback(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector rolled back to A (as in test 01) whose stored status goes stale, still FAILED\n"+
			"for B though it runs A (as if its reports on A had been lost), is pushed A again on each\n"+
			"poll, unanswered, until the poll's full-state ask for a status failed past 3 minutes\n"+
			"corrects its record: eventually correct, waited for in real time.",
		"test 01's", "then #3 no", "#9", "#10 yes", "#12 yes", "#13 target pushed again",
		"the stuck-failed full-state ask", "then #13 reports the target: nothing")
	r := failAndRollBack(ctx, t, s, "stale-rolled-back")

	edited := time.Now()
	s.SetupDB("making the collector's stored status stale: FAILED for B (it runs A)", func() (string, error) {
		return "", db.SetStoredStatus(ctx, r.id, r.b, "failed", time.Now())
	})
	s.Verify("the next poll pushes the rollback target A again (#12 yes, #13: not reporting the target)", 30*time.Second, func() (string, error) {
		polls, err := spans.Polls(edited)
		if err != nil {
			return "", err
		}
		seen := FormatPolls(polls)
		for _, p := range polls {
			if p.Outcome == "rollback_target_pushed" {
				return seen, nil
			}
		}
		return seen, fmt.Errorf("no rollback_target_pushed poll yet")
	})

	var recovered time.Time
	s.Verify("eventually correct: within 3 minutes of the stale FAILED (real time), the poll asks for the full state and the collector's stored status is APPLIED for A again", 4*time.Minute, func() (string, error) {
		seen, err := reportsAgain(ctx, r, r.a, &recovered)()
		if err != nil {
			pushes, _ := spans.Pushes(edited)
			return seen + fmt.Sprintf("\n%d pushes of A since the record went stale", len(pushes)), err
		}
		pushes, err := spans.Pushes(edited)
		if err != nil {
			return seen, err
		}
		asked, err := db.FullStateRequestedAt(ctx, r.id)
		if err != nil {
			return seen, err
		}
		if asked != nil {
			seen += "\nfull state asked at " + asked.UTC().Format("15:04:05.000")
		}
		return seen + fmt.Sprintf("\ncorrected %.0fs after the record went stale, after %d unanswered pushes of A (rollback_target_pushed)",
			recovered.Sub(edited).Seconds(), len(pushes)), nil
	})
	s.Wait("watching two more polls", 2*heartbeat+5*time.Second)
	s.Verify("nothing more is pushed once it reports A (#13: it reports the target)", 0, noPushSince(recovered.Add(time.Millisecond)))
	r.lookAround(s)
}

// supervisor-rollback-workflow.drawio #11 on a stale record: after the
// supervisor's rollback nothing is pushed, ever; the record is corrected by
// the poll's general full-state ask for a status failed past the stuck
// threshold.
func Test12_SupervisorRollback_StaleRecordAfterRollback(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose supervisor rolled back to A (as in test 03) and whose stored status goes\n"+
			"stale, still FAILED for B though it runs A, is pushed nothing (#11); the poll's own\n"+
			"full-state ask for a status failed past 3 minutes corrects its record.",
		"test 03's", "then #3 no", "#7", "#8 yes", "#10 yes", "#11 nothing pushed", "the stuck-failed full-state ask")
	r := supervisorFailAndRollBack(ctx, t, s, "supervisor-stale-rolled-back")

	edited := time.Now()
	s.SetupDB("making the collector's stored status stale: FAILED for B (it runs A)", func() (string, error) {
		return "", db.SetStoredStatus(ctx, r.id, r.b, "failed", time.Now())
	})
	s.Wait("watching two polls", 2*heartbeat+5*time.Second)
	s.Verify("the server pushes nothing (#10 yes, #11: rolled back, nothing to push, ever)", 0, noPushSince(edited))

	backdated := time.Now()
	s.SetupDB("backdating that stored FAILED by 3 minutes (the stuck threshold) and forgetting the last full-state ask, so the poll's full-state ask for a status failed that long is due on the next poll instead of in 3 minutes", func() (string, error) {
		if err := db.SetStoredStatus(ctx, r.id, r.b, "failed", time.Now().Add(-3*time.Minute-time.Second)); err != nil {
			return "", err
		}
		return "", db.ClearFullStateRequest(ctx, r.id)
	})
	s.Verify("the next poll asks for the full state", 30*time.Second, func() (string, error) {
		at, err := db.FullStateRequestedAt(ctx, r.id)
		if err != nil {
			return "", err
		}
		if at == nil || at.Before(backdated) {
			return "no full-state ask yet", fmt.Errorf("no full-state ask since the backdating")
		}
		return "full state asked at " + at.UTC().Format("15:04:05.000"), nil
	})
	var recovered time.Time
	s.Verify("the collector answers: its stored status is APPLIED for A again", 30*time.Second, reportsAgain(ctx, r, r.a, &recovered))
	s.Verify("still nothing pushed since the record went stale; sync reads rolledBack", 0, func() (string, error) {
		seen, err := noPushSince(edited)()
		if err != nil {
			return seen, err
		}
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return seen, err
		}
		seen += "\n" + describe(c, r.names)
		if c.Sync != "rolledBack" {
			return seen, fmt.Errorf("sync is %s, want rolledBack", c.Sync)
		}
		return seen, nil
	})
	r.lookAround(s)
}
