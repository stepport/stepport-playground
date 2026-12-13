package payments

import (
	"crypto/rand"
	"fmt"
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
	Status string `json:"status"`
}

// Each handler owns its store. Disposing of the handler resets only its data.
type store struct {
	mu      sync.RWMutex
	entries map[string]payment
}

func (s *store) record(input request, decision string) payment {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	key := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	p := payment{ID: key, request: input, Status: decision}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]payment)
	}
	s.entries[key] = p
	return p
}

func (s *store) lookup(id string) (payment, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.entries[id]
	return p, ok
}
