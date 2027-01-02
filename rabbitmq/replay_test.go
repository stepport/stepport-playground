//go:build rabbitmq

package rabbitmq_test

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const window = 2 * time.Second

type observation struct {
	deliveries []amqp.Delivery
	err        error
}

// Drain concurrently, including while waiting for the HTTP response. Count
// every delivery on the isolated route before inspecting any of its fields.
func observe(t *testing.T, s stack) func() []amqp.Delivery {
	t.Helper()
	return observeQueue(t, s, "reference", queue)
}

func observeQueue(t *testing.T, s stack, role, name string) func() []amqp.Delivery {
	t.Helper()
	ch := s.channel(t, role)
	events := subscribe(t, ch, name)
	deadline := time.Now().Add(window)
	done := make(chan observation, 1)
	go func() { done <- collect(events, deadline) }()
	return func() []amqp.Delivery {
		t.Helper()
		if !time.Now().Before(deadline) {
			t.Fatal("actions overran observation window")
		}
		result := <-done
		// Require a successful broker round trip on the same channel and
		// check that the consumer was not cancelled at the boundary.
		if result.err != nil {
			t.Fatal(result.err)
		}
		if ch.Qos(1, 0, false) != nil {
			t.Fatal("incomplete subscriber history")
		}
		select {
		case _, ok := <-events:
			if !ok {
				t.Fatal("subscriber cancelled")
			}
		default:
		}
		return result.deliveries
	}
}

func collect(events <-chan amqp.Delivery, deadline time.Time) observation {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var result observation
	for {
		select {
		case d, ok := <-events:
			if !ok {
				return observation{err: errors.New("subscriber disconnected")}
			}
			if !time.Now().Before(deadline) {
				return result
			}
			if len(result.deliveries) == 8 {
				return observation{err: errors.New("history overflow")}
			}
			result.deliveries = append(result.deliveries, d)
		case <-timer.C:
			return result
		}
	}
}

// The winner may be either request. The runner compares the observed trace
// with both complete WireMock journals, including all calls made by losers.
func compete(t *testing.T, base, token, key string) string {
	t.Helper()
	type response struct {
		id  string
		err error
	}
	results := make(chan response, 2)
	start := make(chan struct{})
	var ready sync.WaitGroup
	for _, trace := range []string{"left", "right"} {
		ready.Add(1)
		go func() {
			ready.Done()
			<-start
			id, err := post(t, base, token, paymentRequest{1250, "AUTHORIZED", trace, key})
			results <- response{id, err}
		}()
	}
	ready.Wait()
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.id != b.id {
		t.Fatal("competing submissions must return one authorization with their own traces")
	}
	return a.id
}

type evidence struct {
	ID    string `json:"id"`
	Trace string `json:"trace"`
}

func TestPayments(t *testing.T) {
	report := map[string]evidence{}
	messages := map[string]bool{}
	for _, name := range []string{"original", "independent", "race", "decline", "invalid", "unroutable", "lost", "shutdown"} {
		t.Run(name, func(t *testing.T) {
			s := first
			if name == "unroutable" {
				s = second
			}
			base := s.env("HTTP")
			token := s.env("TOKEN")
			key := s.env("VHOST") + "-" + name
			var verifyLoss func(string)
			if name == "lost" || name == "shutdown" {
				mode := disconnectPublisher
				if name == "shutdown" {
					mode = stopPublisher
				}
				base, verifyLoss = withInterruption(t, mode)
			}
			send := func(amount int, status, trace string) string {
				t.Helper()
				id, err := post(t, base, token, paymentRequest{amount, status, trace, key})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			finish := observe(t, s)
			var id string
			want := 1
			switch name {
			case "invalid":
				send(0, "INVALID_AMOUNT", name)
				want = 0
			case "decline":
				id = send(9999, "DECLINED", name)
				want = 0
			case "race":
				id = compete(t, base, token, key)
			default:
				id = send(1250, "AUTHORIZED", name)
				if name == "unroutable" {
					want = 0
				}
				if name == "original" || name == "unroutable" || name == "lost" {
					if send(1250, "AUTHORIZED", "replay-"+name) != id {
						t.Fatal("replay changed the original payment ID")
					}
				}
				if name == "original" {
					send(9999, "IDEMPOTENCY_CONFLICT", "conflict")
				}
			}
			events := finish()
			if len(events) != want {
				t.Fatalf("expected %d deliveries in [0, 2000 ms), observed %d", want, len(events))
			}
			trace := name
			if want == 1 {
				event := events[0]
				if name == "race" {
					trace = event.CorrelationId
					if trace != "left" && trace != "right" {
						t.Fatal("unknown competing trace")
					}
				}
				verifyDelivery(t, event, id, trace)
				if messages[event.MessageId] {
					t.Fatal("reused event ID")
				}
				messages[event.MessageId] = true
			}
			if verifyLoss != nil {
				verifyLoss(id)
			}
			report[name] = evidence{id, trace}
		})
	}
	if t.Failed() {
		return
	}
	t.Run("commands", func(t *testing.T) { verifyCommands(t, report) })
	file, err := os.OpenFile(first.env("REPORT"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal("could not create isolated evidence")
	}
	err = json.NewEncoder(file).Encode(report)
	if file.Close() != nil || err != nil {
		t.Fatal("could not save isolated evidence")
	}
}

func TestSubscriberControls(t *testing.T) {
	reader := first.channel(t, "reference")
	events := subscribe(t, reader, queue)
	if reader.Close() != nil {
		t.Fatal("could not close subscriber")
	}
	if collect(events, time.Now().Add(window)).err == nil {
		t.Fatal("a disconnected subscriber cannot prove zero")
	}
	ch := first.channel(t, "app")
	finish := observe(t, first)
	for _, msg := range []amqp.Publishing{
		{MessageId: "one", CorrelationId: "original"},
		{MessageId: "one", CorrelationId: "original"},
		{MessageId: "two", CorrelationId: "changed"},
	} {
		if ch.PublishWithContext(t.Context(), exchange, key, true, false, msg) != nil {
			t.Fatal("control publish failed")
		}
		if msg.MessageId == "one" {
			time.Sleep(700 * time.Millisecond)
		}
	}
	if len(finish()) != 3 {
		t.Fatal("missed a delayed duplicate")
	}
}
