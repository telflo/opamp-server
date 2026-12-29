//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// upgrade is tests 17 and 18: a collector running A from before 0.4.0 (its
// history deleted) gets v1 A as served_success on its next poll, with no
// push; then v1 is the rollback target when B fails.
func upgrade(t *testing.T, mode, container, firstSteps, rollbackWithin string, within time.Duration) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector already running A when the server is upgraded to 0.4.0 (no config history yet)\n"+
			"gets history v1 A, served_success, on its next poll, and is pushed nothing: the upgrade\n"+
			"doesn't push every collector. Then v1 is its rollback target when B fails.",
		firstSteps, "then "+rollbackWithin)
	r := onA(ctx, t, s, mode, container)
	broken := readConfig(t, "broken-unknown-exporter.yaml")
	s.Note(fmt.Sprintf("B = testdata/configs/broken-unknown-exporter.yaml (%s…)", r.b[:12]))

	edited := time.Now()
	s.SetupDB("deleting the collector's config_hist: the state of a collector that has run A since before 0.4.0, which added the history", func() (string, error) {
		if err := db.DeleteHistory(ctx, r.id); err != nil {
			return "", err
		}
		h, err := db.History(ctx, r.id)
		return FormatHistory(h, r.names), err
	})

	s.Verify("the next poll records v1 A as served_success and pushes nothing ("+firstSteps+")", 30*time.Second, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if err := wantHistory(h, r.names, "A served_success"); err != nil {
			return seen, err
		}
		if h[0].PushedAt != nil {
			return seen, fmt.Errorf("v1 has a pushed_at: it was pushed")
		}
		polls, err := noPushSince(edited)()
		return seen + "\n" + polls, err
	})
	s.Wait("watching two more polls", 2*heartbeat+5*time.Second)
	s.Verify("still nothing pushed, and sync reads inSync", 0, func() (string, error) {
		seen, err := noPushSince(edited)()
		if err != nil {
			return seen, err
		}
		c, desc, err := storedStatus(ctx, r)
		seen += "\n" + desc
		if err != nil {
			return seen, err
		}
		if c.Sync != "inSync" {
			return seen, fmt.Errorf("sync is %s, want inSync", c.Sync)
		}
		return seen, nil
	})

	s.Action("sending a bad configuration: publishing B as version 2 and assigning it", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-stale", 2, broken)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})
	s.Verify("the collector is rolled back to A, the upgrade's v1 ("+rollbackWithin+"): v2 B is rolled_back, it reports APPLIED for A, A's health check answers, and sync reads rolledBack", within, func() (string, error) {
		c, desc, err := storedStatus(ctx, r)
		if err != nil {
			return desc, err
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return desc, err
		}
		seen := desc + "\n" + FormatHistory(h, r.names)
		if err := wantHistory(h, r.names, "A served_success", "B rolled_back"); err != nil {
			return seen, err
		}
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

// telflo-rollback-workflow.drawio #11's exception: "No rows yet, and the
// collector already reports APPLIED for it: version 1 as served_success, no
// push."
func Test17_TelfloRollback_UpgradeRecordsRunningConfigWithoutPush(t *testing.T) {
	upgrade(t, "telflo_rollback", "upgrade",
		"#2 stored, #3 no, #9, #10 no, #11: no rows, already APPLIED", "#3-#6: the server pushes v1",
		2*time.Minute)
}

// supervisor-rollback-workflow.drawio #9's exception, the same.
func Test18_SupervisorRollback_UpgradeRecordsRunningConfigWithoutPush(t *testing.T) {
	upgrade(t, "supervisor_rollback", "supervisor-upgrade",
		"#2 stored, #3 no, #7, #8 no, #9: no rows, already APPLIED", "#4, #6: the supervisor restores A",
		supervisorApplyTimeout+2*time.Minute)
}
