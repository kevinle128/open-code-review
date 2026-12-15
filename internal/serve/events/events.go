// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

// Package events delivers signed review events to subscribers and keeps the
// review and fix sessions that the events point to. Everything is kept in
// files of the data directory: subscriptions, pending deliveries and
// sessions.
package events

import (
	"fmt"
	"time"
)

// Contract is the name and version of the event envelope.
const Contract = "ocr-event v1"

// Event kinds.
const (
	KindReviewStarted  = "review.started"
	KindReviewFinished = "review.finished"
	KindFixStarted     = "fix.started"
	KindFixFinished    = "fix.finished"
	KindChainFinished  = "chain.finished"
)

// AllKinds lists the kinds a subscription may choose.
var AllKinds = []string{KindReviewStarted, KindReviewFinished, KindFixStarted, KindFixFinished, KindChainFinished}

// Step status values of a finished review or fix step.
const (
	StatusDone     = "done"
	StatusFailed   = "failed"
	StatusTimedOut = "timed_out"
)

// Chain results.
const (
	ResultPassed      = "passed"
	ResultNeedsPerson = "needs_person"
	ResultFailed      = "failed"
)

// Chain says where in its chain an event happened.
type Chain struct {
	Round     int       `json:"round"`
	MaxRounds int       `json:"maxRounds"`
	StartedAt time.Time `json:"startedAt"`
}

// Event is the envelope of every event. Data is one of the data types of
// this file, by kind.
type Event struct {
	Contract   string    `json:"contract"`
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	OccurredAt time.Time `json:"occurredAt"`
	Provider   string    `json:"provider"`
	Repo       string    `json:"repo"`
	Number     int       `json:"number"`
	Branch     string    `json:"branch"`
	HeadSHA    string    `json:"headSha"`
	Chain      Chain     `json:"chain"`
	Data       any       `json:"data"`
}

// EventID is the id of the event of a kind in a round of a chain. A round
// that runs again after a restart sends the same id.
func EventID(chainID string, round int, kind string) string {
	return fmt.Sprintf("ocr:%s:r%d:%s", chainID, round, kind)
}

// SessionID is the key of the session row of a step ("review" or "fix"). It
// is not the session id that events show: that is the id of the CLI run.
func SessionID(chainID string, round int, step string) string {
	return fmt.Sprintf("ocr:%s:r%d:%s", chainID, round, step)
}

// SessionID of a started event is empty: the CLI gives its session id when
// the run ends. A finished event carries the first id in SessionID and all
// ids in SessionIDs.
type ReviewStartedData struct {
	SessionID string `json:"sessionId"`
	Harness   string `json:"harness"`
	Scope     string `json:"scope"`
}

type ReviewFinishedData struct {
	SessionID  string    `json:"sessionId"`
	SessionIDs []string  `json:"sessionIds"`
	Harness    string    `json:"harness"`
	Findings   int       `json:"findings"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	Status     string    `json:"status"`
	ReportOnly bool      `json:"reportOnly"`
}

type FixStartedData struct {
	SessionID string `json:"sessionId"`
	Harness   string `json:"harness"`
}

type FixFinishedData struct {
	SessionID  string    `json:"sessionId"`
	SessionIDs []string  `json:"sessionIds"`
	Harness    string    `json:"harness"`
	Fixed      int       `json:"fixed"`
	CommitSHA  string    `json:"commitSha"`
	CommitURL  string    `json:"commitUrl"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	Status     string    `json:"status"`
}

type ChainFinishedData struct {
	Result     string    `json:"result"`
	Reason     string    `json:"reason"`
	Rounds     int       `json:"rounds"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	HeadSHA    string    `json:"headSha"`
}
