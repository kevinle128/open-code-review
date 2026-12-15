// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package events

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DBFile is the SQLite file of the session history, in the data directory.
const DBFile = "ocr.db"

const (
	// maxAge is how long a delivery is retried before it is dropped.
	maxAge         = 24 * time.Hour
	deliverTimeout = 10 * time.Second
	defaultPoll    = time.Second
)

// defaultBackoff is the wait after the first, second, ... failed attempt;
// the last value repeats.
var defaultBackoff = []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// Options tune a Service. The zero value is right for production.
type Options struct {
	Now    func() time.Time
	Logger *slog.Logger
	// Poll is how often the worker looks for deliveries that are due.
	Poll time.Duration
}

// Service keeps the subscriptions, the outbox and the sessions in dir. A nil
// *Service accepts every call and does nothing, so a server without one
// needs no checks.
type Service struct {
	dir     string
	now     func() time.Time
	log     *slog.Logger
	poll    time.Duration
	backoff []time.Duration
	client  *http.Client

	db *sql.DB
	// sessMu makes the read and write of one session row a single step.
	sessMu sync.Mutex

	// deliverMu keeps a manual Deliver from sending what the worker sends.
	deliverMu sync.Mutex

	mu   sync.Mutex
	subs map[string]storedSubscription
	// seq orders deliveries: it is the clock-free order of Enqueue calls.
	seq uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

// New opens the service in dir and keeps the deliveries that an earlier run
// left pending. Call Start to run the worker.
func New(dir string, opt Options) (*Service, error) {
	if dir == "" {
		return nil, errors.New("events: a data directory is required")
	}
	for _, d := range []string{dir, filepath.Join(dir, "outbox")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	s := &Service{dir: dir, now: opt.Now, log: opt.Logger, poll: opt.Poll, backoff: defaultBackoff,
		subs: map[string]storedSubscription{}}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.poll <= 0 {
		s.poll = defaultPoll
	}
	s.client = &http.Client{Timeout: deliverTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if err := s.loadSubscriptions(); err != nil {
		return nil, fmt.Errorf("read subscriptions: %w", err)
	}
	db, err := openDB(filepath.Join(dir, DBFile))
	if err != nil {
		return nil, err
	}
	s.db = db
	for _, d := range s.loadOutboxLocked() {
		s.seq = max(s.seq, d.Seq)
	}
	return s, nil
}

// delivery is one pending file of the outbox. The secret and the URL are not
// kept in it: they come from the subscription when the delivery is sent, so
// a changed or deleted subscription takes effect at once.
type delivery struct {
	Consumer  string    `json:"consumer"`
	EventID   string    `json:"eventId"`
	Body      string    `json:"body"`
	Seq       uint64    `json:"seq"`
	CreatedAt time.Time `json:"createdAt"`
	NextAt    time.Time `json:"nextAt"`
	Attempts  int       `json:"attempts"`

	path string
}

func (s *Service) outboxPath(consumer, eventID string) string {
	sum := sha256.Sum256([]byte(consumer + "\x00" + eventID))
	return filepath.Join(s.dir, "outbox", hex.EncodeToString(sum[:12])+".json")
}

// Enqueue writes the event to disk for every subscription that chose its
// kind. It never waits for the network and never fails the caller: a write
// error is logged. It is not gated by the worker, so an event raised while
// the server shuts down is still stored and sent after the restart.
func (s *Service) Enqueue(ev Event) {
	if s == nil {
		return
	}
	ev.Contract = Contract
	body, err := json.Marshal(ev)
	if err != nil {
		s.log.Error("encode event", "event", ev.ID, "error", err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for consumer, sub := range s.subs {
		if !contains(sub.Kinds, ev.Kind) {
			continue
		}
		s.seq++
		d := delivery{Consumer: consumer, EventID: ev.ID, Body: string(body), Seq: s.seq, CreatedAt: now, NextAt: now}
		b, _ := json.Marshal(d)
		if err := writeFileAtomic(s.outboxPath(consumer, ev.ID), b); err != nil {
			s.log.Error("store event delivery", "event", ev.ID, "consumer", consumer, "error", err.Error())
		}
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Service) loadOutboxLocked() []delivery {
	dir := filepath.Join(s.dir, "outbox")
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.log.Error("read event outbox", "error", err.Error())
		return nil
	}
	out := make([]delivery, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		f := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(f)
		if err != nil {
			// A read can fail for a moment, as when no file descriptor is
			// free; the delivery stays for the next pass.
			if !errors.Is(err, os.ErrNotExist) {
				s.log.Warn("read delivery file", "file", e.Name(), "error", err.Error())
			}
			continue
		}
		var d delivery
		if json.Unmarshal(b, &d) != nil {
			s.log.Warn("drop unreadable delivery file", "file", e.Name())
			_ = os.Remove(f)
			continue
		}
		d.path = f
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq < out[j].Seq
		}
		return out[i].path < out[j].path
	})
	return out
}

// Pending counts the deliveries that wait in the outbox.
func (s *Service) Pending() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.loadOutboxLocked())
}

func (s *Service) dropPendingLocked(consumer string) error {
	var errs []error
	for _, d := range s.loadOutboxLocked() {
		if d.Consumer == consumer {
			if err := os.Remove(d.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Service) delay(attempts int) time.Duration {
	i := attempts - 1
	if i < 0 {
		i = 0
	}
	if i >= len(s.backoff) {
		i = len(s.backoff) - 1
	}
	return s.backoff[i]
}

type target struct {
	d      delivery
	url    string
	secret string
}

// due lists the deliveries to send now. A delivery that is too old or whose
// subscription is gone is dropped here.
func (s *Service) due() []target {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []target
	for _, d := range s.loadOutboxLocked() {
		sub, ok := s.subs[d.Consumer]
		switch {
		case !ok:
			_ = os.Remove(d.path)
		case now.Sub(d.CreatedAt) > maxAge:
			s.log.Warn("event delivery dropped: too old", "event", d.EventID, "consumer", d.Consumer, "attempts", d.Attempts)
			_ = os.Remove(d.path)
		case !d.NextAt.After(now):
			out = append(out, target{d: d, url: sub.URL, secret: sub.Secret})
		}
	}
	return out
}

// Deliver sends every delivery that is due, one after the other.
func (s *Service) Deliver() {
	if s == nil {
		return
	}
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	for _, t := range s.due() {
		if s.ctx.Err() != nil {
			return
		}
		if cur, ok := s.current(t); ok {
			s.attempt(cur)
		}
	}
}

// current rereads a due delivery and its subscription right before the send:
// an earlier send of the same pass can take seconds, in which the
// subscription may change or go and the event may be stored again.
func (s *Service) current(t target) (target, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[t.d.Consumer]
	if !ok {
		return t, false
	}
	if d, ok := readDelivery(t.d.path); !ok || d.Seq != t.d.Seq {
		return t, false
	}
	t.url, t.secret = sub.URL, sub.Secret
	return t, true
}

func readDelivery(path string) (delivery, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return delivery{}, false
	}
	var d delivery
	if json.Unmarshal(b, &d) != nil {
		return delivery{}, false
	}
	d.path = path
	return d, true
}

func (s *Service) attempt(t target) {
	status, err := s.send(t)
	s.mu.Lock()
	defer s.mu.Unlock()
	// While the request ran, the subscription may have been deleted or the
	// event stored again as a newer delivery in the same file.
	sub, ok := s.subs[t.d.Consumer]
	if d, found := readDelivery(t.d.path); !ok || !found || d.Seq != t.d.Seq {
		return
	}
	switch {
	case err == nil && status >= 200 && status < 300:
		_ = os.Remove(t.d.path)
	case sub.URL != t.url || sub.Secret != t.secret:
		// The failure came from the old URL or secret: send again at once
		// with the new ones.
		t.d.NextAt = s.now()
		b, _ := json.Marshal(t.d)
		if werr := writeFileAtomic(t.d.path, b); werr != nil {
			s.log.Error("update event delivery", "event", t.d.EventID, "error", werr.Error())
		}
	case err == nil && status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		s.log.Warn("event delivery dropped: the receiver refused it", "event", t.d.EventID, "consumer", t.d.Consumer, "status", status)
		_ = os.Remove(t.d.path)
	default:
		t.d.Attempts++
		t.d.NextAt = s.now().Add(s.delay(t.d.Attempts))
		b, _ := json.Marshal(t.d)
		if werr := writeFileAtomic(t.d.path, b); werr != nil {
			s.log.Error("update event delivery", "event", t.d.EventID, "error", werr.Error())
		}
		reason := fmt.Sprintf("status %d", status)
		if err != nil {
			reason = err.Error()
		}
		s.log.Warn("event delivery failed; it will be retried", "event", t.d.EventID, "consumer", t.d.Consumer,
			"attempts", t.d.Attempts, "reason", reason)
	}
}

func (s *Service) send(t target) (int, error) {
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, t.url, strings.NewReader(t.d.Body))
	if err != nil {
		return 0, err
	}
	mac := hmac.New(sha256.New, []byte(t.secret))
	mac.Write([]byte(t.d.Body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-OCR-Event-Id", t.d.EventID)
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, nil
}

// Start runs the delivery worker until Close.
func (s *Service) Start() {
	if s == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(s.poll)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
				s.Deliver()
			}
		}
	}()
}

// Close stops the worker. Deliveries that are still pending stay on disk.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		s.cancel()
		s.wg.Wait()
		_ = s.db.Close()
	})
}
