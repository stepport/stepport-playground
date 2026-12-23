package payments

import (
	"io"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

type settlementLog struct {
	amqp.Acknowledger
	record func(uint64, string) error
}

func (l settlementLog) Ack(tag uint64, multiple bool) error {
	if multiple {
		return l.record(tag, "unexpected batch")
	}
	return l.record(tag, "ack")
}

func (l settlementLog) Reject(tag uint64, requeue bool) error {
	if requeue {
		return l.record(tag, "retry")
	}
	return l.record(tag, "reject")
}

func TestRefundSettlement(t *testing.T) {
	h := testRefundAPI(t)
	s := &h.payments
	one, two := newPayment(request{}, "AUTHORIZED"), newPayment(request{}, "AUTHORIZED")
	s.record(one)
	s.record(two)
	a, b := refundDelivery(one.ID), refundDelivery(two.ID)
	control(t, h, b.MessageId, `{"fault":"exhaust"}`, "private-control", 204)
	conflict, redelivery := a, b
	conflict.Body = b.Body
	redelivery.Redelivered = true
	var actions []string
	log := settlementLog{record: func(tag uint64, action string) error {
		if tag != uint64(len(actions)+1) {
			t.Fatal("incorrect delivery tag")
		}
		if p, _ := s.lookup(one.ID); p.Status != "REFUNDED" || s.refunds[a.MessageId].Effects != 1 {
			t.Fatal("settlement before the transition and command record")
		}
		actions = append(actions, action)
		return nil
	}}
	late, missing := refundDelivery(one.ID), refundDelivery(newUUID())
	commands := []amqp.Delivery{a, a, conflict, b, redelivery, b, late, missing}
	deliveries := make(chan amqp.Delivery, len(commands))
	for i, d := range commands {
		d.Acknowledger = log
		d.DeliveryTag = uint64(i + 1)
		deliveries <- d
	}
	close(deliveries)
	timer := time.AfterFunc(workerTimeout, func() { t.Error("worker stalled") })
	defer timer.Stop()
	if consumeRefunds(t.Context(), s, deliveries, timer) || !slices.Equal(actions, []string{"ack", "ack", "reject", "retry", "reject", "reject", "reject", "reject"}) {
		t.Fatal("expected individual settlements and one requeue")
	}
	if s.entries[two.ID] != two || s.refunds[b.MessageId].Effects != 0 {
		t.Fatal("conflict or exhausted command applied a refund")
	}
	for id, want := range map[string][]string{
		a.MessageId:       {"APPLIED", "DUPLICATE", "ID_CONFLICT"},
		b.MessageId:       {"RETRY", "EXHAUSTED", "EXHAUSTED"},
		late.MessageId:    {"ALREADY_REFUNDED"},
		missing.MessageId: {"PAYMENT_NOT_FOUND"},
	} {
		var got []string
		for _, a := range s.refunds[id].Attempts {
			got = append(got, a.Result)
		}
		if !slices.Equal(got, want) {
			t.Errorf("results %v, want %v", got, want)
		}
	}
}

func TestRefundInterruption(t *testing.T) {
	for _, fault := range []bool{true, false} {
		h := testRefundAPI(t)
		s := &h.payments
		p := newPayment(request{}, "AUTHORIZED")
		s.record(p)
		d := refundDelivery(p.ID)
		if fault {
			control(t, h, d.MessageId, `{"fault":"redeliver"}`, "private-control", 204)
		}
		settlements := 0
		d.Acknowledger = settlementLog{record: func(_ uint64, action string) error {
			settlements++
			if action != "ack" {
				t.Fatal("unexpected rejection")
			}
			return io.ErrClosedPipe
		}}
		deliveries := make(chan amqp.Delivery, 2)
		deliveries <- d
		deliveries <- d
		close(deliveries)
		timer := time.AfterFunc(workerTimeout, func() { t.Error("worker stalled") })
		interrupted := consumeRefunds(t.Context(), s, deliveries, timer)
		timer.Stop()
		if interrupted != fault || (fault && settlements != 0) || (!fault && settlements != 1) || len(deliveries) != 1 {
			t.Fatal("unexpected settlement or recovery after interruption")
		}
		d.Redelivered = true
		if s.processRefund(d) != ackCommand || s.refunds[d.MessageId].Effects != 1 {
			t.Fatal("uncertain settlement must preserve the committed result")
		}
	}
}

func TestRefundWorkerLifecycle(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := Config{Token: "payment", BankURL: "http://bank", CustomerURL: "http://customer"}
	for range 2 {
		h, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		control(t, h, newUUID(), "", "payment", 404)
		control(t, h, newUUID(), `{"fault":"redeliver"}`, "payment", 404)
		if h.refunds != nil {
			t.Fatal("worker enabled outside the opt-in profile")
		}
		h.Close()
		cfg.RabbitMQURL = "amqp://app:" + strings.Repeat("ab", 32) + "@" + listener.Addr().String() + "/run-" + strings.Repeat("a", 32)
	}
	cfg.RabbitMQTestToken = strings.Repeat("cd", 32)
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	deadline := time.Now().Add(3 * time.Second)
	listener.SetDeadline(deadline)
	socket, err := listener.Accept()
	if err != nil {
		t.Fatal("missing consumer connection")
	}
	defer socket.Close()
	socket.SetDeadline(deadline)
	var protocol [8]byte
	if _, err := io.ReadFull(socket, protocol[:]); err != nil || string(protocol[:4]) != "AMQP" {
		t.Fatal("expected stalled AMQP handshake")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
	if w.Code != 503 {
		t.Fatal("reported ready before consumer registration")
	}
	control(t, h, newUUID(), "", "payment", 401)
	h.Close()
	select {
	case <-h.refunds.done:
	default:
		t.Fatal("worker outlived shutdown")
	}
	if _, err := socket.Read(protocol[:]); err != io.EOF {
		t.Fatal("expected shutdown to release the connection")
	}
}
