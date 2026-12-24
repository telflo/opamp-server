package handlers

import (
	"time"

	"github.com/telflo/opamp-server/store/collectors"
	"github.com/telflo/opamp-server/store/fleets"
)

// pushKind is which bytes a poll's answer carries, if any.
type pushKind int

const (
	pushNone   pushKind = iota
	pushLatest          // the wanted bytes (equal to the latest row's whenever this is chosen)
	pushTarget          // the rollback target's rebuilt bytes
)

// rollbackInput is everything a decide function sees: plain Go values, no
// protobuf.
type rollbackInput struct {
	Reported      string                     // reportedHash(o, c)
	Status        collectors.EffectiveStatus // this message's, else the stored; "" for none
	ReportAt      *time.Time                 // q.now for this message's status, else c.EffectiveAt
	Latest        *collectors.HistoryRow
	Target        *collectors.RollbackTarget // read only when needsTarget; nil = none
	Wanted        string                     // the rendered SHA-256
	ReportsStatus bool                       // capability 0x1000 and c.EffectiveSHA256 != nil
	FullStateDue  bool                       // seq > 1 && fullStateDue(c, now)
	Now           time.Time
}

// decision is what a poll does about its history and its answer.
type decision struct {
	Push      pushKind
	FullState bool                      // set ReportFullState on the answer
	SetStatus *collectors.HistoryStatus // on Latest
	Insert    *collectors.HistoryStatus // a new row with Wanted's hash
}

func statusPtr(s collectors.HistoryStatus) *collectors.HistoryStatus { return &s }

// counts reports whether a report answers row's push: recorded strictly
// after it. A row never pushed counts no report, and equal times don't
// count (the report of the push's own poll).
func counts(row *collectors.HistoryRow, reportAt *time.Time) bool {
	return reportAt != nil && row != nil && row.PushedAt != nil && reportAt.After(*row.PushedAt)
}

// modeOf is the fleet's rollback mode as the poll decides by it: a
// principal without one (no path that sets it) is the column's default,
// telflo_rollback.
func modeOf(mode fleets.RollbackMode) fleets.RollbackMode {
	if mode == "" {
		return fleets.TelfloRollback
	}
	return mode
}

// failedOrStuck is telflo-rollback-workflow.drawio #5's verdict on a
// report that counts for the latest row (so ReportAt is set): FAILED, or
// APPLYING recorded more than StuckThreshold ago. decideTelfloRollback and
// needsTarget both ask it, so the read can't drift from the decision.
func failedOrStuck(in rollbackInput) bool {
	return in.Status == collectors.StatusFailed ||
		in.Status == collectors.StatusApplying && in.Now.Sub(*in.ReportAt) > StuckThreshold
}

// reportsTarget reports whether the latest row is rolled_back and the
// collector reports its target's hash, as the poll statement read it
// (targetSHA256, nil for no target): telflo-rollback-workflow.drawio #13
// then pushes nothing, so the poll reads no target and gives the decision
// that hash alone.
func reportsTarget(in rollbackInput, targetSHA256 *string) bool {
	return in.Latest != nil && in.Latest.Status == collectors.HistoryRolledBack &&
		targetSHA256 != nil && *targetSHA256 == in.Reported
}

// readsTargets is whether a poll reads the rollback targets at all: in
// every mode but supervisor_rollback, which never pushes one ("" is
// telflo_rollback). It is PollRequest.ReadsTargets.
func readsTargets(mode fleets.RollbackMode) bool {
	return modeOf(mode) != fleets.SupervisorRollback
}

// needsTarget reports whether the poll must read the rollback target, only
// where the decision may push it. A rolled_back latest, still wanted (no
// new version), with a target the collector doesn't report, in
// telflo_rollback and no_rollback alike (telflo-rollback-workflow.drawio
// #13: the two modes differ only at #6, and a fleet switched to no_rollback
// keeps the rollbacks it made); an offered latest whose report for its hash
// counts and is failedOrStuck, in telflo_rollback alone (#5, #6).
// supervisor_rollback never reads one.
func needsTarget(mode fleets.RollbackMode, in rollbackInput, targetSHA256 *string) bool {
	if !readsTargets(mode) || in.Latest == nil {
		return false
	}
	switch in.Latest.Status {
	case collectors.HistoryRolledBack: // telflo-rollback-workflow.drawio #13
		return targetSHA256 != nil && !reportsTarget(in, targetSHA256) && in.Wanted == in.Latest.SHA256
	case collectors.HistoryOffered: // telflo-rollback-workflow.drawio #6
		return modeOf(mode) == fleets.TelfloRollback &&
			in.Reported == in.Latest.SHA256 && counts(in.Latest, in.ReportAt) && failedOrStuck(in)
	}
	return false
}

// newVersion is the step both flows share (telflo-rollback-workflow.drawio
// #9-#11, supervisor-rollback-workflow.drawio #7-#9): the latest row is
// missing or is for another hash than Wanted. A collector with no rows that
// already runs Wanted (the upgrade) gets version 1 served_success and no
// push; otherwise a new offered row and a push.
func newVersion(in rollbackInput) (decision, bool) {
	if in.Latest != nil && in.Latest.SHA256 == in.Wanted {
		return decision{}, false
	}
	if in.Latest == nil && in.Reported == in.Wanted && in.Status == collectors.StatusApplied {
		return decision{Insert: statusPtr(collectors.HistoryServedSuccess)}, true
	}
	return decision{Insert: statusPtr(collectors.HistoryOffered), Push: pushLatest}, true
}

// decideTelfloRollback is telflo-rollback-workflow.drawio. rollback is
// mode == telflo_rollback; false is no_rollback, which marks failed and
// never pushes a target.
func decideTelfloRollback(in rollbackInput, rollback bool) decision {
	L := in.Latest
	if L != nil && in.Reported == L.SHA256 && counts(L, in.ReportAt) { // telflo-rollback-workflow.drawio #3, #4
		if L.Status == collectors.HistoryOffered && failedOrStuck(in) { // telflo-rollback-workflow.drawio #5
			if rollback && in.Target != nil { // telflo-rollback-workflow.drawio #6
				return decision{SetStatus: statusPtr(collectors.HistoryRolledBack), Push: pushTarget}
			}
			return decision{SetStatus: statusPtr(collectors.HistoryFailed)}
		}
		if (L.Status == collectors.HistoryOffered || L.Status == collectors.HistoryFailed) &&
			in.Status == collectors.StatusApplied { // telflo-rollback-workflow.drawio #7, #8
			return decision{SetStatus: statusPtr(collectors.HistoryServedSuccess)}
		}
	}
	if d, ok := newVersion(in); ok { // telflo-rollback-workflow.drawio #9-#11
		return d
	}
	if L.Status == collectors.HistoryRolledBack { // telflo-rollback-workflow.drawio #12, #13
		if in.Target != nil && in.Reported != in.Target.SHA256 {
			return decision{Push: pushTarget}
		}
		return decision{}
	}
	if L.Status == collectors.HistoryFailed { // telflo-rollback-workflow.drawio #13
		if L.PushedAt == nil || in.Now.Sub(*L.PushedAt) >= FullStateInterval {
			return decision{Push: pushLatest, FullState: true}
		}
		return decision{}
	}
	if in.Reported == L.SHA256 && (L.Status == collectors.HistoryServedSuccess || counts(L, in.ReportAt)) { // telflo-rollback-workflow.drawio #14, #15
		return decision{}
	}
	if in.ReportsStatus || L.PushedAt == nil { // telflo-rollback-workflow.drawio #16
		return decision{Push: pushLatest, FullState: in.ReportsStatus}
	}
	return decision{}
}

// decideSupervisorRollback is supervisor-rollback-workflow.drawio: the
// server records the supervisor's own rollback and never pushes a target.
func decideSupervisorRollback(in rollbackInput) decision {
	L := in.Latest
	// FAILED for the latest and APPLYING go on to supervisor-rollback-workflow.drawio #7.
	if L != nil && L.Status == collectors.HistoryOffered && counts(L, in.ReportAt) &&
		in.Status == collectors.StatusApplied { // supervisor-rollback-workflow.drawio #3, #4
		if in.Reported == L.SHA256 { // supervisor-rollback-workflow.drawio #5
			return decision{SetStatus: statusPtr(collectors.HistoryServedSuccess)}
		}
		return decision{SetStatus: statusPtr(collectors.HistoryRolledBack)} // supervisor-rollback-workflow.drawio #6
	}
	if d, ok := newVersion(in); ok { // supervisor-rollback-workflow.drawio #7-#9
		return d
	}
	if L.Status == collectors.HistoryRolledBack || L.Status == collectors.HistoryFailed { // supervisor-rollback-workflow.drawio #10, #11
		return decision{}
	}
	if in.Reported == L.SHA256 && (L.Status == collectors.HistoryServedSuccess || counts(L, in.ReportAt)) { // supervisor-rollback-workflow.drawio #12, #13
		return decision{}
	}
	if L.Status == collectors.HistoryOffered && L.PushedAt != nil { // supervisor-rollback-workflow.drawio #14, #15
		return decision{FullState: in.FullStateDue}
	}
	if in.ReportsStatus || L.PushedAt == nil { // supervisor-rollback-workflow.drawio #16
		return decision{Push: pushLatest, FullState: in.ReportsStatus}
	}
	return decision{}
}
