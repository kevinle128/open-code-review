// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/alibaba/open-code-review/internal/serve/forge"
	"github.com/alibaba/open-code-review/internal/serve/review"
	"github.com/alibaba/open-code-review/internal/serve/state"
)

// failedThirdRound runs a chain whose round 3 fails in its fix stage and
// returns once it has ended: rounds 1 and 2 are recorded, the PR head is the
// round 2 fix commit, and the round 3 review is saved in a checkpoint.
func failedThirdRound(t *testing.T) (*harness, int) {
	t.Helper()
	h := newHarness(t)
	h.enableCI("hook", ciToken)
	ref := glRef(7)
	chainPR(h, ref)
	h.rev.set(findingsResult(comment("a.go", 3)))
	var fixes atomic.Int32
	h.fix.set(func(_ context.Context, req review.FixRequest) (review.FixResult, error) {
		if fixes.Add(1) == 3 {
			return review.FixResult{}, errors.New("provider 503")
		}
		return fixAll(req), nil
	})
	h.opened(ref)
	h.drain()
	m := h.gl.marker(t, ref)
	if m.Status != state.ChainFailure || len(m.Rounds) != 2 || m.Rounds[1].Fix != fixSHA(2) {
		t.Fatalf("marker after the failed round %+v", m)
	}
	if n := len(h.rev.requests()); n != 3 {
		t.Fatalf("reviews before the retry %d", n)
	}
	return h, len(h.fix.requests())
}

// requireResumedFromRoundThree checks that the retry ran round 3 on the
// round 2 fix commit without a second review of it, then went on to round 4.
func requireResumedFromRoundThree(t *testing.T, h *harness, fixesBefore int) {
	t.Helper()
	ref := glRef(7)
	reqs := h.rev.requests()
	if len(reqs) != 4 {
		t.Fatalf("reviews %d, want the saved round 3 review reused: %+v", len(reqs), reqs)
	}
	if r := reqs[3]; r.Commit != fixSHA(3) || !r.FixCommit || r.From != "" {
		t.Fatalf("round 4 review %+v", r)
	}
	fixes := h.fix.requests()
	if len(fixes) != fixesBefore+2 || fixes[fixesBefore].Head != fixSHA(2) || fixes[fixesBefore].ReportOnly {
		t.Fatalf("fix runs %+v", fixes)
	}
	if !h.logs.has("chain resumed") || !h.logs.has("review reused from a checkpoint") {
		t.Fatal("the retry did not resume the chain from its checkpoint")
	}
	m := h.gl.marker(t, ref)
	if m.Status != state.ChainSuccess || len(m.Rounds) != 4 || m.Rounds[2].N != 3 || m.Rounds[2].Scope != state.ScopeCommit ||
		m.Rounds[2].From != "" || m.Rounds[0].Scope != state.ScopeFull {
		t.Fatalf("marker %+v", m)
	}
}

func TestReviewCommandContinuesAFailedChain(t *testing.T) {
	h, fixesBefore := failedThirdRound(t)
	h.command(glRef(7), "/review", "c1")
	h.drain()
	requireResumedFromRoundThree(t, h, fixesBefore)
}

func TestCITriggerContinuesAFailedChain(t *testing.T) {
	h, fixesBefore := failedThirdRound(t)
	rec := postCI(h.srv.Handler(), ciJSON(t, ciFields(fixSHA(2))), "Authorization", "Bearer "+ciToken)
	if decodeCI(t, rec)["outcome"] != "queued ci trigger" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	h.drain()
	requireResumedFromRoundThree(t, h, fixesBefore)
}

func TestReviewAfterAPushStartsANewChain(t *testing.T) {
	h, _ := failedThirdRound(t)
	ref := glRef(7)
	h.gl.push(ref, sha2)
	h.fix.set(nil)
	h.rev.set(findingsResult())
	h.command(ref, "/review", "c1")
	h.drain()
	reqs := h.rev.requests()
	if len(reqs) != 4 || reqs[3].From != shaBase || reqs[3].To != sha2 || reqs[3].Commit != "" {
		t.Fatalf("reviews %+v", reqs)
	}
	if h.logs.has("chain resumed") {
		t.Fatal("a chain with a new push was resumed")
	}
	if m := h.gl.marker(t, ref); len(m.Rounds) != 1 || m.Rounds[0].N != 1 || m.Rounds[0].Scope != state.ScopeFull {
		t.Fatalf("marker %+v", m)
	}
}

func TestReviewCommitDoesNotResumeAFailedChain(t *testing.T) {
	h, _ := failedThirdRound(t)
	ref := glRef(7)
	h.rev.set(findingsResult())
	h.command(ref, "/review-commit", "c1")
	h.drain()
	reqs := h.rev.requests()
	if len(reqs) != 4 || reqs[3].Commit != fixSHA(2) || reqs[3].FixCommit || reqs[3].From != "" {
		t.Fatalf("reviews %+v", reqs)
	}
	if h.logs.has("chain resumed") {
		t.Fatal("review-commit resumed a chain")
	}
	if m := h.gl.marker(t, ref); len(m.Rounds) != 1 || m.Rounds[0].N != 1 || m.Rounds[0].Scope != state.ScopeCommit {
		t.Fatalf("marker %+v", m)
	}
}

func TestReviewAfterASuccessfulChainStartsRoundOne(t *testing.T) {
	h := newHarness(t)
	ref := glRef(7)
	chainPR(h, ref)
	h.rev.set(findingsResult())
	h.opened(ref)
	h.drain()
	if m := h.gl.marker(t, ref); m.Status != state.ChainSuccess {
		t.Fatalf("marker %+v", m)
	}
	h.command(ref, "/review", "c1")
	h.drain()
	reqs := h.rev.requests()
	if len(reqs) != 2 || reqs[1].From != shaBase || reqs[1].To != sha1 || reqs[1].Commit != "" {
		t.Fatalf("reviews %+v", reqs)
	}
	if h.logs.has("chain resumed") {
		t.Fatal("a finished chain was resumed")
	}
}

func TestBusyReplyShowsTheResumedRound(t *testing.T) {
	h, _ := failedThirdRound(t)
	ref := glRef(7)
	gen, _, started := h.srv.startChainIfIdle(ref, 1, state.ScopeFull)
	if !started {
		t.Fatal("chain not idle")
	}
	rj := h.srv.resumeRound(ref, roundJob{n: 1, scope: state.ScopeFull, gen: gen}, h.gl.prs[ref.Key()], mustMarker(t, h, ref), h.srv.log)
	if rj.n != 3 || rj.scope != state.ScopeCommit || rj.commit != fixSHA(2) || !rj.fixCommit {
		t.Fatalf("resumed job %+v", rj)
	}
	if _, busy, started := h.srv.startChainIfIdle(ref, 1, state.ScopeFull); started || busy.n != 3 || busy.scope != state.ScopeCommit {
		t.Fatalf("busy %+v started %v", busy, started)
	}
	h.srv.roundEnded(ref, gen)
}

func mustMarker(t *testing.T, h *harness, ref forge.PRRef) *state.Marker {
	t.Helper()
	m := h.gl.marker(t, ref)
	return &m
}
