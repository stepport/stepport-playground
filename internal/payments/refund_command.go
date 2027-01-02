package payments

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	maxCommands = 1024
	maxAttempts = 16
	refundRoute = "payment.refund.v1"
)

var commandUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Keep only validated IDs, dispositions and counts. A trace identifies a
// transport request, not the business operation. No headers or bodies survive.
type refundRecord struct {
	CommandID string          `json:"commandId"`
	Effects   int             `json:"effects"`
	Attempts  []refundAttempt `json:"attempts"`

	target, result, fault string
	overflow              bool
}

type refundAttempt struct {
	Sequence    int    `json:"sequence"`
	Redelivered bool   `json:"redelivered"`
	Result      string `json:"result"`
	PaymentID   string `json:"paymentId,omitempty"`
}

type settlement uint8

const (
	rejectCommand settlement = iota
	ackCommand
	retryCommand
	interruptCommand
)

// Accept exactly one paymentId, including its spelling. Unmarshalling directly
// into a struct would silently accept duplicate and case-insensitive fields.
func refundTarget(d amqp.Delivery) string {
	if d.Exchange != "payment.commands" || d.RoutingKey != refundRoute ||
		d.Type != refundRoute || d.ContentType != "application/json" || d.Headers["schemaVersion"] != int32(1) ||
		len(d.CorrelationId) > 255 || strings.TrimSpace(d.CorrelationId) == "" || !utf8.ValidString(d.CorrelationId) ||
		strings.IndexFunc(d.CorrelationId, unicode.IsControl) >= 0 || len(d.Body) > maxBody {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(d.Body))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return ""
	}
	key, err := dec.Token()
	var id string
	if err != nil || key != "paymentId" || dec.Decode(&id) != nil || !commandUUID.MatchString(id) {
		return ""
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') {
		return ""
	}
	if _, err = dec.Token(); err != io.EOF {
		return ""
	}
	return id
}

// The caller holds mu. Neither a new command nor an armed fault can evict
// a previous identity. All state expires together when this handler stops.
func (s *store) reserveRefund(id string) *refundRecord {
	if previous := s.refunds[id]; previous != nil {
		return previous
	}
	if len(s.refunds) >= maxCommands {
		return nil
	}
	if s.refunds == nil {
		s.refunds = make(map[string]*refundRecord)
	}
	r := &refundRecord{CommandID: id}
	s.refunds[id] = r
	return r
}

func (s *store) processRefund(d amqp.Delivery) settlement {
	if !commandUUID.MatchString(d.MessageId) {
		return rejectCommand
	}
	target := refundTarget(d)
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.reserveRefund(d.MessageId)
	if r == nil {
		return rejectCommand
	}

	result, action := r.decide(s, target)
	if len(r.Attempts) == maxAttempts {
		r.overflow = true
	} else {
		r.Attempts = append(r.Attempts, refundAttempt{
			Sequence: len(r.Attempts) + 1, Redelivered: d.Redelivered, Result: result, PaymentID: target,
		})
	}
	return action
}

// Decide, apply and record under the payment lock before any broker I/O.
// A lost acknowledgement cannot turn a replay into a second transition.
func (r *refundRecord) decide(s *store, target string) (string, settlement) {
	switch {
	case target == "":
		if r.result == "" {
			r.result = "INVALID_COMMAND"
		}
		return "INVALID_COMMAND", rejectCommand
	case r.result != "" && r.target != target:
		return "ID_CONFLICT", rejectCommand
	case r.result == "APPLIED":
		return "DUPLICATE", ackCommand
	case r.result == "RETRY":
		r.result = "EXHAUSTED"
		return r.result, rejectCommand
	case r.result != "":
		return r.result, rejectCommand
	}
	r.target = target
	if r.fault == "exhaust" {
		r.result = "RETRY"
		return r.result, retryCommand
	}
	if _, code := s.refundLocked(target); code != "" {
		r.result = code
		return code, rejectCommand
	}
	r.result = "APPLIED"
	r.Effects++
	if r.fault == "redeliver" {
		return r.result, interruptCommand
	}
	return r.result, ackCommand
}

func (s *Handler) registerRefundControls(token string) {
	const path = "/test/rabbitmq/commands/{id}"
	s.mux.HandleFunc("GET "+path, protectWith(token, s.refundEvidence))
	s.mux.HandleFunc("POST "+path+"/fault", protectWith(token, s.armRefundFault))
}

func validControl(r *http.Request) bool {
	return r.URL.RawQuery == "" && !r.URL.ForceQuery && commandUUID.MatchString(r.PathValue("id"))
}

func (s *Handler) armRefundFault(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Fault string `json:"fault"`
	}
	if !decodeRequest(w, r, &body) {
		return
	}
	if !validControl(r) || (body.Fault != "redeliver" && body.Fault != "exhaust") {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	id := r.PathValue("id")
	s.payments.mu.Lock()
	exists := s.payments.refunds[id] != nil
	record := s.payments.reserveRefund(id)
	if !exists && record != nil {
		record.fault = body.Fault
	}
	s.payments.mu.Unlock()
	switch {
	case exists:
		fail(w, http.StatusConflict, "COMMAND_EXISTS")
	case record == nil:
		fail(w, http.StatusServiceUnavailable, "COMMAND_LIMIT")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Handler) refundEvidence(w http.ResponseWriter, r *http.Request) {
	if !validControl(r) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.payments.mu.RLock()
	var snapshot refundRecord
	record := s.payments.refunds[r.PathValue("id")]
	full := len(s.payments.refunds) >= maxCommands
	if record != nil {
		snapshot = *record
		snapshot.Attempts = slices.Clone(record.Attempts)
	}
	s.payments.mu.RUnlock()
	switch {
	case record == nil && full:
		fail(w, http.StatusServiceUnavailable, "COMMAND_LIMIT")
	case snapshot.overflow:
		fail(w, http.StatusServiceUnavailable, "EVIDENCE_OVERFLOW")
	case len(snapshot.Attempts) == 0:
		fail(w, http.StatusNotFound, "COMMAND_NOT_FOUND")
	default:
		respond(w, http.StatusOK, snapshot)
	}
}
