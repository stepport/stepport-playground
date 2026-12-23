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
	for _, endpoint := range []string{first.env("CUSTOMER_URL"), first.env("BANK_URL")} {
		if !host.MatchString(strings.TrimPrefix(endpoint, "http://")) {
			fmt.Fprintln(os.Stderr, "Expected isolated loopback mocks.")
			os.Exit(1)
		}
	}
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
	// Bound protocol calls too, including synchronous confirm and QoS setup.
	timer := time.AfterFunc(10*time.Second, func() { _ = c.CloseDeadline(time.Now()) })
	t.Cleanup(func() {
		timer.Stop()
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
	for _, role := range []string{"command", "app", "observer", "dead"} {
		_, _, err := first.channel(t, role).Get(queue, true)
		requireDenied(t, err)
	}
	for _, role := range []string{"reference", "command", "observer", "dead"} {
		_, _, err := first.channel(t, role).Get("payment.refunds", true)
		requireDenied(t, err)
	}
	for _, role := range []string{"reference", "command", "observer", "app"} {
		_, _, err := first.channel(t, role).Get("payment.refunds.dead", true)
		requireDenied(t, err)
	}
	observer := first.channel(t, "observer")
	own, err := observer.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal("missing exclusive queue")
	}
	requireDenied(t, observer.QueueBind(own.Name, "payment.refund.v1", "payment.commands", false, nil))
	for _, role := range []string{"observer", "command", "reference", "dead"} {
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

type paymentRequest struct {
	amount         int
	status         string
	trace          string
	idempotencyKey string
}

func post(t *testing.T, base, token string, input paymentRequest) (string, error) {
	const customer = "11111111-1111-4111-8111-111111111111"
	body := fmt.Sprintf(`{"customerId":%q,"amount":%d,"currency":"BRL"}`, customer, input.amount)
	req, err := http.NewRequestWithContext(t.Context(), "POST", base+"/payments", strings.NewReader(body))
	if err != nil {
		return "", errors.New("invalid fixture address")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Correlation-ID", input.trace)
	req.Header.Set("Idempotency-Key", input.idempotencyKey)
	// A transport cannot transparently replay a keyed request on a fresh socket.
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("payment request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil || len(raw) > 8192 || !reflect.DeepEqual(resp.Header.Values("X-Correlation-ID"), []string{input.trace}) {
		return "", errors.New("invalid response or trace")
	}
	if input.status == "INVALID_AMOUNT" || input.status == "IDEMPOTENCY_CONFLICT" {
		status := http.StatusBadRequest
		if input.status == "IDEMPOTENCY_CONFLICT" {
			status = http.StatusConflict
		}
		if resp.StatusCode != status || len(resp.Header.Values("Location")) != 0 || !exactJSON(raw, map[string]any{"code": input.status}) {
			return "", errors.New("expected " + input.status)
		}
		return "", nil
	}
	id, ok := strings.CutPrefix(resp.Header.Get("Location"), "/payments/")
	if resp.StatusCode != 201 {
		if resp.StatusCode == 504 && exactJSON(raw, map[string]any{"code": "CUSTOMER_TIMEOUT"}) {
			return "", errors.New("payment request returned HTTP 504 (customer timeout)")
		}
		return "", fmt.Errorf("payment request expected HTTP 201, received %d", resp.StatusCode)
	}
	if len(resp.Header.Values("Location")) != 1 || !ok || !uuid.MatchString(id) || !exactJSON(raw, map[string]any{
		"id": id, "customerId": customer, "amount": json.Number(strconv.Itoa(input.amount)), "currency": "BRL", "status": input.status,
	}) {
		return "", errors.New("payment creation or replay mismatch")
	}
	return id, nil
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
