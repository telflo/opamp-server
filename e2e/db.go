//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// DB is the Postgres superuser's connection to the server's database: the
// tests read what the API doesn't show (config_hist) and, where a scenario
// says so, edit it.
type DB struct{ conn *pgx.Conn }

// OpenDB connects with the superuser's URL.
func OpenDB(ctx context.Context, url string) (*DB, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, err
	}
	return &DB{conn: conn}, nil
}

// Close closes the connection.
func (d *DB) Close(ctx context.Context) { d.conn.Close(ctx) }

// HistRow is a config_hist row.
type HistRow struct {
	Version   int
	Hash      string
	Status    string
	PushedAt  *time.Time
	ChangedAt time.Time
}

// History is the collector's config_hist, oldest first.
func (d *DB) History(ctx context.Context, collectorID string) ([]HistRow, error) {
	rows, err := d.conn.Query(ctx, `
		select version, config_hash, status, pushed_at, changed_at
		from opamp_server.config_hist
		where collector_instance_id = $1
		order by version`, collectorID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (HistRow, error) {
		var h HistRow
		return h, r.Scan(&h.Version, &h.Hash, &h.Status, &h.PushedAt, &h.ChangedAt)
	})
}

// FormatHistory prints rows as a small table, hashes shortened to 12, names
// given for known hashes.
func FormatHistory(rows []HistRow, names map[string]string) string {
	if len(rows) == 0 {
		return "config_hist: no rows"
	}
	var b strings.Builder
	b.WriteString("config_hist:  version  config       status          pushed_at (UTC)  changed_at (UTC)\n")
	for _, r := range rows {
		pushed := "-"
		if r.PushedAt != nil {
			pushed = r.PushedAt.UTC().Format("15:04:05.000")
		}
		fmt.Fprintf(&b, "              v%-7d %-12s %-15s %-16s %s\n", r.Version,
			nameOf(r.Hash, names), r.Status, pushed, r.ChangedAt.UTC().Format("15:04:05.000"))
	}
	return strings.TrimRight(b.String(), "\n")
}

func nameOf(hash string, names map[string]string) string {
	if n, ok := names[hash]; ok {
		return n + " " + hash[:6]
	}
	return hash[:12]
}

// ReofferUnpushed sets the collector's history row version back to offered
// with no pushed_at: the server's own state for a row not yet pushed (a
// retry's), so the next poll pushes it again (#16 in either diagram). Only a
// test that says so in its narration uses it.
func (d *DB) ReofferUnpushed(ctx context.Context, collectorID string, version int) error {
	tag, err := d.conn.Exec(ctx, `
		update opamp_server.config_hist
		   set status = 'offered', pushed_at = null
		 where collector_instance_id = $1 and version = $2`, collectorID, version)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("updated %d rows, want 1", tag.RowsAffected())
	}
	return nil
}

// SetStoredStatus overwrites the collector's stored status (what the poll
// reads when a message carries none): hash, status (applied, applying or
// failed) and when it was recorded. It stands in for a status the server
// never received. Only a test that says so in its narration uses it.
func (d *DB) SetStoredStatus(ctx context.Context, collectorID, hash, status string, at time.Time) error {
	tag, err := d.conn.Exec(ctx, `
		update opamp_server.collector_instances
		   set effective_sha256 = $2, effective_status = $3, effective_error = null, effective_at = $4
		 where id = $1`, collectorID, hash, status, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("updated %d collectors, want 1", tag.RowsAffected())
	}
	return nil
}

// FullStateRequestedAt is when the server last asked the collector for its
// full state, or nil.
func (d *DB) FullStateRequestedAt(ctx context.Context, collectorID string) (*time.Time, error) {
	var at *time.Time
	err := d.conn.QueryRow(ctx, `select full_state_requested_at from opamp_server.collector_instances where id = $1`, collectorID).Scan(&at)
	return at, err
}

// ClearFullStateRequest forgets when the server last asked the collector
// for its full state, so a full-state ask it would hold back (at most one
// every FullStateInterval) is due on the next poll. Only a test that says so
// in its narration uses it.
func (d *DB) ClearFullStateRequest(ctx context.Context, collectorID string) error {
	_, err := d.conn.Exec(ctx, `update opamp_server.collector_instances set full_state_requested_at = null where id = $1`, collectorID)
	return err
}

// DeleteHistory deletes the collector's config_hist: the state of a
// collector that ran its configuration before 0.4.0 added the history. Only
// a test that says so in its narration uses it.
func (d *DB) DeleteHistory(ctx context.Context, collectorID string) error {
	_, err := d.conn.Exec(ctx, `delete from opamp_server.config_hist where collector_instance_id = $1`, collectorID)
	return err
}
