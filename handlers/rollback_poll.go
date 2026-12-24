package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/telflo/opamp-server/store/collectors"
	"github.com/telflo/opamp-server/store/fleets"
	"github.com/telflo/opamp-server/store/orgvariables"
)

// The poll's config history, as serve runs it for an agent that accepts a
// configuration (telflo-rollback-workflow.drawio,
// supervisor-rollback-workflow.drawio): read the state (readRollback),
// decide (decide, the one place the fleet's mode is switched on), then
// apply the decision in serve, straight-line: the push, the ask, and the
// history write (historyWrite) riding the poll's one Report.

// rollbackState is what a poll decides on: the decide functions' input,
// and the rollback target's rebuilt text when in.Target is set.
type rollbackState struct {
	in     rollbackInput
	target string
}

// readRollback reads the poll's state (telflo-rollback-workflow.drawio #2,
// supervisor-rollback-workflow.drawio #2): the reported hash (running) and
// status, this message's else the stored ones; the latest row, which the
// poll statement read (found.Latest); and the rollback target. Only when
// needsTarget is it read and rebuilt (rollbackTarget); a rolled_back
// latest whose target the collector already reports gets the poll
// statement's hash alone (found.TargetSHA256), which is all the decision
// reads of it then (#13: nothing to push), and none is read. A status this message carries
// is recorded at q.now, compared at the history's precision as pushed_at
// is stored, so a status from the poll that pushed a row never counts for
// it (counts: strictly after).
func (h *AgentHandler) readRollback(ctx context.Context, q *poll, found collectors.PollResult, o observed,
	running, wanted string, fullStateDue bool) (rollbackState, error) {
	c := found.Collector
	in := rollbackInput{
		Reported: running, Latest: found.Latest, Wanted: wanted, FullStateDue: fullStateDue, Now: q.now,
		ReportsStatus: reportsRemoteConfig(q.msg) && c.EffectiveSHA256 != nil,
	}
	switch {
	case o.effective != nil:
		reportAt := q.now.UTC().Truncate(collectors.HistoryPrecision)
		in.Status, in.ReportAt = o.effective.Status, &reportAt
	case c.EffectiveStatus != nil:
		in.Status, in.ReportAt = *c.EffectiveStatus, c.EffectiveAt
	}
	state := rollbackState{in: in}
	if !needsTarget(q.p.FleetConfigRollback, in, found.TargetSHA256) {
		if in.Latest != nil && in.Latest.Status == collectors.HistoryRolledBack &&
			found.TargetSHA256 != nil && *found.TargetSHA256 == running {
			state.in.Target = &collectors.RollbackTarget{HistoryRow: collectors.HistoryRow{SHA256: *found.TargetSHA256}}
		}
		return state, nil
	}
	target, text, err := h.rollbackTarget(ctx, q, c.ID, in.Latest)
	if err != nil {
		return rollbackState{}, err
	}
	state.in.Target, state.target = target, text
	return state, nil
}

// rollbackTarget is the newest served_success row before latest whose
// recipe exists, with its bytes rebuilt from the recipe
// (telflo-rollback-workflow.drawio #6, #13): its publication's YAML filled
// in with the recipe's values. None (nil) when there is no such row, its
// publication was purged since, or the rebuilt bytes aren't the row's
// hash (or would be over orgvariables.MaxRenderedBytes): such a target is
// never pushed, and the poll logs it with versions and short hashes only.
// The YAML is read from the store by publication: the YAML cache is keyed
// by the YAML's hash, which the recipe doesn't hold.
func (h *AgentHandler) rollbackTarget(ctx context.Context, q *poll, collectorID uuid.UUID,
	latest *collectors.HistoryRow) (*collectors.RollbackTarget, string, error) {
	target, err := h.collectors.RollbackTarget(ctx, q.p.OrganizationID, collectorID, latest.Version)
	switch {
	case errors.Is(err, collectors.ErrNoTarget):
		return nil, "", nil
	case err != nil:
		return nil, "", err
	}
	read, err := h.collectors.YAML(ctx, q.p.OrganizationID,
		collectors.Ref{Source: collectors.SourcePublication, ID: target.Recipe.PublicationID})
	switch {
	case errors.Is(err, collectors.ErrNotFound):
		return nil, "", nil // purged since the target's read: its recipe went with it
	case err != nil:
		return nil, "", err
	}
	text, rebuilt := "", ""
	if n, _ := orgvariables.RenderedLength(read.YAML, target.Recipe.Values); n <= orgvariables.MaxRenderedBytes {
		text, _ = orgvariables.Render(read.YAML, target.Recipe.Values)
		sum := sha256.Sum256([]byte(text))
		rebuilt = hex.EncodeToString(sum[:])
	}
	if text == "" || rebuilt != target.SHA256 {
		h.logger.WarnContext(ctx, "rollback target does not rebuild",
			"organization_id", q.p.OrganizationID.String(), "fleet_id", q.p.FleetID.String(),
			"collector_id", collectorID.String(), "latest_version", latest.Version,
			"target_version", target.Version, "target_sha256", shortHash(target.SHA256),
			"rebuilt_sha256", shortHash(rebuilt))
		return nil, "", nil
	}
	return &target, text, nil
}

// decide is the poll's decision, by the fleet's mode (modeOf): the one
// switch on it. The principal's mode is the collector's fleet's (collector
// refuses a collector of another fleet); it can lag a PATCH between
// telflo_rollback and no_rollback by the token cache's TTL, 10 s, which
// is accepted: a switch governs the next failure.
func decide(mode fleets.RollbackMode, in rollbackInput) decision {
	switch modeOf(mode) {
	case fleets.SupervisorRollback:
		return decideSupervisorRollback(in)
	default:
		return decideTelfloRollback(in, modeOf(mode) == fleets.TelfloRollback)
	}
}

// historyWrite is d's history write, riding the poll's Report, or nil for
// none. A new version (d.Insert) is latest's next, of the wanted hash,
// with its recipe: the resolved published version and the values of only
// the names its text references (names, from values). Else SetStatus
// applies to latest. pushed_at moves, on the row pushed, only when the
// latest bytes are pushed: a rollback target's push isn't the latest's.
func historyWrite(d decision, latest *collectors.HistoryRow, now time.Time, wanted string,
	publication uuid.UUID, names []string, values map[string]string) *collectors.HistoryWrite {
	var pushedAt *time.Time
	if d.Push == pushLatest {
		pushedAt = &now
	}
	w := collectors.HistoryWrite{SetStatus: d.SetStatus, At: now}
	after := 0
	if latest != nil {
		after, w.Version = latest.Version, latest.Version
	}
	if d.Insert != nil {
		w.Insert = &collectors.HistoryInsert{After: after, SHA256: wanted, Status: *d.Insert, PushedAt: pushedAt,
			Recipe: collectors.Recipe{PublicationID: publication, Values: recipeValues(names, values)}}
	} else {
		w.PushedAt = pushedAt
	}
	if w.SetStatus == nil && w.PushedAt == nil && w.Insert == nil {
		return nil
	}
	return &w
}

// recipeValues is the values of names, each one values holds (a name
// without one is left as written, so it needs none to rebuild).
func recipeValues(names []string, values map[string]string) map[string]string {
	out := make(map[string]string, len(names))
	for _, name := range names {
		if v, ok := values[name]; ok {
			out[name] = v
		}
	}
	return out
}

// decisionOutcome is the outcome a decision records, before the reconcile.
// A latest row pushed for the first time (a new version, or a retry's row
// never pushed) is a push; pushed before, a re-push.
func decisionOutcome(d decision, latest *collectors.HistoryRow) string {
	switch {
	case d.Push == pushTarget && d.SetStatus != nil:
		return outcomeRolledBack
	case d.Push == pushTarget:
		return outcomeTargetPushed
	case d.Push == pushLatest && (d.Insert != nil || latest == nil || latest.PushedAt == nil):
		return outcomePushed
	case d.Push == pushLatest:
		return outcomeRepushed
	case d.SetStatus != nil && *d.SetStatus == collectors.HistoryFailed:
		return outcomeMarkedFailed
	case d.SetStatus != nil && *d.SetStatus == collectors.HistoryRolledBack:
		return outcomeSupervisorRolledBack
	}
	return outcomeAck
}

// shortHash is a hash as a log line carries it: its first 12 characters.
func shortHash(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
