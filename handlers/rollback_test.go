package handlers

import (
	"testing"
	"time"

	"github.com/telflo/opamp-server/store/collectors"
	"github.com/telflo/opamp-server/store/fleets"
)

// ten is the decide tests' "now"; at(m) is m minutes after it, or before
// when negative.
var ten = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

func at(minutes float64) *time.Time {
	t := ten.Add(time.Duration(minutes * float64(time.Minute)))
	return &t
}

func hrow(hash string, status collectors.HistoryStatus, pushed *time.Time) *collectors.HistoryRow {
	return &collectors.HistoryRow{Version: 2, SHA256: hash, Status: status, PushedAt: pushed}
}

func target(hash string) *collectors.RollbackTarget {
	return &collectors.RollbackTarget{HistoryRow: collectors.HistoryRow{Version: 1, SHA256: hash, Status: collectors.HistoryServedSuccess}}
}

// want is a decision in comparable form.
type want struct {
	push      pushKind
	fullState bool
	set       string
	insert    string
}

func flatten(d decision) want {
	w := want{push: d.Push, fullState: d.FullState}
	if d.SetStatus != nil {
		w.set = string(*d.SetStatus)
	}
	if d.Insert != nil {
		w.insert = string(*d.Insert)
	}
	return w
}

// base is an input at ten: wanted hash A, the collector reporting A,
// applied-capable.
func base() rollbackInput {
	return rollbackInput{Reported: "A", Wanted: "A", ReportsStatus: true, FullStateDue: true, Now: ten}
}

type decideCase struct {
	name string
	in   rollbackInput
	want want
}

// sharedCase is a case of the shared table: supWant, when set, is
// decideSupervisorRollback's expectation where it differs from want.
type sharedCase struct {
	name    string
	in      rollbackInput
	want    want
	supWant *want
}

func runCases(t *testing.T, cases []decideCase, decide func(rollbackInput) decision) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := flatten(decide(c.in)); got != c.want {
				t.Fatalf("decision = %+v, want %+v", got, c.want)
			}
		})
	}
}

func with(in rollbackInput, f func(*rollbackInput)) rollbackInput {
	f(&in)
	return in
}

func TestDecideTelfloRollback(t *testing.T) {
	const (
		offered  = collectors.HistoryOffered
		failed   = collectors.HistoryFailed
		rolled   = collectors.HistoryRolledBack
		served   = collectors.HistoryServedSuccess
		sFailed  = collectors.StatusFailed
		sApply   = collectors.StatusApplying
		sApplied = collectors.StatusApplied
	)
	pushed := func(in *rollbackInput) {
		in.LastOffered = hrow("A", offered, at(-5))
		in.ReportAt = at(-4)
	}
	cases := []decideCase{
		{"FAILED after the push, target: rolled_back and push the target",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = sFailed; in.Target = target("P") }),
			want{set: "rolled_back", push: pushTarget}},
		{"FAILED after the push, no target: failed, no push",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = sFailed }),
			want{set: "failed"}},
		{"APPLYING 3m+1s old: as FAILED",
			with(base(), func(in *rollbackInput) {
				pushed(in)
				in.Status = sApply
				in.ReportAt = at(-3 - 1.0/60)
				in.Target = target("P")
			}),
			want{set: "rolled_back", push: pushTarget}},
		{"APPLYING exactly 3m old: falls through",
			with(base(), func(in *rollbackInput) {
				pushed(in)
				in.Status = sApply
				in.ReportAt = at(-3)
				in.Target = target("P")
			}),
			want{}},
		{"FAILED for an older version's hash: the latest's rules apply",
			with(base(), func(in *rollbackInput) {
				pushed(in)
				in.Status = sFailed
				in.Reported = "OLD"
				in.Target = target("P")
			}),
			want{push: pushLatest, fullState: true}},
		{"a retry row with the old FAILED stored: no status, push again",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", offered, nil)
				in.Status = sFailed
				in.ReportAt = at(-4)
			}),
			want{push: pushLatest, fullState: true}},
		{"rolled_back, collector reports the target's hash: no push",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", rolled, at(-5))
				in.Reported = "P"
				in.Target = target("P")
			}),
			want{}},
		{"rolled_back, collector reports another hash: push the target",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", rolled, at(-5))
				in.Reported = "A"
				in.Target = target("P")
			}),
			want{push: pushTarget}},
		{"rolled_back, no target: nothing",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("A", rolled, at(-5)) }),
			want{}},
		{"failed row pushed 2m59s ago: no push",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", failed, at(-2.0-59.0/60))
				in.ReportAt = at(-4)
				in.Status = sFailed
			}),
			want{}},
		{"failed row pushed 3m ago: push the latest and ask for the full state",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", failed, at(-3))
				in.ReportAt = at(-4)
				in.Status = sFailed
			}),
			want{push: pushLatest, fullState: true}},
		{"failed row never pushed: push the latest",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("A", failed, nil) }),
			want{push: pushLatest, fullState: true}},
		{"failed row, APPLIED after its push: served_success",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", failed, at(-5))
				in.ReportAt = at(-1)
				in.Status = sApplied
			}),
			want{set: "served_success"}},
		{"offered, APPLIED after its push: served_success",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = sApplied }),
			want{set: "served_success"}},
		{"offered, reported the latest after its push, no verdict yet: wait",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = sApply; in.ReportAt = at(-1) }),
			want{}},
		{"offered, pushed, no answer yet, reports status: push again with the full state",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", offered, at(-5))
				in.Reported = "OLD"
			}),
			want{push: pushLatest, fullState: true}},
		{"offered, pushed, no answer yet, does not report status: nothing",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", offered, at(-5))
				in.Reported = "OLD"
				in.ReportsStatus = false
			}),
			want{}},
	}
	runCases(t, cases, func(in rollbackInput) decision { return decideTelfloRollback(in, true) })
}

func TestDecideNoRollback(t *testing.T) {
	in := base()
	in.LastOffered = hrow("A", collectors.HistoryOffered, at(-5))
	in.ReportAt = at(-4)
	in.Status = collectors.StatusFailed
	in.Target = target("P")
	if got, w := flatten(decideTelfloRollback(in, false)), (want{set: "failed"}); got != w {
		t.Fatalf("decision = %+v, want %+v", got, w)
	}
}

func TestDecideSupervisorRollback(t *testing.T) {
	const (
		offered = collectors.HistoryOffered
		failed  = collectors.HistoryFailed
		rolled  = collectors.HistoryRolledBack
	)
	pushed := func(in *rollbackInput) {
		in.LastOffered = hrow("A", offered, at(-5))
		in.ReportAt = at(-4)
	}
	cases := []decideCase{
		{"APPLIED for another hash after the push: rolled_back, no push",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = collectors.StatusApplied; in.Reported = "OLDER" }),
			want{set: "rolled_back"}},
		{"APPLIED for a hash no row has: rolled_back, no push",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = collectors.StatusApplied; in.Reported = "NEVER-SEEN" }),
			want{set: "rolled_back"}},
		{"APPLIED for the latest: served_success",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = collectors.StatusApplied }),
			want{set: "served_success"}},
		{"FAILED for the latest, nothing changed: no push, no status",
			with(base(), func(in *rollbackInput) { pushed(in); in.Status = collectors.StatusFailed }),
			want{}},
		{"offered, pushed, no answer, full state due: ask for it, never push",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("A", offered, at(-5)); in.Reported = "OLD" }),
			want{fullState: true}},
		{"offered, pushed, no answer, full state not due: nothing",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", offered, at(-5))
				in.Reported = "OLD"
				in.FullStateDue = false
			}),
			want{}},
		{"rolled_back, the restarted collector reports FAILED for it: nothing",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", rolled, at(-5))
				in.ReportAt = at(-1)
				in.Status = collectors.StatusFailed
			}),
			want{}},
		{"failed row: nothing",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("A", failed, at(-5)) }),
			want{}},
		{"a retry row (offered, never pushed): push and ask for the full state",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("A", offered, nil) }),
			want{push: pushLatest, fullState: true}},
	}
	runCases(t, cases, decideSupervisorRollback)
}

func TestSupervisorFailedLatestStillDeliversANewConfig(t *testing.T) {
	in := base()
	in.LastOffered = hrow("A", collectors.HistoryOffered, at(-5))
	in.ReportAt = at(-4)
	in.Status = collectors.StatusFailed
	in.Wanted = "B"
	if got, w := flatten(decideSupervisorRollback(in)), (want{insert: "offered", push: pushLatest}); got != w {
		t.Fatalf("decision = %+v, want %+v", got, w)
	}
}

func TestBothFlowsShareTheseRules(t *testing.T) {
	const served = collectors.HistoryServedSuccess
	cases := []sharedCase{
		{"the upgrade: no rows, collector APPLIED for Wanted",
			with(base(), func(in *rollbackInput) { in.Status = collectors.StatusApplied; in.ReportAt = at(0) }),
			want{insert: "served_success"}, nil},
		{"no rows, collector FAILED for Wanted",
			with(base(), func(in *rollbackInput) { in.Status = collectors.StatusFailed; in.ReportAt = at(0) }),
			want{insert: "offered", push: pushLatest}, nil},
		{"no rows, collector APPLYING for Wanted",
			with(base(), func(in *rollbackInput) { in.Status = collectors.StatusApplying; in.ReportAt = at(0) }),
			want{insert: "offered", push: pushLatest}, nil},
		{"no rows, collector APPLIED for another hash",
			with(base(), func(in *rollbackInput) { in.Status = collectors.StatusApplied; in.Reported = "OLD" }),
			want{insert: "offered", push: pushLatest}, nil},
		{"Wanted differs from the latest",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("OLD", served, at(-5)); in.Reported = "OLD" }),
			want{insert: "offered", push: pushLatest}, nil},
		{"latest served_success, collector reports it",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("A", served, at(-5)) }),
			want{}, nil},
		{"latest served_success, collector reports another hash, reports status: push and ask for the full state",
			with(base(), func(in *rollbackInput) { in.LastOffered = hrow("A", served, at(-5)); in.Reported = "OTHER" }),
			want{push: pushLatest, fullState: true}, nil},
		{"latest served_success, collector reports another hash, no status capability: nothing",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", served, at(-5))
				in.Reported = "OTHER"
				in.ReportsStatus = false
			}),
			want{}, nil},
		{"TestAReportFromThePushsOwnPollDoesntCount: ReportAt equals PushedAt, treated as no answer",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryOffered, at(0))
				in.ReportAt = at(0)
				in.Status = collectors.StatusApplied
				in.Reported = "A"
				in.FullStateDue = false
			}),
			want{push: pushLatest, fullState: true}, &want{}},
		{"a report from the push's own poll, collector reports another hash: not rolled back",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryOffered, at(0))
				in.ReportAt = at(0)
				in.Status = collectors.StatusApplied
				in.Reported = "OLD"
				in.FullStateDue = false
			}),
			want{push: pushLatest, fullState: true}, &want{}},
		{"newVersion comes after #3: counted FAILED for an offered row, a target, Wanted differs (telflo)",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryOffered, at(-5))
				in.ReportAt = at(-4)
				in.Status = collectors.StatusFailed
				in.Target = target("P")
				in.Wanted = "B"
			}),
			want{set: "rolled_back", push: pushTarget}, &want{insert: "offered", push: pushLatest}},
		{"newVersion comes after #3: counted APPLIED for the latest, Wanted differs (supervisor)",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryOffered, at(-5))
				in.ReportAt = at(-4)
				in.Status = collectors.StatusApplied
				in.Wanted = "B"
			}),
			want{set: "served_success"}, &want{set: "served_success"}},
		{"a counted APPLYING for the latest, Wanted differs: a new version",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryOffered, at(-5))
				in.ReportAt = at(-1)
				in.Status = collectors.StatusApplying
				in.Wanted = "B"
			}),
			want{insert: "offered", push: pushLatest}, nil},
		{"a counted APPLYING for the latest, Wanted the same: nothing pushed",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryOffered, at(-5))
				in.ReportAt = at(-1)
				in.Status = collectors.StatusApplying
				in.FullStateDue = false
			}),
			want{}, nil},
		{"a failed row with a counted FAILED and a target: not rolled back again",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryFailed, at(-5))
				in.ReportAt = at(-4)
				in.Status = collectors.StatusFailed
				in.Target = target("P")
			}),
			want{push: pushLatest, fullState: true}, &want{}},
		{"a served_success row with a counted APPLIED for its hash: not re-marked",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryServedSuccess, at(-5))
				in.ReportAt = at(-4)
				in.Status = collectors.StatusApplied
			}),
			want{}, nil},
		{"a rolled_back row with a counted APPLIED for its hash: not re-marked",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryRolledBack, at(-5))
				in.ReportAt = at(-4)
				in.Status = collectors.StatusApplied
			}),
			want{}, nil},
		{"a served_success row with a counted APPLIED for another hash: not rolled_back",
			with(base(), func(in *rollbackInput) {
				in.LastOffered = hrow("A", collectors.HistoryServedSuccess, at(-5))
				in.ReportAt = at(-4)
				in.Status = collectors.StatusApplied
				in.Reported = "OTHER"
			}),
			want{push: pushLatest, fullState: true}, nil},
	}
	t.Run("telflo_rollback", func(t *testing.T) {
		runCases(t, shared(cases, false), func(in rollbackInput) decision { return decideTelfloRollback(in, true) })
	})
	t.Run("supervisor_rollback", func(t *testing.T) {
		runCases(t, shared(cases, true), decideSupervisorRollback)
	})
}

// shared is the table's cases for one flow.
func shared(cases []sharedCase, supervisor bool) []decideCase {
	var out []decideCase
	for _, c := range cases {
		w := c.want
		if supervisor && c.supWant != nil {
			w = *c.supWant
		}
		out = append(out, decideCase{c.name, c.in, w})
	}
	return out
}

// needsRollbackTarget reads the target only where the decision may push it
// (telflo-rollback-workflow.drawio #6, #13): an offered latest whose report
// for its hash counts and is FAILED or stuck APPLYING (failedOrStuck), or a
// rolled_back latest, still wanted, whose target (the poll statement's
// hash) isn't what the collector reports.
// Both reads are made in telflo_rollback alone, never in no_rollback or
// supervisor_rollback (serverRollsBack). An unset mode is telflo_rollback.
func TestNeedsRollbackTarget(t *testing.T) {
	offered := hrow("A", collectors.HistoryOffered, at(-5))
	rolled := hrow("A", collectors.HistoryRolledBack, at(-5))
	hash := func(s string) *string { return &s }
	cases := []struct {
		name      string
		mode      fleets.RollbackMode
		latest    *collectors.HistoryRow
		status    collectors.EffectiveStatus
		reported  string
		reportAt  *time.Time
		targetSHA *string
		want      bool
		wanted    string // "" for base()'s
	}{
		{"telflo, rolled_back, reporting another hash", fleets.TelfloRollback, rolled, "", "C", nil, hash("B"), true, ""},
		{"telflo, rolled_back, reporting its target's hash", fleets.TelfloRollback, rolled, collectors.StatusApplied, "B", at(-1), hash("B"), false, ""},
		{"telflo, rolled_back, no target", fleets.TelfloRollback, rolled, "", "C", nil, nil, false, ""},
		{"telflo, offered with a counted FAILED", fleets.TelfloRollback, offered, collectors.StatusFailed, "A", at(-1), nil, true, ""},
		{"telflo, offered with a counted APPLYING, not yet stuck", fleets.TelfloRollback, offered, collectors.StatusApplying, "A", at(-1), nil, false, ""},
		{"telflo, offered with a counted APPLYING, stuck", fleets.TelfloRollback, offered, collectors.StatusApplying, "A", at(-4), nil, true, ""},
		{"telflo, rolled_back, a new version wanted", fleets.TelfloRollback, rolled, "", "C", nil, hash("B"), false, "Z"},
		{"telflo, offered with a FAILED from before its push", fleets.TelfloRollback, offered, collectors.StatusFailed, "A", at(-6), nil, false, ""},
		{"telflo, offered with a FAILED at its push", fleets.TelfloRollback, offered, collectors.StatusFailed, "A", at(-5), nil, false, ""},
		{"telflo, offered with a FAILED for another hash", fleets.TelfloRollback, offered, collectors.StatusFailed, "C", at(-1), nil, false, ""},
		{"telflo, offered never pushed", fleets.TelfloRollback, hrow("A", collectors.HistoryOffered, nil), collectors.StatusFailed, "A", at(-1), nil, false, ""},
		{"telflo, offered with APPLIED", fleets.TelfloRollback, offered, collectors.StatusApplied, "A", at(-1), nil, false, ""},
		{"telflo, offered with no status", fleets.TelfloRollback, offered, "", "A", nil, nil, false, ""},
		{"telflo, served_success", fleets.TelfloRollback, hrow("A", collectors.HistoryServedSuccess, at(-5)), collectors.StatusFailed, "A", at(-1), nil, false, ""},
		{"telflo, failed latest", fleets.TelfloRollback, hrow("A", collectors.HistoryFailed, at(-5)), collectors.StatusFailed, "A", at(-1), nil, false, ""},
		{"telflo, no rows", fleets.TelfloRollback, nil, collectors.StatusFailed, "A", at(-1), nil, false, ""},
		// A principal without the mode (no path that sets it) is the
		// column's default, telflo_rollback.
		{"unset, rolled_back, reporting another hash", "", rolled, "", "C", nil, hash("B"), true, ""},
		{"unset, offered with a counted FAILED", "", offered, collectors.StatusFailed, "A", at(-1), nil, true, ""},
		{"supervisor, rolled_back", fleets.SupervisorRollback, rolled, "", "C", nil, hash("B"), false, ""},
		{"no_rollback, rolled_back, not on its target", fleets.NoRollback, rolled, "", "C", nil, hash("B"), false, ""},
		{"supervisor, offered with a counted FAILED", fleets.SupervisorRollback, offered, collectors.StatusFailed, "A", at(-1), nil, false, ""},
		{"no_rollback, offered with a counted FAILED", fleets.NoRollback, offered, collectors.StatusFailed, "A", at(-1), nil, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base()
			in.LastOffered, in.Status, in.Reported, in.ReportAt = c.latest, c.status, c.reported, c.reportAt
			if c.wanted != "" {
				in.Wanted = c.wanted
			}
			if got := needsRollbackTarget(c.mode, in, c.targetSHA); got != c.want {
				t.Fatalf("needsRollbackTarget = %v, want %v", got, c.want)
			}
		})
	}
}

// decide switches on the fleet's mode in one place; a principal without
// one (no path that sets it) decides as telflo_rollback, the column's
// default, not no_rollback.
func TestDecideSwitchesOnTheModeAndAnUnsetModeIsTelfloRollback(t *testing.T) {
	failedB := with(base(), func(in *rollbackInput) {
		in.Reported, in.Wanted, in.Status, in.ReportAt = "B", "B", collectors.StatusFailed, at(-1)
		in.LastOffered, in.Target = hrow("B", collectors.HistoryOffered, at(-2)), target("A")
	})
	appliedA := with(failedB, func(in *rollbackInput) { in.Reported, in.Status = "A", collectors.StatusApplied })
	cases := []struct {
		mode fleets.RollbackMode
		in   rollbackInput
		want want
	}{
		{"", failedB, want{push: pushTarget, set: "rolled_back"}},
		{fleets.TelfloRollback, failedB, want{push: pushTarget, set: "rolled_back"}},
		{fleets.NoRollback, failedB, want{set: "failed"}},
		{fleets.SupervisorRollback, failedB, want{}},
		{fleets.SupervisorRollback, appliedA, want{set: "rolled_back"}},
	}
	for _, c := range cases {
		if got := flatten(decide(c.mode, c.in)); got != c.want {
			t.Errorf("decide(%q) = %+v, want %+v", c.mode, got, c.want)
		}
	}
}
