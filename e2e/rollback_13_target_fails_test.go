//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// onStorageA starts a collector in a fleet of mode on A =
// good-storage.yaml, which needs its storage folder, and waits until it runs
// A (history v1 A served_success).
func onStorageA(ctx context.Context, t *testing.T, s *Scenario, mode, container string) *rolledBack {
	t.Helper()
	good, broken := readConfig(t, "good-storage.yaml"), readConfig(t, "broken-unknown-exporter.yaml")
	r := &rolledBack{a: SHA256(good), b: SHA256(broken), configuration: uuid.NewString()}
	r.names = map[string]string{r.a: "A", r.b: "B"}
	supervisorFile, within := "", 2*time.Minute
	if mode == "supervisor_rollback" {
		supervisorFile, within = "supervisor-rollback.yaml", supervisorApplyTimeout+2*time.Minute
	}
	s.Note(fmt.Sprintf("A = testdata/configs/good-storage.yaml (%s…): needs its storage folder, health check on %d\n"+
		"B = testdata/configs/broken-unknown-exporter.yaml (%s…)", r.a[:12], portA, r.b[:12]))
	s.Setup("an organization and a fleet with configRollback "+mode, func() (string, error) {
		var err error
		if r.org, err = api.CreateOrganization(ctx, "e2e "+t.Name()); err != nil {
			return "", err
		}
		r.fleet, err = api.CreateFleet(ctx, r.org, "target-fails", mode)
		return fmt.Sprintf("organization %s\nfleet %s, Default group %s", r.org, r.fleet.ID, r.fleet.DefaultGroupID), err
	})
	s.Setup("publishing A as version 1 and assigning it to the Default group", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-target-fails", 1, good)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})
	s.Action("starting a real collector in the Default group, its storage folder in place", func() (string, error) {
		var err error
		r.col, err = startCollector(ctx, t, container, r.fleet.DefaultBearer, r.fleet.DefaultGroupID, supervisorFile)
		if err != nil {
			return "", err
		}
		return "container " + r.col.Name + "; storage folder " + r.col.StorageA(), nil
	})
	s.Verify("the collector applies A: history v1 is A, served_success, and A's health check answers", within, func() (string, error) {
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
		if ok, health := r.col.Healthy(portA); !ok {
			return seen + "\n" + health, fmt.Errorf("A's health check doesn't answer")
		}
		return seen, wantHistory(h, r.names, "A served_success")
	})
	return r
}

// breakAThenSendB takes A's storage folder away (A can no longer start, as
// with a port held by something else) and sends B.
func breakAThenSendB(ctx context.Context, t *testing.T, s *Scenario, r *rolledBack) time.Time {
	t.Helper()
	s.Action("taking A's storage folder away, as a port held by something else would: A can't start again (it keeps running for now)", func() (string, error) {
		return r.col.StorageA() + " removed", os.RemoveAll(r.col.StorageA())
	})
	broken := readConfig(t, "broken-unknown-exporter.yaml")
	sent := time.Now()
	s.Action("sending a bad configuration: publishing B as version 2 and assigning it", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-target-fails", 2, broken)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})
	return sent
}

// failuresFor lists the collector's reported failures for hash since since,
// newest first.
func failuresFor(ctx context.Context, r *rolledBack, hash string, since time.Time) ([]CollectorError, error) {
	errs, err := api.Errors(ctx, r.org, r.fleet.ID, r.id)
	var out []CollectorError
	for _, e := range errs {
		if e.ConfigSHA256 != nil && *e.ConfigSHA256 == hash && !e.ReportedAt.Before(since) {
			out = append(out, e)
		}
	}
	return out, err
}

// giveABack restores A's storage folder, then reports two things it doesn't
// check: whether the collector recovers (A's health check answers), and
// whether the server's record follows, after the next full-state ask (at
// most every 3 minutes, waited for in real time) and its answer.
func giveABack(ctx context.Context, s *Scenario, r *rolledBack) {
	restored := time.Now()
	s.Action("giving A's storage folder back, as the port would free: A can start again", func() (string, error) {
		if err := os.MkdirAll(r.col.StorageA(), 0o777); err != nil {
			return "", err
		}
		return r.col.StorageA() + " back", os.Chmod(r.col.StorageA(), 0o777)
	})

	runsA := false
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline) && !runsA; time.Sleep(2 * time.Second) {
		runsA, _ = r.col.Healthy(portA)
	}
	c, _, _ := storedStatus(ctx, r)
	collectorSide := "the collector did NOT start A again within a minute"
	if runsA {
		collectorSide = "the collector runs A again: A's health check answers"
	}
	s.Note("observed (not checked): " + collectorSide + "\nthe server's record then: " + describe(c, r.names))

	s.Note("waiting (real time) for the server's next full-state ask, at most every 3 minutes, and the collector's answer")
	var asked *time.Time
	for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if at, err := db.FullStateRequestedAt(ctx, r.id); err == nil && at != nil && at.After(restored) {
			asked = at
			break
		}
	}
	if asked == nil {
		s.Note("observed (not checked): no full-state ask within 4 minutes of the folder's return")
		return
	}
	time.Sleep(heartbeat + 5*time.Second)
	c, _, _ = storedStatus(ctx, r)
	h, _ := db.History(ctx, r.id)
	record := "the record is still wrong: it reads " + c.Sync
	if c.Effective != nil && c.Effective.Status == "applied" && c.Effective.SHA256 == r.a {
		record = "the record is corrected: APPLIED for A, sync " + c.Sync
	}
	s.Note(fmt.Sprintf("observed (not checked): full state asked at %s, %.0fs after the folder came back; %s\n%s\n%s",
		asked.UTC().Format("15:04:05.000"), asked.Sub(restored).Seconds(), record, describe(c, r.names), FormatHistory(h, r.names)))
}

// telflo-rollback-workflow.drawio's rollback when the rollback target fails
// too: #6 pushes A, which fails (A's storage folder is gone); decision 13
// reads the collector failed; #13 pushes nothing more, since it reports the
// target's hash. Then A's folder comes back: whether the collector recovers
// on its own is observed; C recovers it in any case.
func Test21_TelfloRollback_RollbackTargetFailsToo(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector in a telflo_rollback fleet fails on B and is sent A, its last good\n"+
			"configuration, but A fails too (something it needs is gone, as a port held by another\n"+
			"process): B's row is rolled_back, the collector reads failed, and nothing more is\n"+
			"pushed. Whether it recovers when A's need comes back is observed; a new valid\n"+
			"configuration C recovers it.",
		"telflo #3-#6 target pushed", "then the target fails: sync failed (decision 13)", "#12 yes, #13 reports the target: nothing",
		"then #3 no, #9-#11 (C)", "#7, #8")
	r := onStorageA(ctx, t, s, "telflo_rollback", "target-fails")
	sent := breakAThenSendB(ctx, t, s, r)

	s.Verify("the collector fails on B, and that poll rolls it back: v2 B rolled_back, A pushed (#3-#6)", 90*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		_, pushed, polls, err := firstPoll(sent, "config_rolled_back")
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names) + "\n" + polls
		if !pushed {
			return seen, fmt.Errorf("no config_rolled_back poll yet")
		}
		return seen, wantHistory(h, r.names, "A served_success", "B rolled_back")
	})

	var failedA CollectorError
	s.Verify("A fails too: the collector reports FAILED for A, and reads failed (decision 13: the rollback target failed)", 60*time.Second, func() (string, error) {
		fa, err := failuresFor(ctx, r, r.a, sent)
		if err != nil {
			return "", err
		}
		c, desc, err := storedStatus(ctx, r)
		if err != nil {
			return desc, err
		}
		if len(fa) == 0 {
			return desc, fmt.Errorf("no FAILED for A yet")
		}
		failedA = fa[0]
		seen := desc + fmt.Sprintf("\nFAILED for A at %s: %s", failedA.ReportedAt.UTC().Format("15:04:05.000"), failedA.Message)
		if c.Sync != "failed" {
			return seen, fmt.Errorf("sync is %s, want failed", c.Sync)
		}
		return seen, nil
	})

	s.Wait("watching two more polls", 2*heartbeat+5*time.Second)
	s.Verify("nothing more is pushed (#13: it reports the target's hash), B's row stays rolled_back, the collector is down", 0, func() (string, error) {
		seen, err := noPushSince(failedA.ReportedAt.Add(time.Millisecond))()
		if err != nil {
			return seen, err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return seen, err
		}
		seen += "\n" + FormatHistory(h, r.names)
		if err := wantHistory(h, r.names, "A served_success", "B rolled_back"); err != nil {
			return seen, err
		}
		down, err := collectorDown(r)
		return seen + "\n" + down, err
	})

	giveABack(ctx, s, r)
	rollForwardToC(ctx, t, s, r, forward{pubNumber: 3, applyWithin: 90 * time.Second,
		offerSteps: "#3 no, #9-#11", applySteps: "#7, #8"})
	r.lookAround(s)
}

// supervisor-rollback-workflow.drawio when the supervisor's restore of A
// fails too (A's storage folder is gone). The server pushes nothing, ever, and
// the collector reads failed; what the supervisor reports (only FAILED for B,
// FAILED for A, or APPLIED for A then a failure) decides whether B's row stays
// offered (retry refused, 409) or becomes rolled_back: the test reports which.
// Then A's folder comes back: whether it recovers on its own is observed; C
// recovers it in any case.
func Test22_SupervisorRollback_RestoredConfigFailsToo(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose supervisor rolls back itself fails on B and restores A, but A fails too\n"+
			"(something it needs is gone, as a port held by another process): the server pushes\n"+
			"nothing and the collector reads failed. What the supervisor reports, and so where B's\n"+
			"row ends, is observed; whether it recovers when A's need comes back is observed; a new\n"+
			"valid configuration C recovers it.",
		"supervisor #3, #4 FAILED goes on", "then the restore fails", "nothing pushed", "sync failed",
		"then #9 (C), #3-#5")
	r := onStorageA(ctx, t, s, "supervisor_rollback", "supervisor-target-fails")
	sent := breakAThenSendB(ctx, t, s, r)

	s.Verify("the collector reports FAILED for B", 90*time.Second, func() (string, error) {
		fb, err := failuresFor(ctx, r, r.b, sent)
		if err != nil {
			return "", err
		}
		if len(fb) == 0 {
			return "", fmt.Errorf("no FAILED for B yet")
		}
		return fmt.Sprintf("at %s: %s", fb[0].ReportedAt.UTC().Format("15:04:05.000"), fb[0].Message), nil
	})

	s.Wait("watching past the supervisor's 30 s apply timeout: its restore of A fails", supervisorApplyTimeout+15*time.Second)
	var latest string
	s.Verify("the server pushed nothing since B, B's row isn't served_success, the collector reads failed and is down", 0, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		c, desc, err := storedStatus(ctx, r)
		if err != nil {
			return desc, err
		}
		polls, _ := spans.Polls(sent)
		seen := desc + "\n" + FormatHistory(h, r.names) + "\n" + FormatPolls(polls)
		if len(h) != 2 || h[1].Status == "served_success" || h[1].PushedAt == nil {
			return seen, fmt.Errorf("history isn't [A, B pushed, not served_success]")
		}
		pushes, _ := spans.Pushes(h[1].PushedAt.Add(time.Second))
		if len(pushes) > 0 {
			return seen, fmt.Errorf("%d pushes after B's", len(pushes))
		}
		latest = h[1].Status
		if c.Sync != "failed" {
			return seen, fmt.Errorf("sync is %s, want failed", c.Sync)
		}
		down, err := collectorDown(r)
		return seen + "\n" + down, err
	})

	fa, _ := failuresFor(ctx, r, r.a, sent)
	c, _, _ := storedStatus(ctx, r)
	reported := "only FAILED for B (case 1)"
	switch {
	case latest == "rolled_back":
		reported = "APPLIED for A, then a failure (case 3)"
	case len(fa) > 0 || (c.Effective != nil && c.Effective.SHA256 == r.a):
		reported = "FAILED for A (case 2)"
	}
	s.Note(fmt.Sprintf("observed: B's row is %s; the supervisor reported %s; %d failures for A in the error history", latest, reported, len(fa)))

	if latest == "offered" {
		s.Verify("B's row is still offered, so a retry is refused (409 collector_not_retryable): only a new configuration tries again", 0, func() (string, error) {
			_, err := api.Retry(ctx, r.org, r.fleet.ID, r.id)
			if err == nil {
				return "", fmt.Errorf("the retry was accepted")
			}
			if !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "collector_not_retryable") {
				return err.Error(), fmt.Errorf("not a 409 collector_not_retryable")
			}
			return "409 collector_not_retryable", nil
		})
	}

	giveABack(ctx, s, r)

	h, err := db.History(ctx, r.id)
	if err != nil {
		t.Fatal(err)
	}
	rollForwardToC(ctx, t, s, r, forward{pubNumber: 3, applyWithin: supervisorApplyTimeout + 90*time.Second,
		offerSteps: "#7, #8 no, #9", applySteps: "#3, #4, #5", supersedes: h[len(h)-1].Status == "offered"})
	r.lookAround(s)
}
