// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/open-code-review/internal/config/serveconfig"
	"github.com/alibaba/open-code-review/internal/serve/events"
	"github.com/alibaba/open-code-review/internal/serve/forge"
	"github.com/alibaba/open-code-review/internal/serve/review"
	"github.com/alibaba/open-code-review/internal/serve/state"
)

const eventSecret = "0123456789abcdef"

// sink is a consumer of events: it checks the signature of each body and
// keeps the events in the order they came.
type sink struct {
	t    *testing.T
	mu   sync.Mutex
	got  []receivedEvent
	srv  *httptest.Server
	fail bool
}

type receivedEvent struct {
	Raw  map[string]any
	Data map[string]any
	ID   string
	Kind string
	Head http.Header
}

func newSink(t *testing.T) *sink {
	k := &sink{t: t}
	k.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(eventSecret))
		mac.Write(body)
		if r.Header.Get("X-Signature-256") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("bad signature for %s", body)
		}
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Errorf("body is not JSON: %v", err)
		}
		data, _ := raw["data"].(map[string]any)
		k.mu.Lock()
		k.got = append(k.got, receivedEvent{Raw: raw, Data: data, ID: raw["id"].(string), Kind: raw["kind"].(string), Head: r.Header.Clone()})
		k.mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(k.srv.Close)
	return k
}

func (k *sink) events() []receivedEvent {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.got)
}

func (k *sink) kinds() []string {
	var out []string
	for _, e := range k.events() {
		out = append(out, e.Kind)
	}
	return out
}

func (k *sink) last(kind string) receivedEvent {
	k.t.Helper()
	evs := k.events()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == kind {
			return evs[i]
		}
	}
	k.t.Fatalf("no %s event in %v", kind, k.kinds())
	return receivedEvent{}
}

// eventHarness is a harness whose server sends events to a sink.
func eventHarness(t *testing.T, tweak ...func(*serveconfig.Config)) (*harness, *sink) {
	t.Helper()
	tweak = append([]func(*serveconfig.Config){func(c *serveconfig.Config) {
		c.Engine = serveconfig.EngineCLI
		c.CLI.ReviewCLI = serveconfig.CLICodex
		c.Verify.CLI = serveconfig.CLIClaude
	}}, tweak...)
	h := buildHarness(t, true, tweak...)
	k := newSink(t)
	if _, err := h.events.PutSubscription("plane:test", events.SubscriptionInput{URL: k.srv.URL, Secret: eventSecret, Kinds: events.AllKinds}); err != nil {
		t.Fatal(err)
	}
	return h, k
}

// cleanFixReview answers a review of a fix commit with no finding.
func cleanFixReview(h *harness) {
	h.rev.set(func(ctx context.Context, req review.Request) (review.Result, error) {
		if req.FixCommit {
			return review.Result{Terminal: review.TerminalComplete}, nil
		}
		return findingsResult(comment("a.go", 3))(ctx, req)
	})
}

func TestEventsOfAChainWithOneFixRound(t *testing.T) {
	h, k := eventHarness(t)
	ref := glRef(5)
	chainPR(h, ref)
	cleanFixReview(h)
	h.rev.sessions = [][]string{{"codex-thread-1", "codex-thread-2"}, {""}}
	h.fix.sessions = [][]string{{"claude-session-1"}}
	h.opened(ref)
	h.drain()
	h.events.Deliver()

	want := []string{"review.started", "review.finished", "fix.started", "fix.finished", "review.started", "review.finished", "chain.finished"}
	if got := k.kinds(); !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	evs := k.events()
	chain := strings.Split(evs[0].ID, ":")[1]
	if len(chain) != 12 {
		t.Fatalf("chain id %q", chain)
	}
	for i, e := range evs {
		if !strings.HasPrefix(e.ID, "ocr:"+chain+":r") || e.Head.Get("X-OCR-Event-Id") != e.ID || e.Raw["contract"] != "ocr-event v1" {
			t.Fatalf("event %d: %+v", i, e)
		}
		if e.Raw["provider"] != "gitlab" || e.Raw["repo"] != "group/app" || e.Raw["number"] != float64(5) || e.Raw["branch"] != "feature" {
			t.Fatalf("event %d identity: %+v", i, e.Raw)
		}
	}
	round := func(e receivedEvent) float64 { return e.Raw["chain"].(map[string]any)["round"].(float64) }
	if round(evs[0]) != 1 || round(evs[4]) != 2 || round(evs[6]) != 2 || evs[0].Raw["chain"].(map[string]any)["maxRounds"] != float64(3) {
		t.Fatalf("rounds %+v", evs[0].Raw["chain"])
	}
	if evs[0].ID != "ocr:"+chain+":r1:review.started" || evs[0].Raw["headSha"] != sha1 || evs[4].Raw["headSha"] != fixSHA(1) {
		t.Fatalf("ids %q heads %v %v", evs[0].ID, evs[0].Raw["headSha"], evs[4].Raw["headSha"])
	}
	sid := "ocr:" + chain + ":r1:review"
	if d := evs[0].Data; d["sessionId"] != "" || d["harness"] != "Codex" || d["scope"] != "full" {
		t.Fatalf("review.started %+v", d)
	}
	if d := evs[5].Data; d["sessionId"] != "" || !reflect.DeepEqual(d["sessionIds"], []any{}) {
		t.Fatalf("a run with no id: %+v", d)
	}
	if d := evs[1].Data; d["sessionId"] != "codex-thread-1" || !reflect.DeepEqual(d["sessionIds"], []any{"codex-thread-1", "codex-thread-2"}) || d["findings"] != float64(1) || d["status"] != "done" || d["reportOnly"] != false || d["startedAt"] == nil || d["finishedAt"] == nil {
		t.Fatalf("review.finished %+v", d)
	}
	if d := evs[2].Data; d["sessionId"] != "" || d["harness"] != "Claude Code" {
		t.Fatalf("fix.started %+v", d)
	}
	if d := evs[3].Data; d["sessionId"] != "claude-session-1" || d["fixed"] != float64(1) || d["commitSha"] != fixSHA(1) || d["status"] != "done" ||
		d["commitUrl"] != "https://forge.test/group/app/commit/"+fixSHA(1) {
		t.Fatalf("fix.finished %+v", d)
	}
	if d := evs[6].Data; d["result"] != "passed" || d["reason"] != "" || d["rounds"] != float64(2) || d["headSha"] != fixSHA(1) || d["startedAt"] == nil || d["finishedAt"] == nil {
		t.Fatalf("chain.finished %+v", d)
	}

	rows, err := h.events.ChainSessions(chain)
	if err != nil || len(rows) != 3 {
		t.Fatalf("session rows %+v %v", rows, err)
	}
	r0, r1, r2 := rows[0], rows[1], rows[2]
	if !reflect.DeepEqual(r0.HarnessSessionIDs, []string{"codex-thread-1", "codex-thread-2"}) ||
		!reflect.DeepEqual(r1.HarnessSessionIDs, []string{"claude-session-1"}) || len(r2.HarnessSessionIDs) != 0 {
		t.Fatalf("harness ids %v %v %v", r0.HarnessSessionIDs, r1.HarnessSessionIDs, r2.HarnessSessionIDs)
	}
	if r0.ID != sid || r0.Status != events.SessionCompleted || r0.Findings != 1 || r0.Harness != "Codex" || r0.Repo != "group/app" ||
		r0.Provider != "gitlab" || r0.Number != 5 || r0.Branch != "feature" || r0.FinishedAt.IsZero() {
		t.Fatalf("review row %+v", r0)
	}
	if r1.Step != "fix" || r1.Fixed != 1 || r1.CommitSHA != fixSHA(1) || r1.Harness != "Claude Code" || r1.Status != events.SessionCompleted {
		t.Fatalf("fix row %+v", r1)
	}
	if r2.Round != 2 || r2.Step != "review" || r2.Findings != 0 {
		t.Fatalf("round 2 row %+v", r2)
	}
	if m := h.gl.marker(t, ref); m.ChainID != chain || m.ChainStarted == 0 {
		t.Fatalf("marker chain %q %d", m.ChainID, m.ChainStarted)
	}
}

func TestChainResults(t *testing.T) {
	skipped := func(context.Context, review.Request) (review.Result, error) {
		return review.Result{Terminal: review.TerminalSkipped, Notice: review.NoticeOversize}, nil
	}
	cases := []struct {
		name   string
		tweak  func(*harness)
		cfg    func(*serveconfig.Config)
		result string
		reason string
	}{
		{name: "clean review", tweak: func(h *harness) {}, result: "passed"},
		{name: "round limit reached with findings left", cfg: func(c *serveconfig.Config) { c.MaxRounds = 1 },
			tweak: func(h *harness) { h.rev.set(findingsResult(comment("a.go", 3))) }, result: "needs_person", reason: "limit"},
		{name: "verify reported an issue it did not fix", tweak: func(h *harness) {
			h.rev.set(findingsResult(comment("a.go", 3)))
			h.fix.set(func(_ context.Context, req review.FixRequest) (review.FixResult, error) {
				return review.FixResult{Reported: []review.Reported{{ID: "F1", Path: "a.go", Line: 3, Problem: "p"}}}, nil
			})
		}, result: "needs_person", reason: "issues_left"},
		{name: "push rejected", tweak: func(h *harness) {
			h.rev.set(findingsResult(comment("a.go", 3)))
			h.ws.set(func(w *fakeWorkspaces) { w.pushErr = errors.New("remote rejected: protected branch") })
		}, result: "needs_person", reason: "push"},
		{name: "oversize review skipped", tweak: func(h *harness) { h.rev.set(skipped) }, result: "needs_person", reason: "review_skipped"},
		{name: "no file left after the filters", tweak: func(h *harness) {
			h.rev.set(func(context.Context, review.Request) (review.Result, error) {
				return review.Result{Terminal: review.TerminalSkipped}, nil
			})
		}, result: "passed"},
		{name: "partial review", tweak: func(h *harness) {
			h.rev.set(func(context.Context, review.Request) (review.Result, error) {
				return review.Result{Terminal: review.TerminalPartial,
					Coverage: review.Coverage{Total: 2, Reviewed: 1, Failed: []review.FailedItem{{Path: "b.go", Class: "timeout"}}}}, nil
			})
		}, result: "needs_person", reason: "partial_review"},
		{name: "review failed", tweak: func(h *harness) {
			h.rev.set(func(context.Context, review.Request) (review.Result, error) {
				return review.Result{}, errors.New("codex: exited with code 1 token=ghp_abcdefghijklmnopqrstuvwxyz0123456789")
			})
		}, result: "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tweaks []func(*serveconfig.Config)
			if tc.cfg != nil {
				tweaks = append(tweaks, tc.cfg)
			}
			h, k := eventHarness(t, tweaks...)
			ref := ghRef(8)
			chainPR(h, ref)
			cleanFixReview(h)
			tc.tweak(h)
			h.opened(ref)
			h.drain()
			h.events.Deliver()
			var fin []receivedEvent
			for _, e := range k.events() {
				if e.Kind == "chain.finished" {
					fin = append(fin, e)
				}
			}
			if len(fin) != 1 {
				t.Fatalf("chain.finished events: %d in %v", len(fin), k.kinds())
			}
			d := fin[0].Data
			if d["result"] != tc.result {
				t.Fatalf("result %v, want %s: %+v", d["result"], tc.result, d)
			}
			if tc.reason != "" && d["reason"] != tc.reason {
				t.Fatalf("reason %v, want %s", d["reason"], tc.reason)
			}
			if tc.result == "failed" {
				reason, _ := d["reason"].(string)
				if reason == "" || strings.Contains(reason, "ghp_abcdefghijklmnopqrstuvwxyz") {
					t.Fatalf("failed reason %q", reason)
				}
				// The step that failed is closed, so no session stays running.
				rows, _ := h.events.ChainSessions(strings.Split(fin[0].ID, ":")[1])
				if len(rows) != 1 || rows[0].Status != events.SessionFailed {
					t.Fatalf("rows %+v", rows)
				}
				if got := k.last("review.finished").Data; got["status"] != "failed" {
					t.Fatalf("review.finished %+v", got)
				}
			}
		})
	}
}

func TestReportOnlyRoundHasNoFixEvents(t *testing.T) {
	h, k := eventHarness(t, func(c *serveconfig.Config) { c.MaxRounds = 1 })
	ref := ghRef(9)
	chainPR(h, ref)
	h.rev.set(findingsResult(comment("a.go", 3)))
	h.opened(ref)
	h.drain()
	h.events.Deliver()
	want := []string{"review.started", "review.finished", "fix.started", "fix.finished", "review.started", "review.finished", "chain.finished"}
	if got := k.kinds(); !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	evs := k.events()
	if d := evs[5].Data; d["reportOnly"] != true || d["findings"] != float64(1) {
		t.Fatalf("report-only review.finished %+v", d)
	}
	if evs[1].Data["reportOnly"] != false {
		t.Fatalf("round 1 is not report-only: %+v", evs[1].Data)
	}
	chain := strings.Split(evs[0].ID, ":")[1]
	if _, ok := h.events.Session("ocr:" + chain + ":r2:fix"); ok {
		t.Fatal("a report-only round recorded a fix session")
	}
}

func TestResumedRoundSendsTheSameEventIds(t *testing.T) {
	h, k := eventHarness(t)
	ref := ghRef(10)
	h.gh.setPR(openPR(ref, sha1))
	h.rev.sessions = [][]string{{"thread-a"}, {"thread-a"}}
	run := func() {
		gen := h.srv.startChain(ref, 1, state.ScopeFull)
		h.srv.process(ref, job{round: &roundJob{n: 1, scope: state.ScopeFull, gen: gen, chainID: "abc123abc123", chainStarted: h.clock}, requestID: "r"})
		h.drain()
		h.events.Deliver()
	}
	run()
	first := k.kinds()
	ids := map[string]bool{}
	for _, e := range k.events() {
		ids[e.ID] = true
	}
	run()
	if len(k.kinds()) != 2*len(first) {
		t.Fatalf("events %v", k.kinds())
	}
	for _, e := range k.events() {
		if !ids[e.ID] || !strings.HasPrefix(e.ID, "ocr:abc123abc123:r1:") {
			t.Fatalf("id %q is new", e.ID)
		}
	}
	rows, _ := h.events.ChainSessions("abc123abc123")
	if len(rows) != 1 || !reflect.DeepEqual(rows[0].HarnessSessionIDs, []string{"thread-a"}) {
		t.Fatalf("a resumed step has rows %+v, want one row with one id", rows)
	}
}

func TestAResumedRoundThatFailsEarlyClosesTheStepLeftRunning(t *testing.T) {
	h, k := eventHarness(t)
	ref := ghRef(13)
	h.gh.setPR(openPR(ref, sha1))
	if _, err := h.events.BeginSession(events.Session{ID: stepSessionID("abc123abc123", 1, stepReview), ChainID: "abc123abc123",
		Round: 1, Step: stepReview, Harness: "Codex"}); err != nil {
		t.Fatal(err)
	}
	h.ws.set(func(w *fakeWorkspaces) { w.acquireErr = errors.New("disk full") })
	gen := h.srv.startChain(ref, 1, state.ScopeFull)
	h.srv.process(ref, job{round: &roundJob{n: 1, scope: state.ScopeFull, gen: gen, chainID: "abc123abc123", chainStarted: h.clock}, requestID: "r"})
	h.drain()
	h.events.Deliver()
	rows, _ := h.events.ChainSessions("abc123abc123")
	if len(rows) != 1 || rows[0].Status != events.SessionFailed {
		t.Fatalf("rows %+v", rows)
	}
	if got := k.kinds(); !slices.Equal(got, []string{"review.finished", "chain.finished"}) {
		t.Fatalf("kinds %v", got)
	}
	if d := k.last("review.finished").Data; d["status"] != "failed" || d["harness"] != "Codex" {
		t.Fatalf("review.finished %+v", d)
	}
}

func TestAResumedRoundClosesTheFixStepItDoesNotReach(t *testing.T) {
	cases := []struct {
		name  string
		state string
		kinds []string
	}{
		{name: "no finding", state: forge.StateOpen,
			kinds: []string{"review.started", "review.finished", "fix.finished", "chain.finished"}},
		{name: "pr closed", state: forge.StateClosed, kinds: []string{"fix.finished"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, k := eventHarness(t)
			ref := ghRef(14)
			pr := openPR(ref, sha1)
			pr.State = tc.state
			h.gh.setPR(pr)
			if _, err := h.events.BeginSession(events.Session{ID: stepSessionID("abc123abc123", 1, stepFix), ChainID: "abc123abc123",
				Round: 1, Step: stepFix, Harness: "Claude Code", Branch: "feature"}); err != nil {
				t.Fatal(err)
			}
			h.rev.set(func(context.Context, review.Request) (review.Result, error) { return review.Result{}, nil })
			gen := h.srv.startChain(ref, 1, state.ScopeFull)
			h.srv.process(ref, job{round: &roundJob{n: 1, scope: state.ScopeFull, gen: gen, chainID: "abc123abc123", chainStarted: h.clock}, requestID: "r"})
			h.drain()
			h.events.Deliver()
			sess, _ := h.events.Session(stepSessionID("abc123abc123", 1, stepFix))
			if sess.Status != events.SessionFailed {
				t.Fatalf("fix row %+v", sess)
			}
			if got := k.kinds(); !slices.Equal(got, tc.kinds) {
				t.Fatalf("kinds %v", got)
			}
			if e := k.last("fix.finished"); e.Raw["branch"] != "feature" || e.Data["status"] != "failed" {
				t.Fatalf("fix.finished %+v", e)
			}
		})
	}
}

func TestEachReviewCommandStartsANewChainID(t *testing.T) {
	h, k := eventHarness(t)
	ref := ghRef(11)
	h.gh.setPR(openPR(ref, sha1))
	h.command(ref, "/review", "c1")
	h.drain()
	h.command(ref, "/review", "c2")
	h.drain()
	h.events.Deliver()
	ids := map[string]bool{}
	for _, e := range k.events() {
		ids[strings.Split(e.ID, ":")[1]] = true
	}
	if len(ids) != 2 {
		t.Fatalf("chain ids %v, want two", ids)
	}
}

func TestAFailedChainContinuesWithANewChainID(t *testing.T) {
	h := newHarness(t)
	ref := glRef(12)
	m := state.Marker{Status: state.ChainFailure, Max: 3, ChainID: "def456def456", ChainStarted: 1_700_000_000_000_000_000,
		Rounds: []state.Round{{N: 1, Scope: state.ScopeFull, To: sha1, Real: 1, Fixed: 1, Fix: fixSHA(1)}}}
	pr := openPR(ref, fixSHA(1))
	rj := h.srv.resumeRound(ref, roundJob{n: 1, scope: state.ScopeFull, gen: h.srv.startChain(ref, 1, state.ScopeFull)}, pr, &m, h.srv.log)
	if rj.n != 2 || rj.chainID != "" || !rj.chainStarted.IsZero() {
		t.Fatalf("resumed %+v", rj)
	}
}

func TestJournalKeepsTheChainID(t *testing.T) {
	j, err := openJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Unix(1_800_000_000, 0)
	_, e, err := j.put(ghRef(1), roundJob{n: 2, scope: state.ScopeCommit, commit: sha1, fixCommit: true, chainID: "abc123abc123", chainStarted: started}, "v")
	if err != nil {
		t.Fatal(err)
	}
	rj := e.roundJob()
	if rj.chainID != "abc123abc123" || !rj.chainStarted.Equal(started) {
		t.Fatalf("round job %+v", rj)
	}
}

func TestAdminRoutesAreNotOnThePublicHandler(t *testing.T) {
	h, _ := eventHarness(t)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/admin/check"}, {"PUT", "/api/subscriptions/x"}, {"GET", "/api/subscriptions/x"}, {"DELETE", "/api/subscriptions/x"},
	} {
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}")))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestAStaleRoundSendsNoChainFinished(t *testing.T) {
	h, k := eventHarness(t)
	ref := ghRef(13)
	chainPR(h, ref)
	h.rev.set(func(ctx context.Context, req review.Request) (review.Result, error) {
		h.srv.restartChain(ref)
		return review.Result{Terminal: review.TerminalComplete}, nil
	})
	h.opened(ref)
	h.drain()
	h.events.Deliver()
	for _, e := range k.events() {
		if e.Kind == "chain.finished" {
			t.Fatalf("stale round sent %+v", e)
		}
	}
	if !slices.Contains(k.kinds(), "review.started") {
		t.Fatalf("kinds %v", k.kinds())
	}
}

func TestServerWithoutEventsRunsTheSameChain(t *testing.T) {
	h := newHarness(t)
	ref := ghRef(14)
	chainPR(h, ref)
	h.opened(ref)
	h.drain()
	if m := h.gh.marker(t, ref); m.Status != state.ChainSuccess || m.ChainID == "" {
		t.Fatalf("marker %+v", m)
	}
}
