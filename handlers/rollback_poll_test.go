package handlers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-telemetry/opamp-go/protobufs"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/proto"

	"github.com/telflo/opamp-server/middleware"
	"github.com/telflo/opamp-server/store/collectors"
	"github.com/telflo/opamp-server/store/fleets"
	"github.com/telflo/opamp-server/store/storetest"
)

// The poll's config history end to end, one test per mode's main path
// (telflo-rollback-workflow.drawio, supervisor-rollback-workflow.drawio),
// on the Postgres stores as the server's role.

const (
	rollbackA = "receivers:\n  otlp:\n# config A\n"
	rollbackB = "receivers:\n  otlp:\n# config B\n"
)

// withReportsRemoteConfig advertises ReportsRemoteConfig (0x1000): the
// agent reports its configuration's status.
func withReportsRemoteConfig() msgOption {
	return func(m *protobufs.AgentToServer) {
		m.Capabilities |= uint64(protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig)
	}
}

// statusOf is a RemoteConfigStatus of text.
func statusOf(text string, status protobufs.RemoteConfigStatuses) msgOption {
	return withStatus(text, status, "")
}

const (
	statusApplied  = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLIED
	statusFailed   = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_FAILED
	statusApplying = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLYING
)

// pollOutcome polls as ok does (the message naming the fleet's Default
// group) and answers the answer and the outcome the poll stamped on its
// span.
func (x *harness) pollOutcome(p middleware.Principal, msg *protobufs.AgentToServer) (*protobufs.ServerToAgent, string) {
	x.t.Helper()
	body, err := proto.Marshal(x.namingDefault(p, msg))
	if err != nil {
		x.t.Fatal(err)
	}
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer func() { _ = provider.Shutdown(context.Background()) }()
	req := httptest.NewRequest(http.MethodPost, middleware.AgentRoute, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	ctx, span := provider.Tracer("rollback-poll-test").Start(middleware.WithPrincipal(req.Context(), p), "poll")
	rec := httptest.NewRecorder()
	x.h.ServeHTTP(rec, req.WithContext(ctx))
	span.End()
	if rec.Code != http.StatusOK {
		x.t.Fatalf("poll: %d %q; want 200", rec.Code, rec.Body.String())
	}
	outcome := ""
	for _, ended := range recorder.Ended() {
		for _, kv := range ended.Attributes() {
			if kv.Key == "opamp.outcome" {
				outcome = kv.Value.AsString()
			}
		}
	}
	return decode(x.t, rec), outcome
}

// history is the fleet's collector's config_hist rows, oldest first.
func (x *harness) history(c fleets.Creation, uid uuid.UUID) []collectors.HistoryRow {
	x.t.Helper()
	id := x.collector(c, uid).ID
	rows, err := x.s.Databases.Owner.Query(context.Background(), `
		select version, config_hash, status, pushed_at
		  from opamp_server.config_hist
		 where organization_id = $1 and collector_instance_id = $2
		 order by version`, c.Fleet.OrganizationID, id)
	if err != nil {
		x.t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (collectors.HistoryRow, error) {
		var h collectors.HistoryRow
		var status string
		err := row.Scan(&h.Version, &h.SHA256, &status, &h.PushedAt)
		h.Status = collectors.HistoryStatus(status)
		return h, err
	})
	if err != nil {
		x.t.Fatal(err)
	}
	return got
}

// wantHistory fails the test unless the collector's rows are, oldest
// first, of the hashes and statuses given (text, status, text, status …).
func (x *harness) wantHistory(step string, c fleets.Creation, uid uuid.UUID, pairs ...any) {
	x.t.Helper()
	got := x.history(c, uid)
	var have, want []string
	for _, h := range got {
		have = append(have, h.SHA256[:12]+" "+string(h.Status))
	}
	for i := 0; i < len(pairs); i += 2 {
		want = append(want, sha(pairs[i].(string))[:12]+" "+string(pairs[i+1].(collectors.HistoryStatus)))
	}
	if strings.Join(have, ", ") != strings.Join(want, ", ") {
		x.t.Fatalf("%s: history [%s]; want [%s]", step, strings.Join(have, ", "), strings.Join(want, ", "))
	}
}

// appliedThenB is a collector of c pushed A, APPLIED for A (v1
// served_success), then pushed B (v2 offered), the clock 5 s past each
// poll. It answers the collector's uid and the next sequence number.
func appliedThenB(x *harness, c fleets.Creation, opts ...msgOption) (uuid.UUID, uint64) {
	x.t.Helper()
	pubA := x.publish(storetest.OrgA, rollbackA)
	x.assign(c, c.DefaultGroupID, pubA)
	uid := uuid.New()
	if got := pushed(x.t, x.ok(rotate(c), message(uid, 1, opts...))); got != rollbackA {
		x.t.Fatalf("the first poll pushed %q; want A", got)
	}
	x.clock.Advance(5 * time.Second)
	if got := pushed(x.t, x.ok(rotate(c), message(uid, 2, withoutDescription(), statusOf(rollbackA, statusApplied)))); got != "" {
		x.t.Fatalf("APPLIED for A pushed %q", got)
	}
	x.wantHistory("A applied", c, uid, rollbackA, collectors.HistoryServedSuccess)
	x.clock.Advance(5 * time.Second)
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, rollbackB))
	if got := pushed(x.t, x.ok(rotate(c), message(uid, 3, withoutDescription()))); got != rollbackB {
		x.t.Fatalf("B assigned: pushed %q; want B", got)
	}
	x.wantHistory("B pushed", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryOffered)
	x.clock.Advance(5 * time.Second)
	return uid, 4
}

// telflo_rollback: a FAILED for B rolls back to A, the last config that
// worked (telflo-rollback-workflow.drawio #6): A's bytes pushed, v2
// rolled_back, served_* still B; the collector's APPLIED for A then pushes
// nothing (#13: it reports the target's hash) and it isn't pending.
func TestTelfloRollbackPushesTheLastConfigThatWorked(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	uid, seq := appliedThenB(x, c)

	answer, outcome := x.pollOutcome(rotate(c), message(uid, seq, withoutDescription(), statusOf(rollbackB, statusFailed)))
	if got := pushed(t, answer); got != rollbackA || outcome != outcomeRolledBack {
		t.Fatalf("FAILED for B: pushed %q, outcome %s; want A, %s", got, outcome, outcomeRolledBack)
	}
	x.wantHistory("rolled back", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryRolledBack)
	if l := x.collector(c, uid); l.ServedSHA256 == nil || *l.ServedSHA256 != sha(rollbackB) {
		t.Fatalf("a rollback moved served_*: %+v", l.Collector)
	}

	x.clock.Advance(5 * time.Second)
	answer, outcome = x.pollOutcome(rotate(c), message(uid, seq+1, withoutDescription(), statusOf(rollbackA, statusApplied)))
	if answer.GetRemoteConfig() != nil || outcome != outcomeAck {
		t.Fatalf("APPLIED for A after the rollback: pushed %v, outcome %s", answer.GetRemoteConfig() != nil, outcome)
	}
	if s := x.collector(c, uid).Sync(); s == collectors.Pending {
		t.Fatalf("after the rollback: sync %s", s)
	}
	x.wantHistory("A running", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryRolledBack)
}

// A fleet switched from telflo_rollback to no_rollback keeps the rollbacks
// it made: the rollback's push lost, the collector still reports FAILED for
// the bad hash, and the next poll pushes the target again
// (telflo-rollback-workflow.drawio #13; the modes differ only at #6).
func TestARollbackPushLostAfterTheFleetSwitchesToNoRollbackIsPushedAgain(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	uid, seq := appliedThenB(x, c)

	answer, outcome := x.pollOutcome(rotate(c), message(uid, seq, withoutDescription(), statusOf(rollbackB, statusFailed)))
	if got := pushed(t, answer); got != rollbackA || outcome != outcomeRolledBack {
		t.Fatalf("FAILED for B: pushed %q, outcome %s; want A, %s", got, outcome, outcomeRolledBack)
	}

	// The fleet is switched; the push never reached the collector.
	switched := c
	switched.Fleet.ConfigRollback = fleets.NoRollback
	x.clock.Advance(5 * time.Second)
	answer, outcome = x.pollOutcome(rotate(switched), message(uid, seq+1, withoutDescription(), statusOf(rollbackB, statusFailed)))
	if got := pushed(t, answer); got != rollbackA {
		t.Fatalf("after the switch: pushed %q (outcome %s); want A again", got, outcome)
	}
	x.wantHistory("still rolled back", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryRolledBack)
}

// no_rollback: a FAILED for B marks v2 failed and pushes nothing
// (telflo-rollback-workflow.drawio #6); B is sent again, asking for the
// full state, once FullStateInterval has passed since its push (#13), not
// before; B's healthy APPLIED then marks v2 served_success (#7, #8).
func TestNoRollbackMarksFailedAndResendsEveryThreeMinutes(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleetWithMode(storetest.OrgA, "edge-prod", fleets.TypeServer, fleets.NoRollback)
	uid, seq := appliedThenB(x, c)
	pushedB := x.clock.Now().Add(-5 * time.Second)

	answer, outcome := x.pollOutcome(rotate(c), message(uid, seq, withoutDescription(), statusOf(rollbackB, statusFailed)))
	if answer.GetRemoteConfig() != nil || outcome != outcomeMarkedFailed {
		t.Fatalf("FAILED for B: pushed %v, outcome %s; want nothing, %s", answer.GetRemoteConfig() != nil, outcome, outcomeMarkedFailed)
	}
	x.wantHistory("marked failed", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryFailed)

	x.clock.Advance(pushedB.Add(FullStateInterval - time.Second).Sub(x.clock.Now()))
	if answer := x.ok(rotate(c), message(uid, seq+1, withoutDescription())); answer.GetRemoteConfig() != nil || fullState(answer) {
		t.Fatalf("2m59s after B's push: pushed %v, full state %v", answer.GetRemoteConfig() != nil, fullState(answer))
	}
	x.clock.Advance(time.Second)
	answer, outcome = x.pollOutcome(rotate(c), message(uid, seq+2, withoutDescription()))
	if got := pushed(t, answer); got != rollbackB || !fullState(answer) || outcome != outcomeRepushed {
		t.Fatalf("3m after B's push: pushed %q, full state %v, outcome %s; want B, the ask, %s", got, fullState(answer), outcome, outcomeRepushed)
	}
	x.wantHistory("resent", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryFailed)

	x.clock.Advance(5 * time.Second)
	if answer := x.ok(rotate(c), message(uid, seq+3, withoutDescription(), statusOf(rollbackB, statusApplied),
		withHealth(true, ""))); answer.GetRemoteConfig() != nil {
		t.Fatalf("B's APPLIED pushed again")
	}
	x.wantHistory("recovered", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryServedSuccess)
}

// supervisor_rollback: the supervisor rolls back itself. Its FAILED for B
// pushes nothing and leaves v2 offered (supervisor-rollback-workflow.drawio
// #3 goes on to #7, #14); its APPLIED for A, the restored config, marks v2
// rolled_back (#6); nothing is pushed after, ever (#10).
func TestSupervisorRollbackRecordsTheSupervisorsRollback(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleetWithMode(storetest.OrgA, "edge-prod", fleets.TypeServer, fleets.SupervisorRollback)
	uid, seq := appliedThenB(x, c, withRollbackDeclared())

	if answer := x.ok(rotate(c), message(uid, seq, withoutDescription(), statusOf(rollbackB, statusFailed))); answer.GetRemoteConfig() != nil {
		t.Fatalf("FAILED for B pushed a config")
	}
	x.wantHistory("FAILED for B", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryOffered)

	x.clock.Advance(30 * time.Second)
	answer, outcome := x.pollOutcome(rotate(c), message(uid, seq+1, withoutDescription(), statusOf(rollbackA, statusApplied)))
	if answer.GetRemoteConfig() != nil || outcome != outcomeSupervisorRolledBack {
		t.Fatalf("APPLIED for A: pushed %v, outcome %s; want nothing, %s", answer.GetRemoteConfig() != nil, outcome, outcomeSupervisorRolledBack)
	}
	x.wantHistory("restored", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryRolledBack)

	for i := range uint64(40) {
		x.clock.Advance(30 * time.Second)
		if answer := x.ok(rotate(c), message(uid, seq+2+i, withoutDescription())); answer.GetRemoteConfig() != nil {
			t.Fatalf("poll %d after the supervisor's rollback pushed a config", i)
		}
	}
	x.wantHistory("later", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryRolledBack)
}

// supervisor_rollback never pushes an offered row twice: B pushed and never
// answered, every poll for 10 minutes pushes nothing, and asks for the full
// state at most once every FullStateInterval
// (supervisor-rollback-workflow.drawio #14, #15).
func TestSupervisorRollbackNeverPushesAnOfferedRowTwice(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleetWithMode(storetest.OrgA, "edge-prod", fleets.TypeServer, fleets.SupervisorRollback)
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, rollbackB))
	uid := uuid.New()
	if got := pushed(t, x.ok(rotate(c), message(uid, 1, withRollbackDeclared(), withReportsRemoteConfig()))); got != rollbackB {
		t.Fatalf("the first poll pushed %q; want B", got)
	}
	var asks []time.Time
	for i := range uint64(20) {
		x.clock.Advance(30 * time.Second)
		answer := x.ok(rotate(c), message(uid, 2+i, withoutDescription(), withReportsRemoteConfig()))
		if answer.GetRemoteConfig() != nil {
			t.Fatalf("poll %d pushed the offered row again", i)
		}
		if fullState(answer) {
			if n := len(asks); n > 0 && x.clock.Now().Sub(asks[n-1]) < FullStateInterval {
				t.Fatalf("asked again %s after the last ask", x.clock.Now().Sub(asks[n-1]))
			}
			asks = append(asks, x.clock.Now())
		}
	}
	if len(asks) < 3 {
		t.Fatalf("asked %d times in 10 minutes; want one every %s", len(asks), FullStateInterval)
	}
	x.wantHistory("unanswered", c, uid, rollbackB, collectors.HistoryOffered)
}

// The upgrade: a collector enrolled and applied before the history existed
// (no rows) that reports APPLIED for what resolves gets version 1
// served_success and no push (telflo-rollback-workflow.drawio #11); its
// served pointer is reconciled and it reads in sync.
func TestTheUpgradePushesNoCollectorAlreadyRunningItsConfig(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, rollbackA))
	uid := uuid.New()
	enrolled, err := x.s.Collectors.Enroll(t.Context(), collectors.Enrollment{OrganizationID: storetest.OrgA, FleetID: c.Fleet.ID,
		InstanceUID: uid, TokenID: c.RotateTokenID, GroupID: &c.DefaultGroupID, At: x.clock.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.Collectors.Report(t.Context(), collectors.Report{OrganizationID: storetest.OrgA, FleetID: c.Fleet.ID,
		CollectorID: enrolled.Collector.ID, Effective: &collectors.Effective{SHA256: sha(rollbackA), Status: collectors.StatusApplied,
			At: x.clock.Now()}}); err != nil {
		t.Fatal(err)
	}
	x.clock.Advance(time.Minute)

	answer, outcome := x.pollOutcome(rotate(c), message(uid, 5, withoutDescription(), withReportsRemoteConfig()))
	if answer.GetRemoteConfig() != nil || outcome != outcomeReconciled {
		t.Fatalf("the upgrade: pushed %v, outcome %s; want nothing, %s", answer.GetRemoteConfig() != nil, outcome, outcomeReconciled)
	}
	x.wantHistory("upgraded", c, uid, rollbackA, collectors.HistoryServedSuccess)
	if h := x.history(c, uid); h[0].PushedAt != nil {
		t.Fatalf("the upgrade's row reads pushed at %v", *h[0].PushedAt)
	}
	if l := x.collector(c, uid); l.Sync() != collectors.InSync {
		t.Fatalf("after the upgrade: sync %s (%+v)", l.Sync(), l.Collector)
	}
	if answer := x.ok(rotate(c), message(uid, 6, withoutDescription(), withReportsRemoteConfig())); answer.GetRemoteConfig() != nil {
		t.Fatalf("the next poll pushed")
	}
}

// A rollback target whose recipe no longer rebuilds to its hash is no
// target: B's FAILED marks v2 failed and pushes nothing, and the poll logs
// one line naming versions and short hashes, never a value.
func TestATargetThatNoLongerRebuildsIsNoTarget(t *testing.T) {
	x := newHarness(t, testStores(t))
	x.variable(storetest.OrgA, "HOST", "a.example")
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	templated := "endpoint: ${org:HOST}\n"
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, templated))
	uid := uuid.New()
	running := pushed(t, x.ok(rotate(c), message(uid, 1)))
	x.clock.Advance(5 * time.Second)
	x.ok(rotate(c), message(uid, 2, withoutDescription(), statusOf(running, statusApplied)))
	x.wantHistory("A applied", c, uid, running, collectors.HistoryServedSuccess)
	if tag, err := x.s.Databases.Owner.Exec(t.Context(), `
		update opamp_server.rendered_configs set "values" = '{"HOST": "evil.example"}'::jsonb
		 where organization_id = $1 and config_hash = $2`, storetest.OrgA, sha(running)); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("corrupting the recipe: %v, %v", tag, err)
	}
	x.clock.Advance(5 * time.Second)
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, rollbackB))
	x.ok(rotate(c), message(uid, 3, withoutDescription()))
	x.clock.Advance(5 * time.Second)

	before := len(x.logLines())
	answer, outcome := x.pollOutcome(rotate(c), message(uid, 4, withoutDescription(), statusOf(rollbackB, statusFailed)))
	if answer.GetRemoteConfig() != nil || outcome != outcomeMarkedFailed {
		t.Fatalf("FAILED for B: pushed %q, outcome %s; want nothing, %s", pushed(t, answer), outcome, outcomeMarkedFailed)
	}
	x.wantHistory("no target", c, uid, running, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryFailed)
	var lines []map[string]any
	for _, line := range x.logLines()[before:] {
		if line["msg"] == "rollback target does not rebuild" {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 || lines[0]["target_version"] != float64(1) || lines[0]["target_sha256"] != sha(running)[:12] {
		t.Fatalf("log lines %v; want one naming the target's version and short hash", x.logLines()[before:])
	}
	for _, secret := range []string{"a.example", "evil.example", "endpoint", "HOST", sha(running)} {
		if strings.Contains(x.logs.String(), secret) {
			t.Fatalf("the logs hold %q", secret)
		}
	}
}

// telflo-rollback-workflow.drawio #16, from E4: v1 served_success, and the
// collector, which reports its config's status, reports another hash: the
// latest is pushed again with ReportFullState, else an unchanged config
// would never be answered. One that doesn't report its config's status is
// pushed nothing again.
func TestStepTenAsksForTheFullState(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, rollbackA))
	for _, reports := range []bool{true, false} {
		var opts []msgOption
		if reports {
			opts = append(opts, withReportsRemoteConfig())
		}
		uid := uuid.New()
		x.ok(rotate(c), message(uid, 1, opts...))
		x.clock.Advance(5 * time.Second)
		x.ok(rotate(c), message(uid, 2, append(opts, withoutDescription(), statusOf(rollbackA, statusApplied))...))
		x.wantHistory("A applied", c, uid, rollbackA, collectors.HistoryServedSuccess)
		x.clock.Advance(5 * time.Second)

		answer, outcome := x.pollOutcome(rotate(c), message(uid, 3, append(opts, withoutDescription(), statusOf(localYAML, statusApplied))...))
		switch got := pushed(t, answer); {
		case reports && (got != rollbackA || !fullState(answer) || outcome != outcomeRepushed):
			t.Fatalf("reporting another hash: pushed %q, full state %v, outcome %s; want A, the ask, %s", got, fullState(answer), outcome, outcomeRepushed)
		case !reports && got != "":
			t.Fatalf("an agent that doesn't report its config's status was pushed again")
		}
		x.wantHistory("after", c, uid, rollbackA, collectors.HistoryServedSuccess)
	}
}

// An APPLYING for the latest row for over StuckThreshold, recorded after
// its push, counts as failed (telflo-rollback-workflow.drawio #5): rolled
// back to the last config that worked.
func TestTelfloRollbackRollsBackAStuckApplying(t *testing.T) {
	x := newHarness(t, testStores(t))
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	uid, seq := appliedThenB(x, c)
	x.ok(rotate(c), message(uid, seq, withoutDescription(), statusOf(rollbackB, statusApplying)))
	x.clock.Advance(StuckThreshold - time.Second)
	if answer := x.ok(rotate(c), message(uid, seq+1, withoutDescription())); answer.GetRemoteConfig() != nil {
		t.Fatalf("applying for under %s was rolled back", StuckThreshold)
	}
	x.wantHistory("applying", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryOffered)
	x.clock.Advance(2 * time.Second)
	answer, outcome := x.pollOutcome(rotate(c), message(uid, seq+2, withoutDescription()))
	if got := pushed(t, answer); got != rollbackA || outcome != outcomeRolledBack {
		t.Fatalf("stuck applying: pushed %q, outcome %s; want A, %s", got, outcome, outcomeRolledBack)
	}
	x.wantHistory("rolled back", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryRolledBack)
}

// A poll's new version racing another writer's (a retry, another replica's
// poll) loses on the version's uniqueness: its status report is still
// written, it pushes nothing and answers history_conflict, and the next
// poll decides again on the winner's row.
func TestAHistoryConflictAnswersWithoutAPush(t *testing.T) {
	sp := &spy{}
	x := newHarness(t, testStores(t), withSpy(sp))
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, rollbackA))
	uid := uuid.New()
	x.ok(rotate(c), message(uid, 1))
	x.clock.Advance(5 * time.Second)
	x.ok(rotate(c), message(uid, 2, withoutDescription(), statusOf(rollbackA, statusApplied)))
	x.clock.Advance(5 * time.Second)
	x.assign(c, c.DefaultGroupID, x.publish(storetest.OrgA, rollbackB))
	id := x.collector(c, uid).ID
	sp.beforeReport = func() {
		if _, err := x.s.Databases.Owner.Exec(context.Background(), `
			insert into opamp_server.config_hist (organization_id, collector_instance_id, version, config_hash,
			  status, pushed_at, created_at, changed_at)
			values ($1, $2, 2, $3, 'offered', null, $4, $4)`, storetest.OrgA, id, sha(rollbackB), x.clock.Now()); err != nil {
			t.Errorf("the racing writer's row: %v", err)
		}
	}

	answer, outcome := x.pollOutcome(rotate(c), message(uid, 3, withoutDescription(), statusOf(rollbackA, statusFailed)))
	if answer.GetRemoteConfig() != nil || outcome != outcomeHistoryConflict {
		t.Fatalf("the race's loser: pushed %v, outcome %s; want nothing, %s", answer.GetRemoteConfig() != nil, outcome, outcomeHistoryConflict)
	}
	if l := x.collector(c, uid); l.EffectiveStatus == nil || *l.EffectiveStatus != collectors.StatusFailed {
		t.Fatalf("the loser's status report wasn't written: %+v", l.Collector)
	}
	x.wantHistory("the winner's row", c, uid, rollbackA, collectors.HistoryServedSuccess, rollbackB, collectors.HistoryOffered)

	x.clock.Advance(5 * time.Second)
	answer, outcome = x.pollOutcome(rotate(c), message(uid, 4, withoutDescription()))
	if got := pushed(t, answer); got != rollbackB || outcome != outcomePushed {
		t.Fatalf("the next poll: pushed %q, outcome %s; want B, %s", got, outcome, outcomePushed)
	}
}

// A rolled-back collector already running its target reads no target: the
// poll statement answers the target's hash (PollResult.TargetSHA256), and
// a collector reporting it is pushed nothing (telflo-rollback-workflow.drawio
// #13), with no RollbackTarget or YAML read. One reporting another hash is
// pushed the target again, read and rebuilt.
func TestARolledBackCollectorRunningItsTargetReadsNoTarget(t *testing.T) {
	sp := &spy{}
	x := newHarness(t, testStores(t), withSpy(sp))
	c := x.fleet(storetest.OrgA, "edge-prod", fleets.TypeServer)
	uid, seq := appliedThenB(x, c)
	if got := pushed(t, x.ok(rotate(c), message(uid, seq, withoutDescription(), statusOf(rollbackB, statusFailed)))); got != rollbackA {
		t.Fatalf("FAILED for B pushed %q; want A", got)
	}
	reads := sp.targetReads()
	if reads != 1 {
		t.Fatalf("the rollback read %d targets; want 1", reads)
	}

	_, yamls, _, _, _, _ := sp.counts()
	for i, opts := range [][]msgOption{{statusOf(rollbackA, statusApplied)}, nil, nil} {
		x.clock.Advance(30 * time.Second)
		answer, outcome := x.pollOutcome(rotate(c), message(uid, seq+1+uint64(i), append(opts, withoutDescription())...))
		if answer.GetRemoteConfig() != nil || outcome != outcomeAck {
			t.Fatalf("poll %d running the target: pushed %v, outcome %s", i, answer.GetRemoteConfig() != nil, outcome)
		}
	}
	if _, after, _, _, _, _ := sp.counts(); sp.targetReads() != reads || after != yamls {
		t.Fatalf("running the target: %d target reads, %d YAML reads; want none", sp.targetReads()-reads, after-yamls)
	}

	x.clock.Advance(30 * time.Second)
	answer, outcome := x.pollOutcome(rotate(c), message(uid, seq+10, withoutDescription(), statusOf(localYAML, statusApplied)))
	if got := pushed(t, answer); got != rollbackA || outcome != outcomeTargetPushed {
		t.Fatalf("reporting another hash: pushed %q, outcome %s; want A, %s", got, outcome, outcomeTargetPushed)
	}
	if sp.targetReads() != reads+1 {
		t.Fatalf("the target's re-push read %d targets; want 1", sp.targetReads()-reads)
	}
}
