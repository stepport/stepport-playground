//go:build rabbitmq

// Package rabbitmq_test exercises the public HTTP and AMQP interfaces only.
// scripts/rabbitmq.py supplies two disposable stacks on loopback.
package rabbitmq_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

type stack string

const (
	first    stack = "A_"
	second   stack = "B_"
	queue          = "payment.reference"
	exchange       = "payment.events"
	key            = "payment.authorized.v1"
)

func (s stack) env(name string) string { return os.Getenv(string(s) + name) }

func TestMain(m *testing.M) {
	// Without the runner's inputs the AMQP library could fall back to a
	// local developer's broker. Accept only the two loopback fixtures.
	host := regexp.MustCompile(`^127\.0\.0\.1:[1-9][0-9]{0,4}$`)
	vhost := regexp.MustCompile(`^run-[0-9a-f]{32}$`)
	for _, s := range []stack{first, second} {
		if !host.MatchString(s.env("BROKER")) || !vhost.MatchString(s.env("VHOST")) ||
			!host.MatchString(strings.TrimPrefix(s.env("HTTP"), "http://")) {
			fmt.Fprintln(os.Stderr, "Run python3 -B scripts/rabbitmq.py to start disposable fixtures.")
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func (s stack) dial(role, password, vhost string) (*amqp.Connection, error) {
	return amqp.DialConfig("amqp://"+s.env("BROKER")+"/"+vhost, amqp.Config{
		SASL: []amqp.Authentication{&amqp.PlainAuth{Username: role, Password: password}},
		Dial: amqp.DefaultDial(3 * time.Second),
	})
}

func (s stack) channel(t *testing.T, role string) *amqp.Channel {
	t.Helper()
	c, err := s.dial(role, s.env(strings.ToUpper(role)), s.env("VHOST"))
	if err != nil {
		t.Fatalf("could not open %s connection", role)
	}
	t.Cleanup(func() {
		if err := c.CloseDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Error("connection shutdown failed")
		}
	})
	ch, err := c.Channel()
	if err != nil {
		t.Fatalf("could not open %s channel", role)
	}
	return ch
}

func requireDenied(t *testing.T, err error) {
	t.Helper()
	var failure *amqp.Error
	if !errors.As(err, &failure) || (failure.Code != amqp.AccessRefused && failure.Code != amqp.NotAllowed) {
		t.Fatal("expected an explicit broker denial")
	}
}

func TestAccess(t *testing.T) {
	for _, tc := range []struct{ role, password, vhost string }{
		{"app", first.env("APP"), second.env("VHOST")},
		{"app", second.env("APP"), first.env("VHOST")},
		{"guest", "guest", first.env("VHOST")},
	} {
		c, err := second.dial(tc.role, tc.password, tc.vhost)
		if err == nil {
			c.CloseDeadline(time.Now().Add(time.Second))
			t.Fatal("unexpected login")
		}
		requireDenied(t, err)
	}
	for _, role := range []string{"command", "app", "observer"} {
		_, _, err := first.channel(t, role).Get(queue, true)
		requireDenied(t, err)
	}
	for _, role := range []string{"reference", "command", "observer"} {
		_, _, err := first.channel(t, role).Get("payment.refunds", true)
		requireDenied(t, err)
	}
	observer := first.channel(t, "observer")
	own, err := observer.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal("missing exclusive queue")
	}
	requireDenied(t, observer.QueueBind(own.Name, "payment.refund.v1", "payment.commands", false, nil))
	for _, role := range []string{"observer", "command", "reference"} {
		ch := first.channel(t, role)
		closed := ch.NotifyClose(make(chan *amqp.Error, 1))
		if err := ch.PublishWithContext(t.Context(), exchange, "forbidden", false, false, amqp.Publishing{}); err != nil {
			t.Fatal("could not exercise publish denial")
		}
		select {
		case denial := <-closed:
			if denial == nil {
				t.Fatal("channel closed without an explicit denial")
			}
			requireDenied(t, denial)
		case <-time.After(2 * time.Second):
			t.Fatal("broker did not deny event publication")
		}
	}
}

func subscribe(t *testing.T, ch *amqp.Channel, name string) <-chan amqp.Delivery {
	t.Helper()
	stream, err := ch.Consume(name, "", true, false, false, false, nil)
	if err != nil {
		t.Fatal("reference subscriber not ready")
	}
	return stream
}

// Use the same route simultaneously on both brokers. The test binding on B
// goes away with this connection before the unroutable payment case starts.
func TestIndependentRoutes(t *testing.T) {
	a := subscribe(t, first.channel(t, "reference"), queue)
	observer := second.channel(t, "observer")
	own, err := observer.QueueDeclare("", false, true, true, false, nil)
	if err != nil || observer.QueueBind(own.Name, key, exchange, false, nil) != nil {
		t.Fatal("observer not ready")
	}
	b := subscribe(t, observer, own.Name)
	for _, s := range []stack{first, second} {
		if err := s.channel(t, "app").PublishWithContext(t.Context(), exchange, key, true, false, amqp.Publishing{MessageId: string(s)}); err != nil {
			t.Fatal("probe publish failed")
		}
	}
	var receivedA, receivedB int
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case d, ok := <-a:
			if !ok || d.MessageId != string(first) {
				t.Fatal("first subscription lost or crossed projects")
			}
			receivedA++
		case d, ok := <-b:
			if !ok || d.MessageId != string(second) {
				t.Fatal("second subscription lost or crossed projects")
			}
			receivedB++
		case <-timer.C:
			if receivedA != 1 || receivedB != 1 {
				t.Fatal("expected one isolated probe on each broker")
			}
			return
		}
	}
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func exactJSON(raw []byte, want map[string]any) bool {
	// Preserve numeric spelling and reject repeated top-level names.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return false
	}
	for dec.More() {
		name, err := dec.Token()
		field, valid := name.(string)
		if !valid {
			return false
		}
		value, ok := want[field]
		var got any
		if err != nil || !ok || dec.Decode(&got) != nil || !reflect.DeepEqual(got, value) {
			return false
		}
		delete(want, field)
	}
	end, err := dec.Token()
	return len(want) == 0 && err == nil && end == json.Delim('}') && dec.Decode(new(any)) == io.EOF
}

func create(t *testing.T, s stack, amount int, status, trace string) string {
	t.Helper()
	const customer = "11111111-1111-4111-8111-111111111111"
	body := fmt.Sprintf(`{"customerId":%q,"amount":%d,"currency":"BRL"}`, customer, amount)
	req, err := http.NewRequestWithContext(t.Context(), "POST", s.env("HTTP")+"/payments", strings.NewReader(body))
	if err != nil {
		t.Fatal("invalid fixture address")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.env("TOKEN"))
	req.Header.Set("X-Correlation-ID", trace)
	req.Header.Set("Idempotency-Key", s.env("VHOST")+"-"+strconv.Itoa(amount))
	client := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal("payment request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil || len(raw) > 8192 || resp.Header.Get("X-Correlation-ID") != trace {
		t.Fatal("invalid response or trace")
	}
	if amount == 0 {
		if resp.StatusCode != 400 || !exactJSON(raw, map[string]any{"code": "INVALID_AMOUNT"}) {
			t.Fatal("expected invalid amount")
		}
		return ""
	}
	id, ok := strings.CutPrefix(resp.Header.Get("Location"), "/payments/")
	if resp.StatusCode != 201 || !ok || !uuid.MatchString(id) || !exactJSON(raw, map[string]any{
		"id": id, "customerId": customer, "amount": json.Number(strconv.Itoa(amount)), "currency": "BRL", "status": status,
	}) {
		t.Fatal("payment creation or replay mismatch")
	}
	return id
}

func verifyDelivery(t *testing.T, d amqp.Delivery, id, trace string) {
	t.Helper()
	if d.Exchange != exchange || d.RoutingKey != key || d.Type != key || d.ContentType != "application/json" ||
		d.CorrelationId != trace || !uuid.MatchString(d.MessageId) || d.MessageId == id || d.Redelivered ||
		!reflect.DeepEqual(d.Headers, amqp.Table{"schemaVersion": int32(1)}) ||
		!exactJSON(d.Body, map[string]any{"paymentId": id, "amount": json.Number("1250"), "currency": "BRL", "status": "AUTHORIZED"}) {
		t.Fatal("authorization envelope or body mismatch")
	}
}

func TestPayments(t *testing.T) {
	authorized := map[stack]string{}
	for _, tc := range []struct {
		name   string
		target stack
		amount int
		status string
		want   int
	}{
		{"authorization", first, 1250, "AUTHORIZED", 1},
		{"replay", first, 1250, "AUTHORIZED", 0},
		{"decline", first, 9999, "DECLINED", 0},
		{"invalid", first, 0, "", 0},
		{"no_binding", second, 1250, "AUTHORIZED", 0},
		{"unroutable_replay", second, 1250, "AUTHORIZED", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := subscribe(t, tc.target.channel(t, "reference"), queue)
			deadline := time.Now().Add(2 * time.Second)
			trace := fmt.Sprintf("auth-%d", tc.amount)
			previous := authorized[tc.target]
			if tc.amount == 1250 && previous != "" {
				trace = "replay"
			}
			id := create(t, tc.target, tc.amount, tc.status, trace)
			if tc.amount == 1250 {
				if previous != "" && previous != id {
					t.Fatal("replay changed payment")
				}
				authorized[tc.target] = id
			}
			if !time.Now().Before(deadline) {
				t.Fatal("action overran observation window")
			}
			timer := time.NewTimer(time.Until(deadline))
			defer timer.Stop()
			count := 0
			for {
				select {
				case d, ok := <-events:
					if !ok {
						t.Fatal("subscriber disconnected")
					}
					count++
					if count > tc.want {
						t.Fatal("unexpected authorization event")
					}
					verifyDelivery(t, d, id, trace)
				case <-timer.C:
					if count != tc.want {
						t.Fatal("missing authorization event")
					}
					return
				}
			}
		})
	}
}
