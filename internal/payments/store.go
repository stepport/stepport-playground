package payments

import (
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"sync"
)

type request struct {
	CustomerID string `json:"customerId"`
	Amount     int64  `json:"amount"`
	Currency   string `json:"currency"`
}

type payment struct {
	ID string `json:"id"`
	request
	Status      string `json:"status"`
	Description string `json:"description,omitempty"`
}

// Each handler owns its store. Disposing of the handler resets only its data.
type store struct {
	mu       sync.RWMutex
	entries  map[string]payment
	attempts map[string]*attempt
	refunds  map[string]*refundRecord
}

func newPayment(input request, decision string) payment {
	return payment{ID: newUUID(), request: input, Status: decision}
}

func newUUID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func (s *store) record(p payment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]payment)
	}
	s.entries[p.ID] = p
}

func (s *store) lookup(id string) (payment, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.entries[id]
	return p, ok
}

// An attempt holds the original result independently of later updates and
// deletion. Closing done publishes the result to all waiting requests.
type attempt struct {
	input  request
	done   chan struct{}
	result creation
}

func (s *store) reserve(key string, input request) (entry *attempt, existing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.attempts[key]; entry != nil {
		return entry, true
	}
	if s.attempts == nil {
		s.attempts = make(map[string]*attempt)
	}
	entry = &attempt{input: input, done: make(chan struct{})}
	s.attempts[key] = entry
	return entry, false
}

func (s *store) complete(key string, entry *attempt, result creation, bankCalled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !bankCalled {
		delete(s.attempts, key)
	}
	entry.result = result
	close(entry.done)
}

func (s *store) list(customer string, statuses []string) []payment {
	result := []payment{}
	s.mu.RLock()
	for _, p := range s.entries {
		if customer != "" && customer != p.CustomerID {
			continue
		}
		if len(statuses) == 0 || slices.Contains(statuses, p.Status) {
			result = append(result, p)
		}
	}
	s.mu.RUnlock()
	slices.SortFunc(result, func(a, b payment) int { return strings.Compare(a.ID, b.ID) })
	return result
}

// Compare and commit in one critical section, including unconditional writes.
func (s *store) describe(id, text string, tags []string) (payment, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.entries[id]
	if !ok {
		return payment{}, "PAYMENT_NOT_FOUND"
	}
	if len(tags) > 0 {
		_, tag := representation(p, fullType)
		match, ok := condition(tags, tag, true)
		if !ok {
			return payment{}, "INVALID_REQUEST"
		}
		if !match {
			return payment{}, "PRECONDITION_FAILED"
		}
	}
	p.Description = text
	s.entries[id] = p
	return p, ""
}

func (s *store) refund(id string) (payment, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refundLocked(id)
}

// HTTP refunds and AMQP commands share this single compare-and-commit.
// The caller holds mu through any accompanying command record update.
func (s *store) refundLocked(id string) (payment, string) {
	p, ok := s.entries[id]
	switch {
	case !ok:
		return payment{}, "PAYMENT_NOT_FOUND"
	case p.Status == "REFUNDED":
		return payment{}, "ALREADY_REFUNDED"
	case p.Status != "AUTHORIZED":
		return payment{}, "NOT_AUTHORIZED"
	}
	p.Status = "REFUNDED"
	s.entries[id] = p
	return p, ""
}

func (s *store) remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.entries[id]
	delete(s.entries, id)
	return ok
}
