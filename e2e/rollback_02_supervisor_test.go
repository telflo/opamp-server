//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The supervisor-rollback collector's apply timeout
// (supervisor/supervisor-rollback.yaml): it reports APPLIED, for a new
// config or a restored one, only once this runs out.
const supervisorApplyTimeout = 30 * time.Second

// supervisorFailAndRollBack is supervisor-rollback-workflow.drawio's
// rollback: a collector whose supervisor rolls back itself applies A, fails
// on B and restores A on its own; the server pushes nothing, and records the
// rollback when the supervisor reports APPLIED for A. container names the
// collector's container.
func supervisorFailAndRollBack(ctx context.Context, t *testing.T, s *Scenario, container string) *rolledBack {
	t.Helper()
	r := supervisorFailOnB(ctx, t, s, container)
	supervisorRollbackRecorded(ctx, t, s, r)
	return r
}

// supervisorFailOnB is supervisorFailAndRollBack's first half, up to the
// supervisor's restore of A: it returns inside the restore window, with v2
// (B) still offered and the APPLIED for A about config_apply_timeout away.
func supervisorFailOnB(ctx context.Context, t *testing.T, s *Scenario, container string) *rolledBack {
	t.Helper()
	good, broken := readConfig(t, "good.yaml"), readConfig(t, "broken-unknown-exporter.yaml")
	r := &rolledBack{a: SHA256(good), b: SHA256(broken), configuration: uuid.NewString()}
	r.names = map[string]string{r.a: "A", r.b: "B"}
	s.Note(fmt.Sprintf("A = testdata/configs/good.yaml (%s…), health check on %d\nB = testdata/configs/broken-unknown-exporter.yaml (%s…)\n"+
		"the supervisor reports APPLIED only once its config_apply_timeout (%s) runs out", r.a[:12], portA, r.b[:12], supervisorApplyTimeout))

	s.Setup("an organization and a fleet with configRollback supervisor_rollback", func() (string, error) {
		var err error
		if r.org, err = api.CreateOrganization(ctx, "e2e "+t.Name()); err != nil {
			return "", err
		}
		r.fleet, err = api.CreateFleet(ctx, r.org, "supervisor-rollback", "supervisor_rollback")
		return fmt.Sprintf("organization %s\nfleet %s, Default group %s", r.org, r.fleet.ID, r.fleet.DefaultGroupID), err
	})

	s.Setup("publishing A as version 1 and assigning it to the Default group", func() (string, error) {
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-supervisor-rollback", 1, good)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})

	s.Action("starting a real collector whose supervisor rolls back itself (automatic_config_rollback: true, config_apply_timeout: 30s)", func() (string, error) {
		var err error
		r.col, err = startCollector(ctx, t, container, r.fleet.DefaultBearer, r.fleet.DefaultGroupID, "supervisor-rollback.yaml")
		if err != nil {
			return "", err
		}
		return "container " + r.col.Name + ", supervisor file e2e/supervisor/supervisor-rollback.yaml", nil
	})

	s.Verify("the collector enrolls and applies A, reported after its apply timeout (#3, #4, #5): history v1 is A, served_success", 2*time.Minute, func() (string, error) {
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

	s.Verify("the collector really runs A: A's health check answers", time.Minute, func() (string, error) {
		ok, seen := r.col.Healthy(portA)
		if !ok {
			return seen, fmt.Errorf("A's health check doesn't answer")
		}
		return seen, nil
	})

	var v1 HistRow
	s.Action("sending a bad configuration: publishing B (an exporter type that doesn't exist) as version 2 and assigning it", func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		v1 = h[0]
		pub, err := api.Publish(ctx, r.org, r.configuration, "e2e-supervisor-rollback", 2, broken)
		if err != nil {
			return "", err
		}
		return "publication " + pub, api.AssignToGroup(ctx, r.org, r.fleet.ID, r.fleet.DefaultGroupID, pub)
	})

	var v2 HistRow
	var failure CollectorError
	s.Verify("the collector reports FAILED for B: the server records it and pushes nothing (#4 FAILED goes on): v2 B stays offered", 90*time.Second, func() (string, error) {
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
			return fmt.Sprintf("%d errors so far, none for B", len(errs)), fmt.Errorf("no FAILED for B yet")
		}
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := fmt.Sprintf("FAILED reported at %s (UTC): %s\n%s", failure.ReportedAt.UTC().Format("15:04:05.000"),
			failure.Message, FormatHistory(h, r.names))
		if err := wantHistory(h, r.names, "A served_success", "B offered"); err != nil {
			return seen, err
		}
		v2 = h[1]
		return seen, nil
	})

	s.Verify("the supervisor restored A itself, before the server did anything: A's health check answers", 20*time.Second, func() (string, error) {
		ok, seen := r.col.Healthy(portA)
		if !ok {
			return seen, fmt.Errorf("A's health check doesn't answer")
		}
		return seen, nil
	})

	r.v1, r.v2, r.failure = v1, v2, failure
	return r
}

// supervisorRollbackRecorded is the rest of supervisorFailAndRollBack: once
// its apply timeout runs out the supervisor reports APPLIED for A, the server
// marks v2 rolled_back having pushed nothing, and sync reads rolledBack.
func supervisorRollbackRecorded(ctx context.Context, t *testing.T, s *Scenario, r *rolledBack) {
	t.Helper()
	v1, v2, failure := r.v1, r.v2, r.failure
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
		return seen + fmt.Sprintf("\nAPPLIED for A came %.1fs after the FAILED for B",
			applied.Sub(failure.ReportedAt).Seconds()), nil
	})

	s.Verify("the server never pushed A (#6 pushes nothing): v1's and v2's pushed_at are unchanged", 0, func() (string, error) {
		h, err := db.History(ctx, r.id)
		if err != nil {
			return "", err
		}
		seen := FormatHistory(h, r.names)
		if !samePush(h[0].PushedAt, v1.PushedAt) {
			return seen, fmt.Errorf("v1's pushed_at moved")
		}
		if !samePush(h[1].PushedAt, v2.PushedAt) {
			return seen, fmt.Errorf("v2's pushed_at moved")
		}
		return seen, nil
	})

	s.Verify("the collector's sync reads rolledBack", 10*time.Second, func() (string, error) {
		c, err := onlyCollector(ctx, r.org, r.fleet.ID)
		if err != nil {
			return "", err
		}
		seen := describe(c, r.names)
		if c.Sync != "rolledBack" {
			return seen, fmt.Errorf("sync is %s, want rolledBack", c.Sync)
		}
		return seen, nil
	})
}

func samePush(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// The supervisor's own rollback: supervisor-rollback-workflow.drawio #3, #4,
// #6, the server pushing nothing.
func Test03_SupervisorRollback_FailedConfigRollsBackToLastGood(t *testing.T) {
	s := NewScenario(t, report,
		"A collector whose supervisor rolls back itself, in a supervisor_rollback fleet, fails on a\n"+
			"new configuration and restores its last good one on its own; the server pushes nothing,\n"+
			"and marks the new configuration rolled_back when the supervisor reports APPLIED for the old.",
		"supervisor #1 poll", "#2", "#3 yes", "#4 APPLIED latest", "#5 served_success", "#4 FAILED goes on",
		"#4 APPLIED another hash", "#6 rolled_back, nothing pushed", "sync rolledBack")
	supervisorFailAndRollBack(context.Background(), t, s, "supervisor-rollback").lookAround(s)
}

// After the supervisor's rollback, a new good configuration:
// supervisor-rollback-workflow.drawio #3 no (the latest row is rolled_back),
// #7-#9 (C is new: v3 offered and pushed), then C's APPLIED: #3, #4, #5.
func Test04_SupervisorRollback_RollsForwardToNewConfigAfterRollback(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A collector whose supervisor rolled back to A (as in test 03) is sent\n"+
			"a new valid configuration C when C is assigned: it rolls forward, C's history row ends\n"+
			"served_success, and the rolled-back B's row is left as it was.",
		"test 03's", "then #3 no", "#7", "#8 no", "#9 new version pushed", "#3 yes",
		"#4 APPLIED latest", "#5 served_success", "sync inSync")
	r := supervisorFailAndRollBack(ctx, t, s, "supervisor-rollforward")
	rollForwardToC(ctx, t, s, r, supervisorForward)
	r.lookAround(s)
}
