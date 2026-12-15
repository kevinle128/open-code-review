// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/alibaba/open-code-review/internal/config/serveconfig"
	"github.com/alibaba/open-code-review/internal/serve/events"
	"github.com/alibaba/open-code-review/internal/serve/review"
	"github.com/alibaba/open-code-review/internal/serve/state"
)

// The two steps of a round.
const (
	stepReview = "review"
	stepFix    = "fix"
)

const maxEventReason = 300

// newChainID is the id of a new chain: 12 random hex characters.
func newChainID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// stepSessionID is the key of the session row of a step. It is not the id
// that events show: that is the session id of the CLI run, which the run
// reports when it ends.
func stepSessionID(chainID string, round int, step string) string {
	return events.SessionID(chainID, round, step)
}

// stepRun is a review or fix step while it runs.
type stepRun struct {
	id      string
	harness string
	started time.Time
	open    bool
}

func (r *roundRun) step(name string) *stepRun {
	if name == stepFix {
		return &r.fixStep
	}
	return &r.reviewStep
}

// harnessName is the display name of the CLI that runs a step.
func (s *Server) harnessName(step string) string {
	if s.cfg.Engine != serveconfig.EngineCLI {
		return "OCR"
	}
	id := s.cfg.CLI.ReviewCLI
	if step == stepFix {
		id = s.cfg.Verify.CLI
	}
	switch id {
	case serveconfig.CLICodex:
		return "Codex"
	case serveconfig.CLIClaude:
		return "Claude Code"
	case serveconfig.CLIAgy:
		return "Antigravity"
	}
	return id
}

// emit queues an event of this round. It only writes to disk and never waits
// for a receiver, so a slow receiver cannot slow a round.
func (r *roundRun) emit(kind string, data any) {
	if r.s.events == nil {
		return
	}
	limit := r.limit
	if limit == 0 {
		limit = r.s.cfg.MaxRounds
	}
	r.s.events.Enqueue(events.Event{
		ID: events.EventID(r.rj.chainID, r.rj.n, kind), Kind: kind, OccurredAt: r.s.now().UTC(),
		Provider: string(r.ref.Platform), Repo: r.ref.Repo, Number: r.ref.Number,
		Branch: r.pr.SourceBranch, HeadSHA: r.pr.HeadSHA,
		Chain: events.Chain{Round: r.rj.n, MaxRounds: limit, StartedAt: r.rj.chainStarted.UTC()},
		Data:  data,
	})
}

// beginStep records the session of a step and sends its started event.
func (r *roundRun) beginStep(name string) {
	if r.s.events == nil {
		return
	}
	st := r.step(name)
	st.id = stepSessionID(r.rj.chainID, r.rj.n, name)
	st.harness = r.s.harnessName(name)
	st.started = r.s.now()
	sess, err := r.s.events.BeginSession(events.Session{ID: st.id, Provider: string(r.ref.Platform), Repo: r.ref.Repo,
		Number: r.ref.Number, Branch: r.pr.SourceBranch, ChainID: r.rj.chainID, Round: r.rj.n, Step: name, Harness: st.harness})
	if err != nil {
		r.log.Error("record session", "session", st.id, "error", err.Error())
	} else if !sess.StartedAt.IsZero() {
		st.started = sess.StartedAt
	}
	st.open = true
	if name == stepFix {
		r.emit(events.KindFixStarted, events.FixStartedData{Harness: st.harness})
		return
	}
	r.emit(events.KindReviewStarted, events.ReviewStartedData{Harness: st.harness, Scope: r.rj.scope})
}

// sessionCallback is what a CLI run of the step calls with its session id.
// It is nil without a session store, so a CLI run then does no extra work.
func (r *roundRun) sessionCallback(name string) func(string) {
	if r.s.events == nil {
		return nil
	}
	return func(harnessID string) {
		st := r.step(name)
		// A report-only Verify run is no step of its own and has no row.
		if !st.open {
			return
		}
		if err := r.s.events.AddHarnessSession(st.id, harnessID); err != nil {
			r.log.Error("record harness session", "session", st.id, "error", err.Error())
		}
	}
}

// endSession closes the session row of a step. It returns the finish time
// and the ids of the CLI runs that the row holds.
func (r *roundRun) endSession(st *stepRun, status string, res events.SessionResult) (time.Time, string, []string) {
	st.open = false
	finished := r.s.now()
	sess, err := r.s.events.EndSession(st.id, status, res)
	if err != nil {
		r.log.Error("record session end", "session", st.id, "error", err.Error())
	}
	ids := sess.HarnessSessionIDs
	if ids == nil {
		ids = []string{}
	}
	return finished, sess.FirstHarnessSessionID(), ids
}

// finishReview ends the review step. reportOnly rounds count the findings
// that are left after Verify.
func (r *roundRun) finishReview(findings int, reportOnly bool) {
	st := &r.reviewStep
	if r.s.events == nil || !st.open {
		return
	}
	finished, sid, ids := r.endSession(st, events.SessionCompleted, events.SessionResult{Findings: findings})
	r.emit(events.KindReviewFinished, events.ReviewFinishedData{SessionID: sid, SessionIDs: ids, Harness: st.harness, Findings: findings,
		StartedAt: st.started.UTC(), FinishedAt: finished.UTC(), Status: events.StatusDone, ReportOnly: reportOnly})
}

// finishFix ends the fix step. It does nothing when the round ran no fix
// step, as in a report-only round.
func (r *roundRun) finishFix(out state.RoundReport) {
	st := &r.fixStep
	if r.s.events == nil || !st.open {
		return
	}
	finished, sid, ids := r.endSession(st, events.SessionCompleted, events.SessionResult{Fixed: len(out.Fixed), CommitSHA: out.FixCommit})
	r.emit(events.KindFixFinished, events.FixFinishedData{SessionID: sid, SessionIDs: ids, Harness: st.harness, Fixed: len(out.Fixed),
		CommitSHA: out.FixCommit, CommitURL: out.CommitURL, StartedAt: st.started.UTC(), FinishedAt: finished.UTC(), Status: events.StatusDone})
}

// closeOpenSteps ends the steps that were running when the round failed or
// was replaced, so no session stays running for good.
func (r *roundRun) closeOpenSteps(err error) {
	if r.s.events == nil {
		return
	}
	r.adoptRunning(stepReview)
	r.adoptRunning(stepFix)
	status := events.StatusFailed
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errReviewBudget) || errors.Is(err, errFixBudget) {
		status = events.StatusTimedOut
	}
	if st := &r.reviewStep; st.open {
		finished, sid, ids := r.endSession(st, events.SessionFailed, events.SessionResult{})
		r.emit(events.KindReviewFinished, events.ReviewFinishedData{SessionID: sid, SessionIDs: ids, Harness: st.harness,
			StartedAt: st.started.UTC(), FinishedAt: finished.UTC(), Status: status})
	}
	if st := &r.fixStep; st.open {
		finished, sid, ids := r.endSession(st, events.SessionFailed, events.SessionResult{})
		r.emit(events.KindFixFinished, events.FixFinishedData{SessionID: sid, SessionIDs: ids, Harness: st.harness,
			StartedAt: st.started.UTC(), FinishedAt: finished.UTC(), Status: status})
	}
}

// adoptRunning takes over the row of a step that the previous process left
// running before a restart, when this run fails before it reaches the step.
func (r *roundRun) adoptRunning(name string) {
	st := r.step(name)
	if st.open || r.rj.chainID == "" {
		return
	}
	sess, ok := r.s.events.Session(stepSessionID(r.rj.chainID, r.rj.n, name))
	if !ok || sess.Status != events.SessionRunning {
		return
	}
	st.id, st.harness, st.started, st.open = sess.ID, sess.Harness, sess.StartedAt, true
	if r.pr.SourceBranch == "" {
		r.pr.SourceBranch = sess.Branch
	}
}

// chainOutcome is the result of a chain and the reason for it.
type chainOutcome struct{ result, reason string }

// chainResult rates a chain that ended without a failure. It passed only
// when the last review was not skipped as oversize, left no issue unfixed,
// and every round reviewed all its files and fixed all the issues it judged
// real. A review with no file left after the filters has nothing to review
// and does not need a person.
func chainResult(out state.RoundReport, m state.Marker) chainOutcome {
	switch {
	case out.Skipped && out.Notice == review.NoticeOversize:
		return chainOutcome{events.ResultNeedsPerson, "review_skipped"}
	case out.Report != "":
		return chainOutcome{events.ResultNeedsPerson, strings.ReplaceAll(out.Report, "-", "_")}
	case len(out.Reported) > 0:
		return chainOutcome{events.ResultNeedsPerson, "issues_left"}
	}
	for _, rd := range m.Rounds {
		if rd.Partial {
			return chainOutcome{events.ResultNeedsPerson, "partial_review"}
		}
		if rd.Real != rd.Fixed {
			return chainOutcome{events.ResultNeedsPerson, "issues_left"}
		}
	}
	return chainOutcome{events.ResultPassed, ""}
}

// chainFailed is the outcome of a chain that a failed round ended. The
// reason is the public text, never the raw error.
func chainFailed(err error) chainOutcome {
	return chainOutcome{events.ResultFailed, truncate(state.SanitizePublicError(err), maxEventReason)}
}

func (r *roundRun) chainFinished(o chainOutcome) {
	r.emit(events.KindChainFinished, events.ChainFinishedData{Result: o.result, Reason: o.reason, Rounds: r.rj.n,
		StartedAt: r.rj.chainStarted.UTC(), FinishedAt: r.s.now().UTC(), HeadSHA: r.pr.HeadSHA})
}
