// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"time"
)

const subscriptionsFile = "subscriptions.json"

var consumerRE = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)

// ErrInvalid marks a subscription that failed validation.
var ErrInvalid = errors.New("invalid subscription")

// SubscriptionInput is what a consumer sends to register itself.
type SubscriptionInput struct {
	URL    string   `json:"url"`
	Secret string   `json:"secret"`
	Kinds  []string `json:"kinds"`
}

// Subscription is a registered consumer as it is shown back. It carries no
// secret.
type Subscription struct {
	Consumer  string    `json:"consumer"`
	URL       string    `json:"url"`
	Kinds     []string  `json:"kinds"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type storedSubscription struct {
	Subscription
	Secret string `json:"secret"`
}

func validConsumer(c string) error {
	if !consumerRE.MatchString(c) {
		return fmt.Errorf("%w: consumer must match %s", ErrInvalid, consumerRE)
	}
	return nil
}

func (in SubscriptionInput) validate() error {
	u, err := url.Parse(in.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: url must be an absolute http or https URL", ErrInvalid)
	}
	if n := len(in.Secret); n < 16 || n > 256 {
		return fmt.Errorf("%w: secret must be 16 to 256 characters", ErrInvalid)
	}
	if len(in.Kinds) == 0 {
		return fmt.Errorf("%w: kinds must not be empty", ErrInvalid)
	}
	for _, k := range in.Kinds {
		if !slices.Contains(AllKinds, k) {
			return fmt.Errorf("%w: unknown kind %q", ErrInvalid, k)
		}
	}
	return nil
}

func (s *Service) loadSubscriptions() error {
	b, err := os.ReadFile(filepath.Join(s.dir, subscriptionsFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	return json.Unmarshal(b, &s.subs)
}

func (s *Service) saveSubscriptionsLocked() error {
	b, err := json.MarshalIndent(s.subs, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.dir, subscriptionsFile), b)
}

// PutSubscription creates or replaces the subscription of consumer.
func (s *Service) PutSubscription(consumer string, in SubscriptionInput) (Subscription, error) {
	if err := validConsumer(consumer); err != nil {
		return Subscription{}, err
	}
	if err := in.validate(); err != nil {
		return Subscription{}, err
	}
	kinds := slices.Clone(in.Kinds)
	sort.Strings(kinds)
	kinds = slices.Compact(kinds)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	rec := storedSubscription{Secret: in.Secret, Subscription: Subscription{
		Consumer: consumer, URL: in.URL, Kinds: kinds, CreatedAt: now, UpdatedAt: now}}
	if prev, ok := s.subs[consumer]; ok {
		rec.CreatedAt = prev.CreatedAt
	}
	old, had := s.subs[consumer]
	s.subs[consumer] = rec
	if err := s.saveSubscriptionsLocked(); err != nil {
		if had {
			s.subs[consumer] = old
		} else {
			delete(s.subs, consumer)
		}
		return Subscription{}, err
	}
	return rec.Subscription, nil
}

// Subscription returns the subscription of consumer, without its secret.
func (s *Service) Subscription(consumer string) (Subscription, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.subs[consumer]
	return rec.Subscription, ok
}

// DeleteSubscription removes the subscription of consumer and drops its
// pending deliveries. An unknown consumer is not an error.
func (s *Service) DeleteSubscription(consumer string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.subs[consumer]; ok {
		old := s.subs[consumer]
		delete(s.subs, consumer)
		if err := s.saveSubscriptionsLocked(); err != nil {
			s.subs[consumer] = old
			return err
		}
	}
	return s.dropPendingLocked(consumer)
}
