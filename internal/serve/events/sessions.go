// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package events

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, no cgo
)

// Session states.
const (
	SessionRunning   = "running"
	SessionCompleted = "completed"
	SessionFailed    = "failed"
)

// Session is one review or fix step as OCR records it. ID names the step
// (see SessionID). HarnessSessionIDs are the session ids the CLI runs of the
// step reported, in the order they came: a review in batches has one per
// batch. A run whose CLI gave no id adds none. OCR keeps no prompt or
// transcript; the harness session ids lead to them.
type Session struct {
	ID         string    `json:"id"`
	Provider   string    `json:"provider"`
	Repo       string    `json:"repo"`
	Number     int       `json:"number"`
	Branch     string    `json:"branch"`
	ChainID    string    `json:"chainId"`
	Round      int       `json:"round"`
	Step       string    `json:"step"`
	Harness    string    `json:"harness"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
	Findings   int       `json:"findings"`
	Fixed      int       `json:"fixed"`
	CommitSHA  string    `json:"commitSha"`

	HarnessSessionIDs []string `json:"harnessSessionIds"`
}

// FirstHarnessSessionID is the id the events show as the session id of the
// step, or empty when no run gave one.
func (s Session) FirstHarnessSessionID() string {
	if len(s.HarnessSessionIDs) == 0 {
		return ""
	}
	return s.HarnessSessionIDs[0]
}

// SessionResult is what a finished step adds to its session.
type SessionResult struct {
	Findings  int
	Fixed     int
	CommitSHA string
}

// migrations run in order; the position in the list is the schema version,
// kept in PRAGMA user_version. Add to the end, never edit an entry.
var migrations = []string{
	`CREATE TABLE sessions (
		id          TEXT PRIMARY KEY,
		provider    TEXT NOT NULL,
		repo        TEXT NOT NULL,
		number      INTEGER NOT NULL,
		branch      TEXT NOT NULL DEFAULT '',
		chain_id    TEXT NOT NULL,
		round       INTEGER NOT NULL,
		step        TEXT NOT NULL CHECK (step IN ('review', 'fix')),
		harness     TEXT NOT NULL,
		status      TEXT NOT NULL CHECK (status IN ('running', 'completed', 'failed')),
		started_at  INTEGER NOT NULL,
		finished_at INTEGER NOT NULL DEFAULT 0,
		findings    INTEGER NOT NULL DEFAULT 0,
		fixed       INTEGER NOT NULL DEFAULT 0,
		commit_sha  TEXT NOT NULL DEFAULT '',
		harness_session_ids TEXT NOT NULL DEFAULT '[]'
	)`,
	`CREATE INDEX sessions_chain ON sessions (chain_id, round, step)`,
	`CREATE INDEX sessions_pr ON sessions (provider, repo, number)`,
}

func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	// One connection keeps writes ordered and the file private to this
	// process; the load is a few rows per round.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return db, nil
}

func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this build (%d)", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		// PRAGMA takes no bound parameter; the value is a loop counter.
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromUnixNano(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

const sessionColumns = `id, provider, repo, number, branch, chain_id, round, step, harness, status,
	started_at, finished_at, findings, fixed, commit_sha, harness_session_ids`

type rowScanner interface{ Scan(...any) error }

func scanSession(r rowScanner) (Session, error) {
	var s Session
	var started, finished int64
	var ids string
	err := r.Scan(&s.ID, &s.Provider, &s.Repo, &s.Number, &s.Branch, &s.ChainID, &s.Round, &s.Step, &s.Harness,
		&s.Status, &started, &finished, &s.Findings, &s.Fixed, &s.CommitSHA, &ids)
	s.StartedAt, s.FinishedAt = fromUnixNano(started), fromUnixNano(finished)
	if err == nil {
		err = json.Unmarshal([]byte(ids), &s.HarnessSessionIDs)
	}
	return s, err
}

// BeginSession records a running session. A step that runs again after a
// restart updates its row and keeps the start time of the first run.
func (s *Service) BeginSession(in Session) (Session, error) {
	if s == nil {
		return in, nil
	}
	_, err := s.db.Exec(`INSERT INTO sessions (id, provider, repo, number, branch, chain_id, round, step, harness, status, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'running', ?)
		ON CONFLICT(id) DO UPDATE SET harness = excluded.harness, branch = excluded.branch,
			status = 'running', finished_at = 0, findings = 0, fixed = 0, commit_sha = ''`,
		in.ID, in.Provider, in.Repo, in.Number, in.Branch, in.ChainID, in.Round, in.Step, in.Harness, unixNano(s.now()))
	if err != nil {
		return in, err
	}
	out, _ := s.Session(in.ID)
	return out, nil
}

// AddHarnessSession records the session id of one CLI run of a step. An empty
// id or one that is already recorded changes nothing. It is safe to call
// from several goroutines.
func (s *Service) AddHarnessSession(id, harnessID string) error {
	if s == nil || harnessID == "" {
		return nil
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	cur, ok := s.Session(id)
	if !ok {
		return fmt.Errorf("session %s: %w", id, sql.ErrNoRows)
	}
	if slices.Contains(cur.HarnessSessionIDs, harnessID) {
		return nil
	}
	b, _ := json.Marshal(append(cur.HarnessSessionIDs, harnessID))
	_, err := s.db.Exec(`UPDATE sessions SET harness_session_ids = ? WHERE id = ?`, string(b), id)
	return err
}

// EndSession closes a session as completed or failed.
func (s *Service) EndSession(id, status string, res SessionResult) (Session, error) {
	if s == nil {
		return Session{}, nil
	}
	r, err := s.db.Exec(`UPDATE sessions SET status = ?, finished_at = ?, findings = ?, fixed = ?, commit_sha = ? WHERE id = ?`,
		status, unixNano(s.now()), res.Findings, res.Fixed, res.CommitSHA, id)
	if err != nil {
		return Session{}, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return Session{}, fmt.Errorf("session %s: %w", id, sql.ErrNoRows)
	}
	out, _ := s.Session(id)
	return out, nil
}

// Session returns the recorded session with id.
func (s *Service) Session(id string) (Session, bool) {
	if s == nil {
		return Session{}, false
	}
	out, err := scanSession(s.db.QueryRow(`SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, id))
	return out, err == nil
}

// ChainSessions lists the sessions of a chain in the order of its steps.
func (s *Service) ChainSessions(chainID string) ([]Session, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT `+sessionColumns+` FROM sessions WHERE chain_id = ? ORDER BY round, step DESC`, chainID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, errors.Join(rows.Err())
}
