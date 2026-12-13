package services

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	defaultEventWSTicketTTL = 30 * time.Second
	maxEventWSTickets       = 2048
)

type eventWSTicketEntry struct {
	subject   string
	expiresAt time.Time
}

// EventWSTicketStore issues short-lived, single-use opaque tickets so browser
// WebSocket upgrades do not need to carry long-lived JWTs in URL query strings.
type EventWSTicketStore struct {
	mu      sync.Mutex
	ttl     time.Duration
	maxSize int
	tickets map[string]eventWSTicketEntry
	now     func() time.Time
}

func NewEventWSTicketStore(ttl time.Duration, maxSize int) *EventWSTicketStore {
	if ttl <= 0 {
		ttl = defaultEventWSTicketTTL
	}
	if maxSize <= 0 {
		maxSize = maxEventWSTickets
	}
	return &EventWSTicketStore{
		ttl:     ttl,
		maxSize: maxSize,
		tickets: make(map[string]eventWSTicketEntry),
		now:     time.Now,
	}
}

func (s *EventWSTicketStore) Issue(subject string) (string, int64, error) {
	if s == nil {
		return "", 0, errors.New("websocket ticket store unavailable")
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", 0, err
	}
	ticket := hex.EncodeToString(buf)
	now := s.currentTime()
	expiresAt := now.Add(s.ttl)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(now)
	for len(s.tickets) >= s.maxSize {
		for k := range s.tickets {
			delete(s.tickets, k)
			break
		}
	}
	s.tickets[ticket] = eventWSTicketEntry{
		subject:   strings.TrimSpace(subject),
		expiresAt: expiresAt,
	}
	return ticket, expiresAt.UnixMilli(), nil
}

func (s *EventWSTicketStore) Consume(ticket string) (string, bool) {
	if s == nil {
		return "", false
	}
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return "", false
	}
	now := s.currentTime()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.tickets[ticket]
	if !ok {
		return "", false
	}
	delete(s.tickets, ticket)
	if !entry.expiresAt.After(now) {
		return "", false
	}
	return entry.subject, true
}

func (s *EventWSTicketStore) sweepLocked(now time.Time) {
	for key, entry := range s.tickets {
		if !entry.expiresAt.After(now) {
			delete(s.tickets, key)
		}
	}
}

func (s *EventWSTicketStore) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

var DefaultEventWSTicketStore = NewEventWSTicketStore(defaultEventWSTicketTTL, maxEventWSTickets)
