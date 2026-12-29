package collectors_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/telflo/opamp-server/store/collectors"
	"github.com/telflo/opamp-server/store/fleets"
	. "github.com/telflo/opamp-server/store/storetest"
)

// The history's hashes.
var (
	hashA = sumOf("a")
	hashB = sumOf("b")
	hashC = sumOf("c")
	hashD = sumOf("d")
)

// microsecond is t as the history keeps it: UTC, to the microsecond.
func microsecond(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// historyRow is a config_hist row as the tests read it, under the store.
type historyRow struct {
	Version              int
	SHA256               string
	Status               collectors.HistoryStatus
	PushedAt             *time.Time
	CreatedAt, ChangedAt time.Time
}

// insertHistory inserts a config_hist row for the collector, as the
// server's role would, created and changed at Now.
func insertHistory(t *testing.T, s *Stores, c collectors.Collector, version int, sha string,
	status collectors.HistoryStatus, pushedAt *time.Time) {
	t.Helper()
	if _, err := s.Databases.Runtime.Exec(ctx, `
		insert into opamp_server.config_hist (organization_id, collector_instance_id, version, config_hash,
		  status, pushed_at, created_at, changed_at)
		values ($1, $2, $3, $4, $5, $6, $7, $7)`,
		c.OrganizationID, c.ID, version, sha, string(status), pushedAt, Now); err != nil {
		t.Fatalf("inserting history row %d: %v", version, err)
	}
}

// insertRecipe inserts a rendered_configs row of the organization's
// publication for the hash.
func insertRecipe(t *testing.T, s *Stores, org, publication uuid.UUID, sha, values string) {
	t.Helper()
	if _, err := s.Databases.Runtime.Exec(ctx, `
		insert into opamp_server.rendered_configs (organization_id, config_hash, publication_id, "values", created_at)
		values ($1, $2, $3, $4::jsonb, $5)`, org, sha, publication, values, Now); err != nil {
		t.Fatalf("inserting a recipe: %v", err)
	}
}

// history reads the collector's config_hist rows, oldest first.
func history(t *testing.T, s *Stores, c collectors.Collector) []historyRow {
	t.Helper()
	rows, err := s.Databases.Owner.Query(ctx, `
		select version, config_hash, status, pushed_at, created_at, changed_at
		  from opamp_server.config_hist
		 where organization_id = $1 and collector_instance_id = $2
		 order by version`, c.OrganizationID, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (historyRow, error) {
		var h historyRow
		var status string
		err := row.Scan(&h.Version, &h.SHA256, &status, &h.PushedAt, &h.CreatedAt, &h.ChangedAt)
		h.Status = collectors.HistoryStatus(status)
		if h.PushedAt != nil {
			*h.PushedAt = h.PushedAt.UTC()
		}
		h.CreatedAt, h.ChangedAt = h.CreatedAt.UTC(), h.ChangedAt.UTC()
		return h, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// recipes reads the organization's recipe of the hash: its publication and
// values as text, and how many rows hold it.
func recipes(t *testing.T, s *Stores, org uuid.UUID, sha string) (n int, publication *uuid.UUID, values *string) {
	t.Helper()
	if err := s.Databases.Owner.QueryRow(ctx, `
		select count(*), min(publication_id::text)::uuid, min("values"::text)
		  from opamp_server.rendered_configs
		 where organization_id = $1 and config_hash = $2`, org, sha).Scan(&n, &publication, &values); err != nil {
		t.Fatal(err)
	}
	return n, publication, values
}

// historyReport is a report of only a history write to the collector.
func historyReport(c collectors.Collector, h collectors.HistoryWrite) collectors.Report {
	return collectors.Report{OrganizationID: c.OrganizationID, FleetID: c.FleetID, CollectorID: c.ID, History: &h}
}

// insertWrite is a HistoryWrite inserting After+1 of sha as offered, pushed
// at at, of the fixture's publication with values.
func insertWrite(after int, sha string, at time.Time, values map[string]string) collectors.HistoryWrite {
	return collectors.HistoryWrite{At: at, Insert: &collectors.HistoryInsert{After: after, SHA256: sha,
		Status: collectors.HistoryOffered, PushedAt: &at,
		Recipe: collectors.Recipe{PublicationID: PubA, Values: values}}}
}

func pollOf(t *testing.T, s *Stores, c fleets.Creation, got collectors.Collector) collectors.PollResult {
	t.Helper()
	r, err := s.Collectors.Poll(ctx, collectors.PollRequest{OrganizationID: got.OrganizationID, FleetID: c.Fleet.ID,
		InstanceUID: got.InstanceUID, TokenID: c.RotateTokenID, At: Now, ReadsTargets: true})
	if err != nil || !r.Found || r.Collector.ID != got.ID {
		t.Fatalf("Poll = %+v, %v", r, err)
	}
	return r
}

// The poll reads the collector's newest history row, by version, with its
// hash, status and pushed_at; nil for a collector without one. Another
// collector's rows are never read.
func TestPollReadsTheLatestHistoryRow(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		other := enroll(t, s, c, "edge-02", Now)
		if r := pollOf(t, s, c, got); r.LastOffered != nil {
			t.Fatalf("LastOffered without rows = %+v; want nil", r.LastOffered)
		}
		pushed := Now.Add(-time.Minute)
		insertHistory(t, s, got, 1, hashA, collectors.HistoryRolledBack, nil)
		insertHistory(t, s, got, 2, hashB, collectors.HistoryServedSuccess, &pushed)
		insertHistory(t, s, got, 3, hashA, collectors.HistoryOffered, &pushed)
		for v := 1; v <= 5; v++ {
			insertHistory(t, s, other, v, hashC, collectors.HistoryFailed, nil)
		}
		r := pollOf(t, s, c, got)
		want := collectors.HistoryRow{Version: 3, SHA256: hashA, Status: collectors.HistoryOffered, PushedAt: Ptr(microsecond(pushed))}
		if r.LastOffered == nil || !reflect.DeepEqual(*r.LastOffered, want) || r.LastOffered.PushedAt.Location() != time.UTC {
			t.Fatalf("LastOffered = %+v; want %+v", r.LastOffered, want)
		}
		r = pollOf(t, s, c, other)
		want = collectors.HistoryRow{Version: 5, SHA256: hashC, Status: collectors.HistoryFailed}
		if r.LastOffered == nil || !reflect.DeepEqual(*r.LastOffered, want) {
			t.Fatalf("the other collector's LastOffered = %+v; want %+v", r.LastOffered, want)
		}
	})
}

// The poll reads the rollback target's hash in the same statement, only
// for a rolled_back latest row: the newest served_success row before it
// whose recipe exists. Nil for any other latest status, and for a
// rolled_back latest with no target.
func TestPollReadsTheRollbackTargetsHashForARolledBackLatestRow(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		insertRecipe(t, s, OrgA, PubA, hashA, `{}`)
		rolled := enroll(t, s, c, "edge-01", Now)
		insertHistory(t, s, rolled, 1, hashA, collectors.HistoryServedSuccess, nil)
		insertHistory(t, s, rolled, 2, hashB, collectors.HistoryRolledBack, nil)
		if r := pollOf(t, s, c, rolled); r.TargetSHA256 == nil || *r.TargetSHA256 != hashA {
			t.Fatalf("a rolled_back latest: TargetSHA256 = %v; want A", r.TargetSHA256)
		}
		// A newer served_success row without a recipe is no target.
		insertHistory(t, s, rolled, 3, hashC, collectors.HistoryServedSuccess, nil)
		insertHistory(t, s, rolled, 4, hashD, collectors.HistoryRolledBack, nil)
		if r := pollOf(t, s, c, rolled); r.TargetSHA256 == nil || *r.TargetSHA256 != hashA {
			t.Fatalf("past a row without a recipe: TargetSHA256 = %v; want A", r.TargetSHA256)
		}
		for i, status := range []collectors.HistoryStatus{collectors.HistoryOffered, collectors.HistoryFailed,
			collectors.HistoryServedSuccess, collectors.HistorySuperseded} {
			other := enroll(t, s, c, fmt.Sprintf("edge-other-%d", i), Now)
			insertHistory(t, s, other, 1, hashA, collectors.HistoryServedSuccess, nil)
			insertHistory(t, s, other, 2, hashB, status, nil)
			if r := pollOf(t, s, c, other); r.TargetSHA256 != nil {
				t.Fatalf("a %s latest: TargetSHA256 = %s; want nil", status, *r.TargetSHA256)
			}
		}
		none := enroll(t, s, c, "edge-none", Now)
		insertHistory(t, s, none, 1, hashB, collectors.HistoryRolledBack, nil)
		if r := pollOf(t, s, c, none); r.TargetSHA256 != nil {
			t.Fatalf("no target: TargetSHA256 = %s; want nil", *r.TargetSHA256)
		}
		if r := pollOf(t, s, c, enroll(t, s, c, "edge-empty", Now)); r.TargetSHA256 != nil {
			t.Fatalf("no rows: TargetSHA256 = %s; want nil", *r.TargetSHA256)
		}
		// A poll that doesn't read targets (supervisor_rollback) leaves it nil.
		r, err := s.Collectors.Poll(ctx, collectors.PollRequest{OrganizationID: rolled.OrganizationID, FleetID: c.Fleet.ID,
			InstanceUID: rolled.InstanceUID, TokenID: c.RotateTokenID, At: Now, ReadsTargets: false})
		if err != nil || !r.Found || r.TargetSHA256 != nil {
			t.Fatalf("ReadsTargets false: TargetSHA256 = %v, %v; want nil", r.TargetSHA256, err)
		}
	})
}

// Inserting n+1 over a latest row still offered makes that row superseded
// in the same statement; a row with an outcome (failed, rolled_back,
// served_success) keeps it, and so does one the same report sets.
func TestANewVersionSupersedesAnOfferedLatestRow(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		later := Now.Add(time.Minute)
		for i, tc := range []struct {
			status collectors.HistoryStatus
			want   collectors.HistoryStatus
		}{
			{collectors.HistoryOffered, collectors.HistorySuperseded},
			{collectors.HistoryFailed, collectors.HistoryFailed},
			{collectors.HistoryRolledBack, collectors.HistoryRolledBack},
			{collectors.HistoryServedSuccess, collectors.HistoryServedSuccess},
		} {
			got := enroll(t, s, c, "edge-"+string(rune('a'+i)), Now)
			insertHistory(t, s, got, 1, hashA, tc.status, nil)
			if written, err := s.Collectors.Report(ctx, historyReport(got, insertWrite(1, hashB, later, nil))); err != nil || !written {
				t.Fatalf("%s: Report = %v, %v", tc.status, written, err)
			}
			rows := history(t, s, got)
			changedAt := microsecond(Now)
			if tc.want != tc.status {
				changedAt = microsecond(later)
			}
			if len(rows) != 2 || rows[0].Status != tc.want || !rows[0].ChangedAt.Equal(changedAt) ||
				rows[1].Version != 2 || rows[1].Status != collectors.HistoryOffered {
				t.Fatalf("%s: history = %+v; want version 1 %s, changed at %v, and version 2 offered", tc.status, rows, tc.want, changedAt)
			}
		}

		// The same report setting the offered row's status (a FAILED that
		// goes on to a new version): its status, not superseded.
		got := enroll(t, s, c, "edge-set", Now)
		insertHistory(t, s, got, 1, hashA, collectors.HistoryOffered, &Now)
		w := insertWrite(1, hashB, later, nil)
		w.Version, w.SetStatus = 1, Ptr(collectors.HistoryFailed)
		if _, err := s.Collectors.Report(ctx, historyReport(got, w)); err != nil {
			t.Fatal(err)
		}
		if rows := history(t, s, got); len(rows) != 2 || rows[0].Status != collectors.HistoryFailed || rows[1].Status != collectors.HistoryOffered {
			t.Fatalf("history = %+v; want version 1 failed and version 2 offered", rows)
		}
	})
}

// An insert writes After+1 with its hash, status, pushed_at and the
// write's time, and its recipe once per hash (the first one kept); a
// report of only a history write runs. Values nil store {}.
func TestReportInsertsTheNextVersionWithItsRecipe(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		if written, err := s.Collectors.Report(ctx, historyReport(got, insertWrite(0, hashA, Now, map[string]string{"x": "1"}))); err != nil || !written {
			t.Fatalf("the first insert: Report = %v, %v", written, err)
		}
		at := microsecond(Now)
		want := []historyRow{{Version: 1, SHA256: hashA, Status: collectors.HistoryOffered, PushedAt: &at, CreatedAt: at, ChangedAt: at}}
		if rows := history(t, s, got); !reflect.DeepEqual(rows, want) {
			t.Fatalf("history = %+v; want %+v", rows, want)
		}
		if n, publication, values := recipes(t, s, OrgA, hashA); n != 1 || *publication != PubA || *values != `{"x": "1"}` {
			t.Fatalf("recipe = %d, %v, %v; want one of PubA with x=1", n, publication, values)
		}

		later := Now.Add(time.Minute)
		if _, err := s.Collectors.Report(ctx, historyReport(got, insertWrite(1, hashA, later, map[string]string{"x": "2"}))); err != nil {
			t.Fatal(err)
		}
		if rows := history(t, s, got); len(rows) != 2 || rows[1].Version != 2 || rows[1].SHA256 != hashA ||
			!rows[1].CreatedAt.Equal(microsecond(later)) {
			t.Fatalf("history = %+v; want version 2 of the same hash", rows)
		}
		if n, _, values := recipes(t, s, OrgA, hashA); n != 1 || *values != `{"x": "1"}` {
			t.Fatalf("recipe = %d, %v; want the first one kept", n, values)
		}

		w := insertWrite(2, hashB, later, nil)
		w.Insert.Status, w.Insert.PushedAt = collectors.HistoryServedSuccess, nil
		if _, err := s.Collectors.Report(ctx, historyReport(got, w)); err != nil {
			t.Fatal(err)
		}
		if rows := history(t, s, got); len(rows) != 3 || rows[2].Status != collectors.HistoryServedSuccess || rows[2].PushedAt != nil {
			t.Fatalf("history = %+v; want version 3 served_success, never pushed", rows)
		}
		if n, _, values := recipes(t, s, OrgA, hashB); n != 1 || *values != `{}` {
			t.Fatalf("recipe of nil values = %d, %v; want {}", n, values)
		}

		// A recipe of another organization's publication.
		before := s.Dump(t, OrgA)
		w = insertWrite(3, hashC, later, nil)
		w.Insert.Recipe.PublicationID = PubB
		if _, err := s.Collectors.Report(ctx, historyReport(got, w)); !errors.Is(err, collectors.ErrPublicationNotFound) {
			t.Fatalf("a recipe of PubB: %v; want ErrPublicationNotFound", err)
		}
		s.Unchanged(t, "a recipe of another organization's publication", OrgA, before)
	})
}

// Report refuses a history write it can't store, writing nothing.
func TestReportRefusesAnInvalidHistoryWrite(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		before := s.Dump(t, OrgA)
		for name, change := range map[string]func(w *collectors.HistoryWrite){
			"after < 0":          func(w *collectors.HistoryWrite) { w.Insert.After = -1 },
			"insert status":      func(w *collectors.HistoryWrite) { w.Insert.Status = "pending" },
			"insert sha256":      func(w *collectors.HistoryWrite) { w.Insert.SHA256 = "AB" },
			"recipe publication": func(w *collectors.HistoryWrite) { w.Insert.Recipe.PublicationID = uuid.Nil },
			"recipe values":      func(w *collectors.HistoryWrite) { w.Insert.Recipe.Values = map[string]string{"x": "\x00"} },
			"no time":            func(w *collectors.HistoryWrite) { w.At = time.Time{} },
			"set status":         func(w *collectors.HistoryWrite) { w.Version, w.SetStatus = 1, Ptr(collectors.HistoryStatus("pending")) },
			"version < 1":        func(w *collectors.HistoryWrite) { w.Version, w.SetStatus = 0, Ptr(collectors.HistoryFailed) },
		} {
			w := insertWrite(0, hashA, Now, nil)
			change(&w)
			if _, err := s.Collectors.Report(ctx, historyReport(got, w)); !errors.Is(err, collectors.ErrInvalid) {
				t.Fatalf("%s: Report = %v; want ErrInvalid", name, err)
			}
		}
		s.Unchanged(t, "an invalid history write", OrgA, before)
	})
}

// SetStatus and PushedAt change only the named version, changed_at with
// them; a write changing nothing writes nothing. Another fleet's
// collector's history is never written.
func TestReportSetsStatusAndPushedAtOnTheNamedVersion(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		insertHistory(t, s, got, 1, hashA, collectors.HistoryServedSuccess, &Now)
		insertHistory(t, s, got, 2, hashB, collectors.HistoryOffered, nil)
		t1 := Now.Add(time.Minute)
		if written, err := s.Collectors.Report(ctx, historyReport(got, collectors.HistoryWrite{Version: 2,
			SetStatus: Ptr(collectors.HistoryFailed), At: t1})); err != nil || !written {
			t.Fatalf("SetStatus: Report = %v, %v", written, err)
		}
		rows := history(t, s, got)
		if rows[0].Status != collectors.HistoryServedSuccess || !rows[0].ChangedAt.Equal(microsecond(Now)) ||
			rows[1].Status != collectors.HistoryFailed || rows[1].PushedAt != nil || !rows[1].ChangedAt.Equal(microsecond(t1)) {
			t.Fatalf("history = %+v; want version 2 failed at t1, version 1 unchanged", rows)
		}

		t2 := Now.Add(2 * time.Minute)
		effective := &collectors.Effective{SHA256: hashB, Status: collectors.StatusFailed, At: t2}
		r := historyReport(got, collectors.HistoryWrite{Version: 2, PushedAt: &t2, At: t2})
		r.Effective = effective
		if written, err := s.Collectors.Report(ctx, r); err != nil || !written {
			t.Fatalf("PushedAt: Report = %v, %v", written, err)
		}
		rows = history(t, s, got)
		if rows[1].Status != collectors.HistoryFailed || rows[1].PushedAt == nil || !rows[1].PushedAt.Equal(microsecond(t2)) ||
			!rows[1].ChangedAt.Equal(microsecond(t2)) || !rows[0].ChangedAt.Equal(microsecond(Now)) {
			t.Fatalf("history = %+v; want version 2 pushed at t2", rows)
		}
		if l := get(t, s, got); l.Collector.EffectiveSHA256 == nil || *l.Collector.EffectiveSHA256 != hashB {
			t.Fatalf("collector = %+v; want the same report's Effective written", l.Collector)
		}

		// The same write again: nothing changes.
		r.Effective = nil
		r.History.At = Now.Add(3 * time.Minute)
		if written, err := s.Collectors.Report(ctx, r); err != nil || written {
			t.Fatalf("the same write again: Report = %v, %v; want nothing written", written, err)
		}
		if again := history(t, s, got); !reflect.DeepEqual(again, rows) {
			t.Fatalf("history = %+v; want unchanged %+v", again, rows)
		}

		// Another fleet's collector, named with this fleet.
		theirs := s.CreateFleet(t, OrgA, "edge-dev", fleets.TypeServer)
		foreign := enroll(t, s, theirs, "edge-02", Now)
		insertHistory(t, s, foreign, 1, hashA, collectors.HistoryOffered, nil)
		before := s.Dump(t, OrgA)
		r = collectors.Report{OrganizationID: OrgA, FleetID: c.Fleet.ID, CollectorID: foreign.ID, History: &collectors.HistoryWrite{
			Version: 1, SetStatus: Ptr(collectors.HistoryFailed), At: t2, Insert: insertWrite(1, hashB, t2, nil).Insert}}
		if written, err := s.Collectors.Report(ctx, r); err != nil || written {
			t.Fatalf("another fleet's collector: Report = %v, %v; want nothing written", written, err)
		}
		s.Unchanged(t, "a history write to another fleet's collector", OrgA, before)
	})
}

// An insert of a version another writer took is ErrHistoryConflict, and
// the rest of the report is still written: the store runs it again without
// its history write, which it drops whole.
func TestAHistoryConflictStillWritesTheReport(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		insertHistory(t, s, got, 1, hashA, collectors.HistoryOffered, nil)
		before := history(t, s, got)
		w := insertWrite(0, hashB, Now, nil)
		w.Version, w.PushedAt = 1, &Now
		r := historyReport(got, w)
		r.Effective = &collectors.Effective{SHA256: hashA, Status: collectors.StatusApplied, At: Now}
		if _, err := s.Collectors.Report(ctx, r); !errors.Is(err, collectors.ErrHistoryConflict) {
			t.Fatalf("Report = %v; want ErrHistoryConflict", err)
		}
		if l := get(t, s, got); l.Collector.EffectiveSHA256 == nil || *l.Collector.EffectiveSHA256 != hashA ||
			l.Collector.EffectiveStatus == nil || *l.Collector.EffectiveStatus != collectors.StatusApplied {
			t.Fatalf("collector = %+v; want the report's Effective written", l.Collector)
		}
		if after := history(t, s, got); !reflect.DeepEqual(after, before) {
			t.Fatalf("history = %+v; want unchanged %+v", after, before)
		}
		if n, _, _ := recipes(t, s, OrgA, hashB); n != 0 {
			t.Fatalf("%d recipes of the conflicting insert; want none", n)
		}
		// A conflict with nothing else to write.
		if _, err := s.Collectors.Report(ctx, historyReport(got, insertWrite(0, hashB, Now, nil))); !errors.Is(err, collectors.ErrHistoryConflict) {
			t.Fatalf("Report = %v; want ErrHistoryConflict", err)
		}
	})
}

// The rollback target is the newest served_success row before the given
// version whose recipe exists, with that recipe; none is ErrNoTarget.
func TestTheRollbackTargetIsTheNewestServedSuccessBeforeWithARecipe(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		pushed := Now.Add(-time.Hour)
		insertHistory(t, s, got, 1, hashA, collectors.HistoryServedSuccess, &pushed)
		insertRecipe(t, s, OrgA, PubA, hashA, `{"x": "1", "y": "é"}`)
		insertHistory(t, s, got, 2, hashB, collectors.HistoryRolledBack, nil)
		insertRecipe(t, s, OrgA, PubA, hashB, `{}`)
		insertHistory(t, s, got, 3, hashC, collectors.HistoryServedSuccess, nil) // its recipe deleted
		insertHistory(t, s, got, 4, hashD, collectors.HistoryOffered, nil)
		target, err := s.Collectors.RollbackTarget(ctx, OrgA, got.ID, 4)
		want := collectors.RollbackTarget{
			HistoryRow: collectors.HistoryRow{Version: 1, SHA256: hashA, Status: collectors.HistoryServedSuccess, PushedAt: Ptr(microsecond(pushed))},
			Recipe:     collectors.Recipe{PublicationID: PubA, Values: map[string]string{"x": "1", "y": "é"}},
		}
		if err != nil || !reflect.DeepEqual(target, want) {
			t.Fatalf("RollbackTarget(before 4) = %+v, %v; want %+v", target, err, want)
		}
		for _, tc := range []struct {
			org, collector uuid.UUID
			before         int
		}{{OrgA, got.ID, 1}, {OrgB, got.ID, 4}, {OrgA, uuid.New(), 4}} {
			if target, err := s.Collectors.RollbackTarget(ctx, tc.org, tc.collector, tc.before); !errors.Is(err, collectors.ErrNoTarget) {
				t.Fatalf("RollbackTarget(%+v) = %+v, %v; want ErrNoTarget", tc, target, err)
			}
		}

		// A recipe stored from nil values reads back as an empty map.
		empty := enroll(t, s, c, "edge-02", Now)
		w := insertWrite(0, hashD, Now, nil)
		w.Insert.Status = collectors.HistoryServedSuccess
		if _, err := s.Collectors.Report(ctx, historyReport(empty, w)); err != nil {
			t.Fatal(err)
		}
		target, err = s.Collectors.RollbackTarget(ctx, OrgA, empty.ID, 2)
		if err != nil || target.Version != 1 || target.Recipe.Values == nil || len(target.Recipe.Values) != 0 {
			t.Fatalf("RollbackTarget = %+v, %v; want version 1 with empty, non-nil values", target, err)
		}
	})
}

// Retry inserts version n+1 of the latest row's hash, offered and never
// pushed, when the latest row is rolled_back or failed; otherwise
// ErrNotRetryable, and ErrNotFound for a collector the fleet doesn't hold.
func TestRetryInsertsTheLatestHashAsOffered(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		if _, err := s.Collectors.Retry(ctx, OrgA, c.Fleet.ID, got.ID, Now); !errors.Is(err, collectors.ErrNotRetryable) {
			t.Fatalf("Retry without rows = %v; want ErrNotRetryable", err)
		}
		insertHistory(t, s, got, 1, hashA, collectors.HistoryServedSuccess, &Now)
		if _, err := s.Collectors.Retry(ctx, OrgA, c.Fleet.ID, got.ID, Now); !errors.Is(err, collectors.ErrNotRetryable) {
			t.Fatalf("Retry of served_success = %v; want ErrNotRetryable", err)
		}
		insertHistory(t, s, got, 2, hashB, collectors.HistoryRolledBack, &Now)
		t1 := Now.Add(time.Minute)
		row, err := s.Collectors.Retry(ctx, OrgA, c.Fleet.ID, got.ID, t1)
		want := collectors.HistoryRow{Version: 3, SHA256: hashB, Status: collectors.HistoryOffered}
		if err != nil || !reflect.DeepEqual(row, want) {
			t.Fatalf("Retry of rolled_back = %+v, %v; want %+v", row, err, want)
		}
		if rows := history(t, s, got); len(rows) != 3 || !rows[2].CreatedAt.Equal(microsecond(t1)) || !rows[2].ChangedAt.Equal(microsecond(t1)) ||
			rows[2].PushedAt != nil || rows[1].Status != collectors.HistoryRolledBack {
			t.Fatalf("history = %+v; want version 3 offered at t1", rows)
		}
		if _, err := s.Collectors.Retry(ctx, OrgA, c.Fleet.ID, got.ID, t1); !errors.Is(err, collectors.ErrNotRetryable) {
			t.Fatalf("Retry of offered = %v; want ErrNotRetryable", err)
		}
		if _, err := s.Collectors.Report(ctx, historyReport(got, collectors.HistoryWrite{Version: 3,
			SetStatus: Ptr(collectors.HistoryFailed), At: t1})); err != nil {
			t.Fatal(err)
		}
		row, err = s.Collectors.Retry(ctx, OrgA, c.Fleet.ID, got.ID, t1)
		if want := (collectors.HistoryRow{Version: 4, SHA256: hashB, Status: collectors.HistoryOffered}); err != nil || !reflect.DeepEqual(row, want) {
			t.Fatalf("Retry of failed = %+v, %v; want %+v", row, err, want)
		}

		// Another fleet's collector, another organization's, none.
		theirs := s.CreateFleet(t, OrgA, "edge-dev", fleets.TypeServer)
		foreign := enroll(t, s, theirs, "edge-02", Now)
		insertHistory(t, s, foreign, 1, hashA, collectors.HistoryRolledBack, nil)
		before := s.Dump(t, OrgA)
		for _, tc := range []struct{ org, fleet, collector uuid.UUID }{
			{OrgA, c.Fleet.ID, foreign.ID}, {OrgB, theirs.Fleet.ID, foreign.ID}, {OrgA, theirs.Fleet.ID, uuid.New()},
		} {
			if _, err := s.Collectors.Retry(ctx, tc.org, tc.fleet, tc.collector, t1); !errors.Is(err, collectors.ErrNotFound) {
				t.Fatalf("Retry(%+v) = %v; want ErrNotFound", tc, err)
			}
		}
		s.Unchanged(t, "a Retry of a collector the fleet doesn't hold", OrgA, before)
	})
}

// A Retry whose next version another writer takes while it inserts runs
// again, and reads the winner's row: not retryable.
func TestARetryRacingAnInsertOfItsVersionRunsAgain(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		insertHistory(t, s, got, 1, hashA, collectors.HistoryRolledBack, &Now)
		tx, err := s.Databases.Runtime.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			insert into opamp_server.config_hist (organization_id, collector_instance_id, version, config_hash,
			  status, pushed_at, created_at, changed_at)
			values ($1, $2, 2, $3, 'offered', null, $4, $4)`, OrgA, got.ID, hashB, Now); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := s.Collectors.Retry(ctx, OrgA, c.Fleet.ID, got.ID, Now)
			done <- err
		}()
		s.WaitForLockWaiters(t, 1)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, collectors.ErrNotRetryable) {
			t.Fatalf("the racing Retry = %v; want ErrNotRetryable", err)
		}
		if rows := history(t, s, got); len(rows) != 2 || rows[1].SHA256 != hashB {
			t.Fatalf("history = %+v; want the winner's version 2 only", rows)
		}
	})
}

// The history keeps its times to the microsecond, finer than the rest of
// the store: pushed_at, created_at and changed_at read back as written.
func TestHistoryTimesKeepMicroseconds(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		got := enroll(t, s, c, "edge-01", Now)
		at := Now.Add(time.Microsecond) // 09:30:00.123457789
		if _, err := s.Collectors.Report(ctx, historyReport(got, insertWrite(0, hashA, at, nil))); err != nil {
			t.Fatal(err)
		}
		want := microsecond(at)
		if want.Equal(Millisecond(at)) {
			t.Fatal("the fixture's time is whole milliseconds")
		}
		r := pollOf(t, s, c, got)
		if r.LastOffered == nil || r.LastOffered.PushedAt == nil || !r.LastOffered.PushedAt.Equal(want) {
			t.Fatalf("LastOffered = %+v; want pushed at %v", r.LastOffered, want)
		}
		rows := history(t, s, got)
		if !rows[0].CreatedAt.Equal(want) || !rows[0].ChangedAt.Equal(want) {
			t.Fatalf("history = %+v; want created and changed at %v", rows, want)
		}
		pushed := at.Add(time.Minute + 3*time.Microsecond)
		if _, err := s.Collectors.Report(ctx, historyReport(got, collectors.HistoryWrite{Version: 1, PushedAt: &pushed, At: pushed})); err != nil {
			t.Fatal(err)
		}
		if rows := history(t, s, got); !rows[0].PushedAt.Equal(microsecond(pushed)) || !rows[0].ChangedAt.Equal(microsecond(pushed)) {
			t.Fatalf("history = %+v; want pushed and changed at %v", rows, microsecond(pushed))
		}
	})
}

// What a collector runs names its published version: the served pointer's
// when it runs the served bytes, else the recipe's of the hash it runs (a
// rollback's target); none for a hash with no recipe, or nothing reported.
// Get and List read the same.
func TestTheRunningVersionIsTheServedOneElseTheRecipes(t *testing.T) {
	Each(t, testDatabase, func(t *testing.T, s *Stores) {
		c := s.CreateFleet(t, OrgA, "edge-prod", fleets.TypeServer)
		bad := publish(t, s, OrgA, "bad: config\n")
		served := collectors.Ref{Source: collectors.SourcePublication, ID: bad}
		// hashA's first recipe is PubA's; bad served the same bytes later.
		insertRecipe(t, s, OrgA, PubA, hashA, `{}`)
		insertRecipe(t, s, OrgA, bad, hashB, `{}`)
		report := func(got collectors.Collector, servedSHA string, effective *collectors.Effective) {
			t.Helper()
			if _, err := s.Collectors.Report(ctx, collectors.Report{OrganizationID: OrgA, FleetID: c.Fleet.ID, CollectorID: got.ID,
				Served: &collectors.Served{Ref: served, SHA256: servedSHA, At: Now}, Effective: effective}); err != nil {
				t.Fatal(err)
			}
		}
		applied := func(sha string) *collectors.Effective {
			return &collectors.Effective{SHA256: sha, Status: collectors.StatusApplied, At: Now.Add(time.Second)}
		}
		inSync := enroll(t, s, c, "in-sync", Now)
		report(inSync, hashA, applied(hashA))
		rolledBack := enroll(t, s, c, "rolled-back", Now)
		report(rolledBack, hashB, applied(hashA))
		unknown := enroll(t, s, c, "unknown", Now)
		report(unknown, hashB, applied(hashC))
		silent := enroll(t, s, c, "silent", Now)
		report(silent, hashB, nil)

		seeded := collectors.Running{PublicationID: PubA, ConfigurationName: "payments-gateway", VersionNumber: 3}
		badOne := collectors.Running{PublicationID: bad, ConfigurationName: "edge", VersionNumber: 1}
		want := map[string]*collectors.Running{"in-sync": &badOne, "rolled-back": &seeded, "unknown": nil, "silent": nil}
		same := func(got, want *collectors.Running) bool {
			if got == nil || want == nil {
				return got == want
			}
			return got.PublicationID == want.PublicationID && got.ConfigurationName == want.ConfigurationName &&
				got.VersionNumber == want.VersionNumber && got.ConfigurationID != uuid.Nil && got.VersionID != uuid.Nil &&
				got.VersionLabel == nil
		}
		for _, got := range []collectors.Collector{inSync, rolledBack, unknown, silent} {
			if l := get(t, s, got); !same(l.Running, want[got.Name]) {
				t.Errorf("Get(%s).Running = %+v; want %+v", got.Name, l.Running, want[got.Name])
			}
		}
		page, err := s.Collectors.List(ctx, OrgA, c.Fleet.ID, collectors.ListOptions{Sort: collectors.SortName, Order: collectors.Ascending, Limit: 10})
		if err != nil || len(page.Collectors) != 4 {
			t.Fatalf("List = %d collectors, %v", len(page.Collectors), err)
		}
		for _, l := range page.Collectors {
			if !same(l.Running, want[l.Name]) {
				t.Errorf("List(%s).Running = %+v; want %+v", l.Name, l.Running, want[l.Name])
			}
		}
	})
}
