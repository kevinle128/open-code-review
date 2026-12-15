// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package events

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type receiver struct {
	mu     sync.Mutex
	bodies [][]byte
	heads  []http.Header
	status int
	srv    *httptest.Server
}

func newReceiver(t *testing.T, status int) *receiver {
	t.Helper()
	r := &receiver{status: status}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, b)
		r.heads = append(r.heads, req.Header.Clone())
		st := r.status
		r.mu.Unlock()
		w.WriteHeader(st)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) setStatus(st int) {
	r.mu.Lock()
	r.status = st
	r.mu.Unlock()
}

func (r *receiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.bodies)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newService(t *testing.T, dir string) (*Service, *clock) {
	t.Helper()
	clk := &clock{t: time.Unix(1_800_000_000, 0).UTC()}
	svc, err := New(dir, Options{Now: clk.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	// Windows cannot remove the temporary directory while the database is open.
	t.Cleanup(svc.Close)
	return svc, clk
}

func sampleEvent(kind string) Event {
	return Event{ID: EventID("abc123abc123", 1, kind), Kind: kind, OccurredAt: time.Unix(1_800_000_000, 0).UTC(),
		Provider: "gitlab", Repo: "vtc/nt", Number: 7, Branch: "fix/NT-12-x", HeadSHA: "1111111111111111111111111111111111111111",
		Chain: Chain{Round: 1, MaxRounds: 3, StartedAt: time.Unix(1_799_999_000, 0).UTC()},
		Data:  ReviewStartedData{SessionID: "ocr:abc123abc123:r1:review", Harness: "Codex", Scope: "full"}}
}

func putSub(t *testing.T, svc *Service, url string, kinds ...string) {
	t.Helper()
	if _, err := svc.PutSubscription("plane:test", SubscriptionInput{URL: url, Secret: "0123456789abcdef", Kinds: kinds}); err != nil {
		t.Fatal(err)
	}
}

func TestDeliverySignsTheRawBody(t *testing.T) {
	rc := newReceiver(t, 200)
	svc, _ := newService(t, t.TempDir())
	putSub(t, svc, rc.srv.URL, AllKinds...)
	ev := sampleEvent(KindReviewStarted)
	svc.Enqueue(ev)
	svc.Deliver()
	if rc.count() != 1 {
		t.Fatalf("deliveries %d", rc.count())
	}
	mac := hmac.New(sha256.New, []byte("0123456789abcdef"))
	mac.Write(rc.bodies[0])
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := rc.heads[0].Get("X-Signature-256"); got != want {
		t.Fatalf("signature %q, want %q", got, want)
	}
	if rc.heads[0].Get("X-OCR-Event-Id") != ev.ID || rc.heads[0].Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", rc.heads[0])
	}
	var got map[string]any
	if err := json.Unmarshal(rc.bodies[0], &got); err != nil {
		t.Fatal(err)
	}
	if got["contract"] != "ocr-event v1" || got["id"] != ev.ID || got["headSha"] == nil {
		t.Fatalf("body %s", rc.bodies[0])
	}
	if files, _ := filepath.Glob(filepath.Join(svc.dir, "outbox", "*.json")); len(files) != 0 {
		t.Fatalf("outbox not empty: %v", files)
	}
}

func TestKindsFilter(t *testing.T) {
	rc := newReceiver(t, 200)
	svc, _ := newService(t, t.TempDir())
	putSub(t, svc, rc.srv.URL, KindChainFinished)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	svc.Enqueue(sampleEvent(KindChainFinished))
	svc.Deliver()
	if rc.count() != 1 {
		t.Fatalf("deliveries %d", rc.count())
	}
}

func TestNoSubscriptionWritesNothing(t *testing.T) {
	svc, _ := newService(t, t.TempDir())
	svc.Enqueue(sampleEvent(KindReviewStarted))
	if files, _ := filepath.Glob(filepath.Join(svc.dir, "outbox", "*.json")); len(files) != 0 {
		t.Fatalf("outbox %v", files)
	}
}

func TestRetryBackoffAndDrop(t *testing.T) {
	rc := newReceiver(t, 500)
	svc, clk := newService(t, t.TempDir())
	putSub(t, svc, rc.srv.URL, AllKinds...)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	svc.Deliver()
	svc.Deliver() // not due yet
	if rc.count() != 1 {
		t.Fatalf("attempts %d, want 1", rc.count())
	}
	clk.add(9 * time.Second)
	svc.Deliver()
	if rc.count() != 1 {
		t.Fatalf("retried before 10s: %d", rc.count())
	}
	clk.add(2 * time.Second)
	svc.Deliver()
	if rc.count() != 2 {
		t.Fatalf("attempts %d, want 2", rc.count())
	}
	// next gap is 30 s, then it succeeds
	rc.setStatus(200)
	clk.add(31 * time.Second)
	svc.Deliver()
	if rc.count() != 3 || svc.Pending() != 0 {
		t.Fatalf("attempts %d pending %d", rc.count(), svc.Pending())
	}
}

func TestClientErrorsAreDropped(t *testing.T) {
	for _, st := range []int{400, 401, 404, 422} {
		rc := newReceiver(t, st)
		svc, _ := newService(t, t.TempDir())
		putSub(t, svc, rc.srv.URL, AllKinds...)
		svc.Enqueue(sampleEvent(KindReviewStarted))
		svc.Deliver()
		if rc.count() != 1 || svc.Pending() != 0 {
			t.Fatalf("status %d: attempts %d pending %d", st, rc.count(), svc.Pending())
		}
	}
	for _, st := range []int{408, 429, 503, 302} {
		rc := newReceiver(t, st)
		svc, _ := newService(t, t.TempDir())
		putSub(t, svc, rc.srv.URL, AllKinds...)
		svc.Enqueue(sampleEvent(KindReviewStarted))
		svc.Deliver()
		if svc.Pending() != 1 {
			t.Fatalf("status %d: pending %d, want a retry", st, svc.Pending())
		}
	}
}

func TestMaxAgeDropsDelivery(t *testing.T) {
	rc := newReceiver(t, 500)
	svc, clk := newService(t, t.TempDir())
	putSub(t, svc, rc.srv.URL, AllKinds...)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	svc.Deliver()
	clk.add(25 * time.Hour)
	svc.Deliver()
	if svc.Pending() != 0 || rc.count() != 1 {
		t.Fatalf("pending %d attempts %d", svc.Pending(), rc.count())
	}
}

func TestPendingSurvivesRestart(t *testing.T) {
	rc := newReceiver(t, 500)
	dir := t.TempDir()
	svc, _ := newService(t, dir)
	putSub(t, svc, rc.srv.URL, AllKinds...)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	svc.Deliver()
	rc.setStatus(200)
	svc.Close()

	again, clk := newService(t, dir)
	if again.Pending() != 1 {
		t.Fatalf("pending after restart %d", again.Pending())
	}
	clk.add(time.Minute)
	again.Deliver()
	if again.Pending() != 0 || rc.count() != 2 {
		t.Fatalf("pending %d attempts %d", again.Pending(), rc.count())
	}
}

func TestDeleteSubscriptionDropsPending(t *testing.T) {
	rc := newReceiver(t, 500)
	svc, clk := newService(t, t.TempDir())
	putSub(t, svc, rc.srv.URL, AllKinds...)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	svc.Deliver()
	svc.DeleteSubscription("plane:test")
	clk.add(time.Hour)
	svc.Deliver()
	if svc.Pending() != 0 || rc.count() != 1 {
		t.Fatalf("pending %d attempts %d", svc.Pending(), rc.count())
	}
}

func TestSubscriptionFileIsPrivateAndHidesNothingStored(t *testing.T) {
	svc, _ := newService(t, t.TempDir())
	putSub(t, svc, "http://127.0.0.1:1/hook", KindChainFinished)
	path := filepath.Join(svc.dir, "subscriptions.json")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	sub, ok := svc.Subscription("plane:test")
	if !ok || sub.URL == "" {
		t.Fatalf("sub %+v", sub)
	}
	out, _ := json.Marshal(sub)
	if containsSecret(out) {
		t.Fatalf("secret leaks: %s", out)
	}
}

func containsSecret(b []byte) bool {
	return strings.Contains(string(b), "0123456789abcdef") || strings.Contains(string(b), "secret")
}

func TestSubscriptionValidation(t *testing.T) {
	svc, _ := newService(t, t.TempDir())
	good := SubscriptionInput{URL: "https://plane.test/hook", Secret: "0123456789abcdef", Kinds: []string{KindChainFinished}}
	bad := map[string]struct {
		consumer string
		in       SubscriptionInput
	}{
		"consumer with slash": {"a/b", good},
		"empty consumer":      {"", good},
		"relative url":        {"x", SubscriptionInput{URL: "/hook", Secret: good.Secret, Kinds: good.Kinds}},
		"ftp url":             {"x", SubscriptionInput{URL: "ftp://h/x", Secret: good.Secret, Kinds: good.Kinds}},
		"short secret":        {"x", SubscriptionInput{URL: good.URL, Secret: "short", Kinds: good.Kinds}},
		"long secret":         {"x", SubscriptionInput{URL: good.URL, Secret: string(make([]byte, 257)), Kinds: good.Kinds}},
		"no kinds":            {"x", SubscriptionInput{URL: good.URL, Secret: good.Secret}},
		"unknown kind":        {"x", SubscriptionInput{URL: good.URL, Secret: good.Secret, Kinds: []string{"nope"}}},
	}
	for name, c := range bad {
		if _, err := svc.PutSubscription(c.consumer, c.in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	first, err := svc.PutSubscription("plane:a.b-c_d", good)
	if err != nil {
		t.Fatal(err)
	}
	good.URL = "https://plane.test/other"
	second, err := svc.PutSubscription("plane:a.b-c_d", good)
	if err != nil || second.URL != good.URL || !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("upsert %+v %v", second, err)
	}
}

func TestSessionRowsPerChainAndResumeKeepsOneRow(t *testing.T) {
	dir := t.TempDir()
	svc, clk := newService(t, dir)
	review := Session{ID: "ocr:abc123abc123:r1:review", ChainID: "abc123abc123", Round: 1, Step: "review", Harness: "Codex",
		Provider: "gitlab", Repo: "vtc/nt", Number: 7, Branch: "fix/NT-12-x"}
	fix := review
	fix.ID, fix.Step, fix.Harness = "ocr:abc123abc123:r1:fix", "fix", "Claude Code"
	other := review
	other.ID, other.ChainID = "ocr:ffffffffffff:r1:review", "ffffffffffff"

	first, err := svc.BeginSession(review)
	if err != nil || first.Status != SessionRunning || !first.StartedAt.Equal(clk.now()) || first.Branch != "fix/NT-12-x" {
		t.Fatalf("begin %+v %v", first, err)
	}
	clk.add(time.Minute)
	if err := svc.AddHarnessSession(review.ID, "before-resume"); err != nil {
		t.Fatal(err)
	}
	again, err := svc.BeginSession(review)
	if err != nil || !again.StartedAt.Equal(first.StartedAt) || len(again.HarnessSessionIDs) != 1 {
		t.Fatalf("resume %+v %v", again, err)
	}
	clk.add(time.Minute)
	done, err := svc.EndSession(review.ID, SessionCompleted, SessionResult{Findings: 2})
	if err != nil || done.Status != SessionCompleted || done.Findings != 2 || !done.FinishedAt.Equal(clk.now()) {
		t.Fatalf("end %+v %v", done, err)
	}
	for _, id := range []string{"thread-1", "", "thread-2", "thread-1"} {
		if err := svc.AddHarnessSession(review.ID, id); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := svc.Session(review.ID); !reflect.DeepEqual(got.HarnessSessionIDs, []string{"before-resume", "thread-1", "thread-2"}) || got.FirstHarnessSessionID() != "before-resume" {
		t.Fatalf("harness ids %v", got.HarnessSessionIDs)
	}
	if err := svc.AddHarnessSession("ocr:missing:r1:fix", "x"); err == nil {
		t.Fatal("added an id to a missing session")
	}
	if _, err := svc.BeginSession(fix); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.Session(fix.ID); got.FirstHarnessSessionID() != "" {
		t.Fatalf("fix ids %v", got.HarnessSessionIDs)
	}
	if _, err := svc.EndSession(fix.ID, SessionFailed, SessionResult{Fixed: 1, CommitSHA: "abc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BeginSession(other); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.ChainSessions("abc123abc123")
	if err != nil || len(rows) != 2 || rows[0].Step != "review" || rows[1].Step != "fix" ||
		rows[1].Status != SessionFailed || rows[1].CommitSHA != "abc" || rows[1].Harness != "Claude Code" {
		t.Fatalf("rows %+v %v", rows, err)
	}
	svc.Close()
	reopened, _ := newService(t, dir)
	got, ok := reopened.Session(review.ID)
	if !ok || got.Status != SessionCompleted || got.Harness != "Codex" || got.Repo != "vtc/nt" || got.Number != 7 {
		t.Fatalf("reopened %+v %v", got, ok)
	}
	if _, err := reopened.EndSession("ocr:missing:r1:fix", SessionFailed, SessionResult{}); err == nil {
		t.Fatal("ended an unknown session")
	}
	if _, ok := reopened.Session("nope"); ok {
		t.Fatal("found a missing session")
	}
}

func TestMigrationsRunOnceAndRefuseANewerSchema(t *testing.T) {
	dir := t.TempDir()
	svc, _ := newService(t, dir)
	var v int
	if err := svc.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("version %d %v", v, err)
	}
	if _, err := svc.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	svc.Close()
	if _, err := New(dir, Options{}); err == nil {
		t.Fatal("opened a database from a newer build")
	}
}

func TestNilServiceIsInert(t *testing.T) {
	var svc *Service
	svc.Enqueue(sampleEvent(KindReviewStarted))
	if _, err := svc.BeginSession(Session{ID: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EndSession("x", SessionFailed, SessionResult{}); err != nil {
		t.Fatal(err)
	}
	svc.Close()
}

func TestWorkerDeliversInTheBackground(t *testing.T) {
	rc := newReceiver(t, 200)
	svc, err := New(t.TempDir(), Options{Poll: 10 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	putSub(t, svc, rc.srv.URL, AllKinds...)
	svc.Start()
	svc.Enqueue(sampleEvent(KindReviewStarted))
	deadline := time.Now().Add(3 * time.Second)
	for rc.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	svc.Close()
	svc.Close()
	if rc.count() != 1 {
		t.Fatalf("deliveries %d", rc.count())
	}
}

func TestEnqueueAfterCloseIsStoredAndSentAfterRestart(t *testing.T) {
	rc := newReceiver(t, 200)
	dir := t.TempDir()
	svc, _ := newService(t, dir)
	putSub(t, svc, rc.srv.URL, AllKinds...)
	svc.Start()
	svc.Close()
	svc.Enqueue(sampleEvent(KindChainFinished))
	if svc.Pending() != 1 {
		t.Fatalf("pending %d", svc.Pending())
	}
	again, _ := newService(t, dir)
	again.Deliver()
	if rc.count() != 1 || again.Pending() != 0 {
		t.Fatalf("attempts %d pending %d", rc.count(), again.Pending())
	}
}

func TestDeliveryKeepsEnqueueOrder(t *testing.T) {
	rc := newReceiver(t, 200)
	svc, _ := newService(t, t.TempDir())
	putSub(t, svc, rc.srv.URL, AllKinds...)
	kinds := []string{KindReviewStarted, KindReviewFinished, KindFixStarted, KindFixFinished, KindChainFinished}
	for _, k := range kinds {
		svc.Enqueue(sampleEvent(k))
	}
	svc.Deliver()
	for i, k := range kinds {
		var got Event
		if err := json.Unmarshal(rc.bodies[i], &got); err != nil || got.Kind != k {
			t.Fatalf("delivery %d is %q, want %q", i, got.Kind, k)
		}
	}
}

func TestASubscriptionChangedDuringTheSendIsUsedForTheNextOne(t *testing.T) {
	fresh := newReceiver(t, 200)
	var svc *Service
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		putSub(t, svc, fresh.srv.URL, AllKinds...)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(old.Close)
	svc, _ = newService(t, t.TempDir())
	putSub(t, svc, old.URL, AllKinds...)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	svc.Enqueue(sampleEvent(KindReviewFinished))
	svc.Deliver()
	// The second delivery of the pass already goes to the new URL; the
	// refused one waits for the next pass instead of being dropped.
	if fresh.count() != 1 || svc.Pending() != 1 {
		t.Fatalf("fresh %d pending %d", fresh.count(), svc.Pending())
	}
	svc.Deliver()
	if fresh.count() != 2 || svc.Pending() != 0 {
		t.Fatalf("fresh %d pending %d", fresh.count(), svc.Pending())
	}
}

func TestAnEventStoredAgainDuringTheSendIsKept(t *testing.T) {
	var svc *Service
	rc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		svc.Enqueue(sampleEvent(KindReviewStarted))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(rc.Close)
	svc, _ = newService(t, t.TempDir())
	putSub(t, svc, rc.URL, AllKinds...)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	svc.Deliver()
	if svc.Pending() != 1 {
		t.Fatalf("pending %d, want the newer delivery kept", svc.Pending())
	}
}

func TestOutboxKeepsFilesItCannotReadAndDropsBrokenOnes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data[1]")
	svc, _ := newService(t, dir)
	putSub(t, svc, "http://127.0.0.1:1/hook", AllKinds...)
	svc.Enqueue(sampleEvent(KindReviewStarted))
	if svc.Pending() != 1 {
		t.Fatalf("pending %d in a directory with glob characters", svc.Pending())
	}
	// A link to a directory is no directory entry to ReadDir, yet ReadFile
	// fails on it, also for root.
	unreadable := filepath.Join(dir, "outbox", "unreadable.json")
	if err := os.Symlink(dir, unreadable); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outbox", "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if svc.Pending() != 1 {
		t.Fatalf("pending %d", svc.Pending())
	}
	if _, err := os.Stat(filepath.Join(dir, "outbox", "broken.json")); !os.IsNotExist(err) {
		t.Fatalf("broken file kept: %v", err)
	}
	if _, err := os.Lstat(unreadable); err != nil {
		t.Fatalf("unreadable file dropped: %v", err)
	}
}
