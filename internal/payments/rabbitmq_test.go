package payments

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestAuthorizationMessage(t *testing.T) {
	p := newPayment(request{CustomerID: "private", Currency: "BRL", Amount: 1250}, "AUTHORIZED")
	p.Description = "private"
	body := fmt.Sprintf(`{"paymentId":%q,"amount":1250,"currency":"BRL","status":"AUTHORIZED"}`, p.ID)
	ids := map[string]bool{p.ID: true}
	for _, trace := range []string{"auth-01", strings.Repeat("a", 255)} {
		msg, err := authorizationMessage(p, trace)
		if err != nil || msg.Type != "payment.authorized.v1" || msg.ContentType != "application/json" ||
			msg.CorrelationId != trace || len(msg.Headers) != 1 || msg.Headers["schemaVersion"] != int32(1) ||
			string(msg.Body) != body || !customerID.MatchString(msg.MessageId) || ids[msg.MessageId] {
			t.Fatal("expected a new message ID, typed properties and only public authorization fields")
		}
		ids[msg.MessageId] = true
	}
	if _, err := authorizationMessage(p, strings.Repeat("é", 128)); err == nil {
		t.Fatal("an oversized correlation ID must not be truncated")
	}
}

func TestPublicationOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		confirm    amqp.Confirmation
		returned   bool
		cancel     bool
	}{
		{"ack", "confirmed", amqp.Confirmation{DeliveryTag: 1, Ack: true}, false, false},
		{"returned then ack", "unroutable", amqp.Confirmation{DeliveryTag: 1, Ack: true}, true, false},
		{"nack", "rejected", amqp.Confirmation{DeliveryTag: 1}, false, false},
		{"lost confirm", "unknown", amqp.Confirmation{}, false, false},
		{"wrong tag", "unknown", amqp.Confirmation{DeliveryTag: 2, Ack: true}, false, false},
		{"timeout", "unknown", amqp.Confirmation{}, false, true},
		{"returned then timeout", "unroutable", amqp.Confirmation{}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			confirms := make(chan amqp.Confirmation, 1)
			returns := make(chan amqp.Return, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.returned {
				returns <- amqp.Return{Body: []byte("private")}
			}
			switch {
			case tc.cancel:
				cancel()
			case tc.confirm.DeliveryTag == 0:
				close(confirms)
				close(returns)
			default:
				confirms <- tc.confirm
			}
			if got := publicationOutcome(ctx, confirms, returns); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestAuthorizationDecision(t *testing.T) {
	for _, tc := range []struct {
		name, decision, body, key string
		status, attempts          int
		lookups, charges          int32
	}{
		{"replay", "AUTHORIZED", replayBody, "same", 201, 1, 1, 1},
		{"unkeyed", "AUTHORIZED", replayBody, "", 201, 2, 2, 2},
		{"declined", "DECLINED", strings.Replace(replayBody, "1250", "9999", 1), "same", 201, 0, 1, 1},
		{"invalid", "AUTHORIZED", strings.Replace(replayBody, "1250", "0", 1), "same", 400, 0, 0, 0},
		{"failed", "INVALID", replayBody, "same", 502, 0, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, calls := replayHandler(t, tc.decision)
			if api.publish != nil {
				t.Fatal("the default profile must not publish")
			}
			var published []string
			api.publish = func(ctx context.Context, p payment, trace string) {
				deadline, ok := ctx.Deadline()
				stored, found := api.payments.lookup(p.ID)
				if !ok || time.Until(deadline) > defaultTimeout || !found || stored != p || p.Status != "AUTHORIZED" ||
					trace != fmt.Sprintf("auth-%d", len(published)) {
					t.Error("expected a bounded attempt for a committed authorization using its original trace")
				}
				published = append(published, "/payments/"+p.ID)
			}
			for i := range 2 {
				trace := fmt.Sprintf("auth-%d", i)
				req := httptest.NewRequest("POST", "/payments", strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer test-token")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(correlation, trace)
				if tc.key != "" {
					req.Header.Set("Idempotency-Key", tc.key)
				}
				w := httptest.NewRecorder()
				api.ServeHTTP(w, req)
				if w.Code != tc.status || w.Header().Get(correlation) != trace ||
					len(published) > 0 && published[len(published)-1] != w.Header().Get("Location") {
					t.Fatal("the HTTP response must keep its own trace and the recorded decision")
				}
			}
			api.notifications.pending.Wait()
			if len(published) != tc.attempts || calls.notifications.Load() != int32(tc.attempts) ||
				calls.lookups.Load() != tc.lookups || calls.charges.Load() != tc.charges {
				t.Error("unexpected publication, notification or upstream call count")
			}
		})
	}
}

func TestFailedPublicationPreservesPayment(t *testing.T) {
	// Accept the protocol header but never complete the handshake.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	closed := make(chan bool, 1)
	go func() {
		socket, err := listener.Accept()
		if err != nil {
			closed <- false
			return
		}
		defer socket.Close()
		socket.SetDeadline(time.Now().Add(3 * time.Second))
		data, err := io.ReadAll(socket)
		closed <- err == nil && bytes.HasPrefix(data, []byte("AMQP"))
	}()
	api, calls := replayHandler(t, "AUTHORIZED")
	password := strings.Repeat("ab", 32)
	raw := "amqp://app:" + password + "@" + listener.Addr().String() + "/run-" + strings.Repeat("a", 32)
	u, err := rabbitAddress(raw)
	if err != nil {
		t.Fatal(err)
	}
	api.publish = authorizationEvents(u)
	var recorded bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&recorded)
	first := replayPost(api, t.Context(), "private-key", replayBody)
	replay := replayPost(api, t.Context(), "private-key", replayBody)
	if first.Code != 201 || replay.Code != 201 || first.Body.String() != replay.Body.String() ||
		calls.lookups.Load() != 1 || calls.charges.Load() != 1 {
		t.Fatal("a stalled handshake must not roll back the payment or repeat the bank call")
	}
	select {
	case ok := <-closed:
		if !ok {
			t.Fatal("expected the publisher deadline to close the socket")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing publisher connection")
	}
	id := strings.TrimPrefix(first.Header().Get("Location"), "/payments/")
	entry := "rabbitmq authorization payment_id=" + id + " outcome=failed"
	if !strings.HasSuffix(recorded.String(), entry+"\n") || strings.Count(recorded.String(), "\n") != 1 {
		t.Fatal("expected one failed publication log for the recorded payment")
	}
	for _, private := range []string{password, "private-key", "test-trace", "test-token", "customerId"} {
		if strings.Contains(recorded.String(), private) {
			t.Fatal("publication diagnostics contain sensitive data")
		}
	}
}
