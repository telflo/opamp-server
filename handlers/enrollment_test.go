package handlers

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/open-telemetry/opamp-go/protobufs"

	"github.com/telflo/opamp-server/store/fleets"
	"github.com/telflo/opamp-server/store/storetest"
)

// Enrollment compares the collector's declaration of its own rollback
// (telflo.automatic_config_rollback) with the fleet's mode: only a
// supervisor_rollback fleet's collectors declare it. A mismatch is a 403
// and no collector row; a collector already enrolled is never checked
// again.
func TestEnrollmentRefusesARollbackDeclarationThatDoesntMatchTheFleet(t *testing.T) {
	x := newHarness(t, testStores(t))
	for _, tc := range []struct {
		mode     fleets.RollbackMode
		declared bool
		want     int
	}{
		{fleets.SupervisorRollback, true, http.StatusOK},
		{fleets.SupervisorRollback, false, http.StatusForbidden},
		{fleets.TelfloRollback, false, http.StatusOK},
		{fleets.TelfloRollback, true, http.StatusForbidden},
		{fleets.NoRollback, false, http.StatusOK},
		{fleets.NoRollback, true, http.StatusForbidden},
	} {
		c := x.fleetWithMode(storetest.OrgA, "edge-"+string(tc.mode)+"-"+map[bool]string{true: "declared", false: "silent"}[tc.declared],
			fleets.TypeServer, tc.mode)
		uid := uuid.New()
		opts := []msgOption{withGroup(c.DefaultGroupID)}
		if tc.declared {
			opts = append(opts, withRollbackDeclared())
		}
		rec, _ := x.pollAsIs(rotate(c), message(uid, 0, opts...))
		if rec.Code != tc.want {
			t.Fatalf("%s, declared %v: %d; want %d", tc.mode, tc.declared, rec.Code, tc.want)
		}
		_, found := x.findCollector(c, uid)
		if found != (tc.want == http.StatusOK) {
			t.Fatalf("%s, declared %v: collector enrolled = %v", tc.mode, tc.declared, found)
		}
	}

	// Refusals are logged sampled: at least the first is there, with ids only.
	refused := 0
	for _, line := range x.logLines() {
		if line["outcome"] == outcomeRollbackMismatch {
			refused++
		}
	}
	if refused == 0 {
		t.Fatalf("no %s refusal logged", outcomeRollbackMismatch)
	}

	// Only enrollment checks: an enrolled collector of a telflo_rollback
	// fleet that later declares true isn't refused.
	c := x.fleetWithMode(storetest.OrgA, "edge-enrolled", fleets.TypeServer, fleets.TelfloRollback)
	uid := uuid.New()
	x.ok(rotate(c), message(uid, 0, withGroup(c.DefaultGroupID)))
	if rec, _ := x.pollAsIs(rotate(c), message(uid, 1, withRollbackDeclared())); rec.Code != http.StatusOK {
		t.Fatalf("an enrolled collector declaring true later: %d; want 200", rec.Code)
	}
}

func TestRollbackDeclared(t *testing.T) {
	str := func(v string) *protobufs.AnyValue {
		return &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: v}}
	}
	boolean := func(v bool) *protobufs.AnyValue {
		return &protobufs.AnyValue{Value: &protobufs.AnyValue_BoolValue{BoolValue: v}}
	}
	with := func(v *protobufs.AnyValue) *protobufs.AgentToServer {
		return &protobufs.AgentToServer{AgentDescription: &protobufs.AgentDescription{
			NonIdentifyingAttributes: []*protobufs.KeyValue{{Key: attributeRollback, Value: v}}}}
	}
	for name, tc := range map[string]struct {
		msg  *protobufs.AgentToServer
		want bool
	}{
		"true":            {with(str("true")), true},
		"padded upper":    {with(str(" TRUE ")), true},
		"bool true":       {with(boolean(true)), true},
		"false":           {with(str("false")), false},
		"bool false":      {with(boolean(false)), false},
		"empty":           {with(str("")), false},
		"yes":             {with(str("yes")), false},
		"absent":          {&protobufs.AgentToServer{AgentDescription: &protobufs.AgentDescription{}}, false},
		"no description":  {&protobufs.AgentToServer{}, false},
		"other attribute": {&protobufs.AgentToServer{AgentDescription: &protobufs.AgentDescription{NonIdentifyingAttributes: []*protobufs.KeyValue{{Key: "x", Value: str("true")}}}}, false},
	} {
		if got := rollbackDeclared(tc.msg); got != tc.want {
			t.Errorf("%s: rollbackDeclared = %v; want %v", name, got, tc.want)
		}
	}
}
