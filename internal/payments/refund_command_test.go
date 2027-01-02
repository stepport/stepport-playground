package payments

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

func refundDelivery(target string) amqp.Delivery {
	return amqp.Delivery{
		Exchange: "payment.commands", RoutingKey: "payment.refund.v1", Type: "payment.refund.v1",
		ContentType: "application/json", MessageId: newUUID(), CorrelationId: "private-trace",
		Headers: amqp.Table{"schemaVersion": int32(1)}, Body: fmt.Appendf(nil, `{"paymentId":%q}`, target),
	}
}

func TestRefundValidation(t *testing.T) {
	p := newPayment(request{}, "AUTHORIZED")
	for name, mutate := range map[string]func(*amqp.Delivery){
		"exchange":        func(d *amqp.Delivery) { d.Exchange = "payment.events" },
		"routing key":     func(d *amqp.Delivery) { d.RoutingKey = "payment.refund.v2" },
		"type":            func(d *amqp.Delivery) { d.Type = "payment.refund.v2" },
		"content type":    func(d *amqp.Delivery) { d.ContentType = "text/plain" },
		"message ID":      func(d *amqp.Delivery) { d.MessageId = "private" },
		"missing trace":   func(d *amqp.Delivery) { d.CorrelationId = " " },
		"control":         func(d *amqp.Delivery) { d.CorrelationId = "ab\x00" },
		"unicode":         func(d *amqp.Delivery) { d.CorrelationId = "\xff" },
		"trace size":      func(d *amqp.Delivery) { d.CorrelationId = strings.Repeat("a", 256) },
		"missing version": func(d *amqp.Delivery) { d.Headers = nil },
		"wrong width":     func(d *amqp.Delivery) { d.Headers["schemaVersion"] = int64(1) },
		"unsupported":     func(d *amqp.Delivery) { d.Headers["schemaVersion"] = int32(2) },
		"payment ID":      func(d *amqp.Delivery) { d.Body = []byte(`{"paymentId":"private"}`) },
		"empty":           func(d *amqp.Delivery) { d.Body = nil },
		"duplicate":       func(d *amqp.Delivery) { d.Body = fmt.Appendf(nil, `{"paymentId":"private","paymentId":%q}`, p.ID) },
		"extra":           func(d *amqp.Delivery) { d.Body = fmt.Appendf(nil, `{"paymentId":%q,"private":null}`, p.ID) },
		"case":            func(d *amqp.Delivery) { d.Body = fmt.Appendf(nil, `{"PaymentId":%q}`, p.ID) },
		"trailing":        func(d *amqp.Delivery) { d.Body = append(d.Body, '0') },
		"size":            func(d *amqp.Delivery) { d.Body = append(d.Body, bytes.Repeat([]byte{' '}, maxBody)...) },
	} {
		t.Run(name, func(t *testing.T) {
			var s store
			s.record(p)
			d := refundDelivery(p.ID)
			mutate(&d)
			if s.processRefund(d) != rejectCommand || s.entries[p.ID] != p {
				t.Fatal("expected permanent rejection without effects")
			}
			r := s.refunds[d.MessageId]
			if name == "message ID" {
				if len(s.refunds) != 0 {
					t.Fatal("untrusted message ID retained")
				}
			} else if r == nil || r.Effects != 0 || !slices.Equal(r.Attempts, []refundAttempt{{Sequence: 1, Result: "INVALID_COMMAND"}}) {
				t.Fatal("malformed message must retain only safe evidence")
			}
		})
	}
}

func TestConcurrentRefunds(t *testing.T) {
	for _, raceHTTP := range []bool{false, true} {
		var s store
		p := newPayment(request{}, "AUTHORIZED")
		s.record(p)
		d := refundDelivery(p.ID)
		var wg sync.WaitGroup
		httpApplied := false
		if raceHTTP {
			wg.Go(func() { _, code := s.refund(p.ID); httpApplied = code == "" })
		}
		for range 8 {
			wg.Go(func() { s.processRefund(d) })
			wg.Go(func() { s.processRefund(refundDelivery(p.ID)) })
		}
		wg.Wait()
		effects := 0
		if httpApplied {
			effects++
		}
		for _, r := range s.refunds {
			effects += r.Effects
			for i, a := range r.Attempts {
				if a.Sequence != i+1 || a.PaymentID != p.ID || a.Redelivered {
					t.Fatal("lost or misattributed attempt")
				}
			}
		}
		if effects != 1 || len(s.refunds) != 9 || len(s.refunds[d.MessageId].Attempts) != 8 || s.entries[p.ID].Status != "REFUNDED" {
			t.Fatal("HTTP and command paths must commit exactly one transition")
		}
	}
}

func control(t *testing.T, h *Handler, id, body, token string, want int) string {
	t.Helper()
	method, path := "GET", "/test/rabbitmq/commands/"+id
	if body != "" {
		method = "POST"
		path += "/fault"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set(correlation, "read")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("control returned %d, want %d", w.Code, want)
	}
	if strings.Contains(w.Body.String(), "private") {
		t.Fatal("private control value returned")
	}
	return w.Body.String()
}

func testRefundAPI(t *testing.T) *Handler {
	t.Helper()
	h, err := New(Config{CustomerURL: "http://customer", BankURL: "http://bank", Token: "payment"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	h.registerRefundControls("private-control")
	return h
}

func TestScopedRefundEvidence(t *testing.T) {
	const token = "private-control"
	const fault = `{"fault":"redeliver"}`
	h := testRefundAPI(t)
	p := newPayment(request{}, "AUTHORIZED")
	h.payments.record(p)
	d := refundDelivery(p.ID)
	id := d.MessageId
	control(t, h, id, fault, "payment", 401)
	control(t, h, id, `{"fault":"private"}`, token, 400)
	control(t, h, "invalid", fault, token, 400)
	control(t, h, id, fault, token, 204)
	control(t, h, id, fault, token, 409)
	control(t, h, id, "", token, 404)
	if h.payments.processRefund(d) != interruptCommand {
		t.Fatal("one-use interruption missed")
	}
	d.Redelivered = true
	if h.payments.processRefund(d) != ackCommand {
		t.Fatal("redelivery must acknowledge the committed refund")
	}
	control(t, h, id, fault, token, 409)
	control(t, h, id, "", "payment", 401)
	control(t, h, id+"?unsafe", "", "private-control", 400)
	control(t, testRefundAPI(t), id, "", token, 404)
	got := control(t, h, id, "", token, 200)
	want := fmt.Sprintf(`{"commandId":%q,"effects":1,"attempts":[{"sequence":1,"redelivered":false,"result":"APPLIED","paymentId":%q},{"sequence":2,"redelivered":true,"result":"DUPLICATE","paymentId":%q}]}`, id, p.ID, p.ID)
	if strings.TrimSpace(got) != want {
		t.Fatal("expected sanitized command history")
	}
}

func TestRefundLimits(t *testing.T) {
	h := testRefundAPI(t)
	s := &h.payments
	p := newPayment(request{}, "AUTHORIZED")
	s.record(p)
	d := refundDelivery(p.ID)
	for range maxAttempts {
		if s.processRefund(d) != ackCommand {
			t.Fatal("identical repeat rejected")
		}
	}
	for range maxCommands - 1 {
		s.processRefund(refundDelivery(p.ID))
	}
	const token = "private-control"
	control(t, h, d.MessageId, "", token, 200)
	next := newPayment(request{}, "AUTHORIZED")
	s.record(next)
	other := refundDelivery(next.ID)
	control(t, h, other.MessageId, `{"fault":"exhaust"}`, token, 503)
	if s.processRefund(other) != rejectCommand || s.entries[next.ID] != next || len(s.refunds) != maxCommands {
		t.Fatal("capacity must reject new commands without eviction or effects")
	}
	control(t, h, other.MessageId, "", token, 503)
	d.CorrelationId = "new-trace"
	if s.processRefund(d) != ackCommand || len(s.refunds[d.MessageId].Attempts) != maxAttempts {
		t.Fatal("overflow must bound history while preserving earlier identities")
	}
	if !strings.Contains(control(t, h, d.MessageId, "", token, 503), "EVIDENCE_OVERFLOW") {
		t.Fatal("incomplete evidence silently accepted")
	}
}
