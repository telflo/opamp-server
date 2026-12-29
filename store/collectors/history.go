package collectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/telflo/opamp-server/telemetry"
)

// A collector's config history (opamp_server.config_hist) and the recipes
// that rebuild a past config (opamp_server.rendered_configs). The poll
// reads the latest row (PollResult.LastOffered) and writes with its report
// (Report.History); RollbackTarget and Retry are statements of their own.
//
// The history keeps its times to the microsecond (HistoryPrecision), finer
// than the rest of the store: a report counts for a row only when recorded
// strictly after its pushed_at.

// HistoryPrecision is the precision the history keeps its times at:
// pushed_at, created_at and changed_at.
const HistoryPrecision = time.Microsecond

// HistoryStatus is a history row's status.
type HistoryStatus string

// The history's statuses.
const (
	HistoryOffered       HistoryStatus = "offered"
	HistoryServedSuccess HistoryStatus = "served_success"
	HistoryRolledBack    HistoryStatus = "rolled_back"
	HistoryFailed        HistoryStatus = "failed"
	HistorySuperseded    HistoryStatus = "superseded" // set by the store when n+1 is inserted over an offered row
)

// Valid reports whether s is one of the five statuses.
func (s HistoryStatus) Valid() bool {
	switch s {
	case HistoryOffered, HistoryServedSuccess, HistoryRolledBack, HistoryFailed, HistorySuperseded:
		return true
	}
	return false
}

// HistoryRow is one row of a collector's history.
type HistoryRow struct {
	Version int
	SHA256  string
	Status  HistoryStatus
	// PushedAt is when the server last pushed it, nil for never; UTC, to
	// the microsecond.
	PushedAt *time.Time
}

// Recipe is how a config's bytes are rebuilt: the published version it was
// rendered from and the variable values it was rendered with.
type Recipe struct {
	PublicationID uuid.UUID
	// Values are only the names the text references; read back empty, never
	// nil, and stored as {} when nil or empty.
	Values map[string]string
}

// RollbackTarget is a row a failed config rolls back to, with its recipe.
type RollbackTarget struct {
	HistoryRow
	Recipe Recipe
}

// HistoryWrite is a poll's writes to the collector's history; it rides
// Report's statement.
type HistoryWrite struct {
	// Version is the row SetStatus and PushedAt apply to (the latest the
	// poll read); unused without them.
	Version   int
	SetStatus *HistoryStatus
	PushedAt  *time.Time
	// Insert inserts the next version; the row After names, when still
	// offered after SetStatus, becomes superseded in the same statement.
	Insert *HistoryInsert
	// At is the poll's now: created_at of an inserted row and changed_at of
	// every row written.
	At time.Time
}

// HistoryInsert is a new version and its recipe.
type HistoryInsert struct {
	// After is the latest version the poll read, 0 for none. The row is
	// After+1; another writer's row of that version is ErrHistoryConflict.
	After    int
	SHA256   string
	Status   HistoryStatus
	PushedAt *time.Time
	// Recipe is stored for the hash unless the organization already holds
	// one (the first one kept).
	Recipe Recipe
}

var (
	// ErrHistoryConflict is Report's answer when another writer took the
	// history's next version: the rest of the report is written, the
	// history write is not.
	ErrHistoryConflict = errors.New("collectors: another writer took the history's next version")
	// ErrNoTarget is RollbackTarget's answer when there is none.
	ErrNoTarget = errors.New("collectors: no rollback target")
	// ErrNotRetryable is Retry's answer when the latest row isn't
	// rolled_back or failed (or there is none).
	ErrNotRetryable = errors.New("collectors: the latest history row is neither rolled_back nor failed")
)

// historyAt is t as the history keeps it: UTC, at HistoryPrecision.
func historyAt(t time.Time) time.Time {
	return t.UTC().Truncate(HistoryPrecision)
}

// historyAtOrNil is historyAt of *t, or nil.
func historyAtOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := historyAt(*t)
	return &v
}

// empty reports whether the write writes nothing.
func (h HistoryWrite) empty() bool {
	return h.SetStatus == nil && h.PushedAt == nil && h.Insert == nil
}

// validate checks a history write.
func (h HistoryWrite) validate() error {
	switch {
	case h.empty():
		return nil
	case h.At.IsZero():
		return invalid("history time")
	case (h.SetStatus != nil || h.PushedAt != nil) && h.Version < 1:
		return invalid("history version")
	case h.SetStatus != nil && !h.SetStatus.Valid():
		return invalid("history status")
	}
	if i := h.Insert; i != nil {
		switch {
		case i.After < 0:
			return invalid("history insert after")
		case !ValidSHA256(i.SHA256):
			return invalid("history insert sha256")
		case !i.Status.Valid():
			return invalid("history insert status")
		case i.Recipe.PublicationID == uuid.Nil:
			return invalid("recipe publication")
		case !validValues(i.Recipe.Values):
			return invalid("recipe values")
		}
	}
	return nil
}

// validValues reports whether values are what jsonb takes: valid UTF-8
// without NUL.
func validValues(values map[string]string) bool {
	for k, v := range values {
		for _, s := range []string{k, v} {
			if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
				return false
			}
		}
	}
	return true
}

// encodedValues is the recipe's values as the JSON object stored: {} for
// nil.
func (r Recipe) encodedValues() (string, error) {
	if len(r.Values) == 0 {
		return "{}", nil
	}
	encoded, err := json.Marshal(r.Values)
	return string(encoded), err
}

// scanHistoryRow reads a row's version, hash, status and pushed_at, then
// the trailing values.
func scanHistoryRow(row pgx.Row, trailing ...any) (HistoryRow, error) {
	var (
		h      HistoryRow
		status string
	)
	if err := row.Scan(append([]any{&h.Version, &h.SHA256, &status, &h.PushedAt}, trailing...)...); err != nil {
		return HistoryRow{}, err
	}
	h.Status = HistoryStatus(status)
	if h.PushedAt != nil {
		*h.PushedAt = h.PushedAt.UTC()
	}
	return h, nil
}

// latestScan reads the poll's latest row, every column null for none.
type latestScan struct {
	version  *int
	sha256   *string
	status   *string
	pushedAt *time.Time
}

func (l *latestScan) dest() []any {
	return []any{&l.version, &l.sha256, &l.status, &l.pushedAt}
}

func (l *latestScan) result() *HistoryRow {
	if l.version == nil || l.sha256 == nil || l.status == nil {
		return nil
	}
	h := &HistoryRow{Version: *l.version, SHA256: *l.sha256, Status: HistoryStatus(*l.status), PushedAt: l.pushedAt}
	if h.PushedAt != nil {
		*h.PushedAt = h.PushedAt.UTC()
	}
	return h
}

// rollbackTargetStatement is the newest served_success row before $3 whose
// recipe exists, by the primary key backwards.
//
//	$1 organization, $2 collector, $3 before
const rollbackTargetStatement = `
	select h.version, h.config_hash, h.status, h.pushed_at, r.publication_id, r."values"::text
	  from opamp_server.config_hist h
	  join opamp_server.rendered_configs r
	    on r.organization_id = h.organization_id and r.config_hash = h.config_hash
	 where h.organization_id = $1 and h.collector_instance_id = $2
	   and h.version < $3 and h.status = 'served_success'
	 order by h.version desc
	 limit 1`

// RollbackTarget answers the collector's newest served_success row before
// version before whose recipe exists, with its recipe. ErrNoTarget.
func (s *Postgres) RollbackTarget(ctx context.Context, organizationID, collectorID uuid.UUID, before int) (t RollbackTarget, err error) {
	ctx, end := telemetry.StartDBSpan(ctx, "collectors.rollback_target")
	defer func() { end(answerOrFailure(err)) }()
	var values string
	t.HistoryRow, err = scanHistoryRow(s.pool.QueryRow(ctx, rollbackTargetStatement, organizationID, collectorID, before),
		&t.Recipe.PublicationID, &values)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return RollbackTarget{}, ErrNoTarget
	case err != nil:
		return RollbackTarget{}, fmt.Errorf("collectors: rollback target: %w", err)
	}
	t.Recipe.Values = map[string]string{}
	if err := json.Unmarshal([]byte(values), &t.Recipe.Values); err != nil {
		return RollbackTarget{}, errors.New("collectors: rollback target: a stored recipe's values don't read back")
	}
	return t, nil
}

// retryStatement inserts the next version of the latest row's hash,
// offered and never pushed, when the fleet holds the collector and its
// latest row is rolled_back or failed; it inserts nothing otherwise. A
// racing writer of the same version makes it a unique violation.
//
//	$1 organization, $2 fleet, $3 collector, $4 now
const retryStatement = `
	with latest as (
	  select h.organization_id, h.collector_instance_id, h.version, h.config_hash, h.status
	    from opamp_server.collector_instances c
	    join opamp_server.config_hist h
	      on h.organization_id = c.organization_id and h.collector_instance_id = c.id
	   where c.organization_id = $1 and c.fleet_id = $2 and c.id = $3
	   order by h.version desc
	   limit 1
	)
	insert into opamp_server.config_hist
	  (organization_id, collector_instance_id, version, config_hash, status, pushed_at, created_at, changed_at)
	select l.organization_id, l.collector_instance_id, l.version + 1, l.config_hash, 'offered', null, $4::timestamptz, $4::timestamptz
	  from latest l
	 where l.status in ('rolled_back', 'failed')
	returning version, config_hash, status, pushed_at`

// Retry inserts version n+1 of the fleet's collector's latest row's hash,
// offered, never pushed: the next poll pushes it. ErrNotFound for a
// collector the fleet doesn't hold; ErrNotRetryable when its latest row is
// neither rolled_back nor failed, or it has none. Losing the version to a
// racing writer runs it once more, which reads the winner's row.
func (s *Postgres) Retry(ctx context.Context, organizationID, fleetID, collectorID uuid.UUID, at time.Time) (h HistoryRow, err error) {
	if at.IsZero() {
		return HistoryRow{}, invalid("at")
	}
	ctx, end := telemetry.StartDBSpan(ctx, "collectors.retry")
	defer func() { end(answerOrFailure(err)) }()
	for attempt := 0; ; attempt++ {
		h, err = scanHistoryRow(s.pool.QueryRow(ctx, retryStatement, organizationID, fleetID, collectorID, historyAt(at)))
		if isViolation(err, uniqueViolation, historyPrimaryKey) && attempt == 0 {
			continue
		}
		break
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Nothing inserted: no such collector, or nothing to retry.
		if err := s.collectorExists(ctx, s.pool, organizationID, fleetID, collectorID); err != nil {
			if errors.Is(err, ErrNotFound) {
				return HistoryRow{}, err
			}
			return HistoryRow{}, fmt.Errorf("collectors: retry: %w", err)
		}
		return HistoryRow{}, ErrNotRetryable
	case isViolation(err, foreignKeyViolation, historyCollectorForeignKey):
		// The collector was deleted between the read and the insert's check.
		return HistoryRow{}, ErrNotFound
	case err != nil:
		return HistoryRow{}, fmt.Errorf("collectors: retry: %w", err)
	}
	return h, nil
}
