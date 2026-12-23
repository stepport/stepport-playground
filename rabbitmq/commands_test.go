//go:build rabbitmq

package rabbitmq_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	commands    = "payment.commands"
	refundKey   = "payment.refund.v1"
	commandPath = "/test/rabbitmq/commands/"
)

func refund(id string) amqp.Publishing {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return amqp.Publishing{
		Type: refundKey, ContentType: "application/json",
		MessageId:     fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]),
		CorrelationId: "private-refund-trace", Headers: amqp.Table{"schemaVersion": int32(1)},
		Body: []byte(fmt.Sprintf(`{"paymentId":%q}`, id)),
	}
}

// One fresh channel, one mandatory publish. A return precedes a positive
// confirmation on the wire. Check the buffered return even if both are ready.
func publishRefund(t *testing.T, ch *amqp.Channel, msg amqp.Publishing) {
	t.Helper()
	confirms := ch.NotifyPublish(make(chan amqp.Confirmation, 1))
	returns := ch.NotifyReturn(make(chan amqp.Return, 1))
	if ch.Confirm(false) != nil || ch.PublishWithContext(t.Context(), commands, refundKey, true, false, msg) != nil {
		t.Fatal("command publish failed")
	}
	select {
	case confirm, ok := <-confirms:
		if !ok || !confirm.Ack || confirm.DeliveryTag != 1 {
			t.Fatal("expected one confirmed command")
		}
		select {
		case <-returns:
			t.Fatal("command returned or channel lost")
		default:
		}
	case <-time.After(time.Second):
		t.Fatal("command confirmation deadline exceeded")
	}
}

func verifyDeadLetter(t *testing.T, d amqp.Delivery, msg amqp.Publishing) {
	t.Helper()
	if d.Exchange != "payment.dead" || d.RoutingKey != "payment.refund.rejected.v1" ||
		d.MessageId != msg.MessageId || d.CorrelationId != msg.CorrelationId ||
		d.Type != msg.Type || d.ContentType != msg.ContentType || !bytes.Equal(d.Body, msg.Body) ||
		d.Headers["schemaVersion"] != msg.Headers["schemaVersion"] {
		t.Fatal("dead-letter route or original command mismatch")
	}
	deaths, _ := d.Headers["x-death"].([]any)
	matches := 0
	for _, item := range deaths {
		death, ok := item.(amqp.Table)
		if !ok {
			t.Fatal("malformed death entry")
		}
		if death["queue"] == "payment.refunds" && death["reason"] == "rejected" {
			if death["count"] != int64(1) || death["exchange"] != commands ||
				!reflect.DeepEqual(death["routing-keys"], []any{refundKey}) {
				t.Fatal("unexpected death count or original route")
			}
			matches++
		}
	}
	if matches != 1 {
		t.Fatal("missing or ambiguous rejection history")
	}
}

func (s stack) request(t *testing.T, token, method, path, body string, want int) []byte {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, s.env("HTTP")+path, strings.NewReader(body))
	if err != nil {
		t.Fatal("invalid request")
	}
	r.Header.Set("Authorization", "Bearer "+s.env(token))
	r.Header.Set("X-Correlation-ID", "verify-refund")
	r.Header.Set("Content-Type", "application/json")
	client := http.Client{
		Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal("command check failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil || len(raw) > 8192 || resp.StatusCode != want ||
		want != 401 && resp.Header.Get("X-Correlation-ID") != "verify-refund" {
		t.Fatalf("invalid command check response (expected HTTP %d, received %d)", want, resp.StatusCode)
	}
	return raw
}

type attempt struct {
	payment     string
	redelivered bool
	result      string
}

func (s stack) checkAttempts(t *testing.T, id string, attempts []attempt) {
	t.Helper()
	var history []any
	effects := 0
	for i, a := range attempts {
		row := map[string]any{"sequence": json.Number(fmt.Sprint(i + 1)), "redelivered": a.redelivered, "result": a.result}
		if a.payment != "" {
			row["paymentId"] = a.payment
		}
		if a.result == "APPLIED" {
			effects++
		}
		history = append(history, row)
	}
	raw := s.request(t, "TEST_TOKEN", "GET", commandPath+id, "", 200)
	if !exactJSON(raw, map[string]any{"commandId": id, "effects": json.Number(fmt.Sprint(effects)), "attempts": history}) {
		t.Fatal("unexpected attempt history or effect count")
	}
}

func (s stack) checkPayment(t *testing.T, id, status string) {
	t.Helper()
	amount := json.Number("1250")
	if status == "DECLINED" {
		amount = "9999"
	}
	raw := s.request(t, "TOKEN", "GET", "/payments/"+id, "", 200)
	if !exactJSON(raw, map[string]any{"id": id, "amount": amount, "customerId": "11111111-1111-4111-8111-111111111111", "currency": "BRL", "status": status}) {
		t.Fatal("payment state after command differs")
	}
}

func verifyCommands(t *testing.T, report map[string]evidence) {
	// Every target was checked through HTTP and independent event counts.
	// Keep the mocks' entire histories intact for the runner's final checks.
	single := report["unroutable"].ID
	repeat := report["original"].ID
	declined := report["decline"].ID
	retry := report["race"].ID
	interrupted := report["independent"].ID
	once := refund(single)
	twice := refund(repeat)
	conflict := twice
	conflict.Body = refund(retry).Body
	unsupported := refund(retry)
	unsupported.Headers["schemaVersion"] = int32(2)
	malformed := refund(retry)
	malformed.Body = []byte(`{"paymentId":"private-broken-body"`)
	applied := attempt{repeat, false, "APPLIED"}
	duplicate := attempt{repeat, false, "DUPLICATE"}
	for _, tc := range []struct {
		name           string
		s              stack
		msg            amqp.Publishing
		fault          string
		target, status string
		attempts       []attempt
		rejected       bool
	}{
		{"single", second, once, "", single, "REFUNDED", []attempt{{single, false, "APPLIED"}}, false},
		{"first", first, twice, "", repeat, "REFUNDED", []attempt{applied}, false},
		{"explicit-repeat", first, twice, "", repeat, "REFUNDED", []attempt{applied, duplicate}, false},
		{"changed-target", first, conflict, "", retry, "AUTHORIZED", []attempt{applied, duplicate, {retry, false, "ID_CONFLICT"}}, true},
		{"another-command", first, refund(repeat), "", repeat, "REFUNDED", []attempt{{repeat, false, "ALREADY_REFUNDED"}}, true},
		{"declined", first, refund(declined), "", declined, "DECLINED", []attempt{{declined, false, "NOT_AUTHORIZED"}}, true},
		{"unsupported", first, unsupported, "", retry, "AUTHORIZED", []attempt{{"", false, "INVALID_COMMAND"}}, true},
		{"malformed", first, malformed, "", retry, "AUTHORIZED", []attempt{{"", false, "INVALID_COMMAND"}}, true},
		{"exhaust", first, refund(retry), "exhaust", retry, "AUTHORIZED", []attempt{{retry, false, "RETRY"}, {retry, true, "EXHAUSTED"}}, true},
		{"redeliver", first, refund(interrupted), "redeliver", interrupted, "REFUNDED", []attempt{{interrupted, false, "APPLIED"}, {interrupted, true, "DUPLICATE"}}, false},
		{"recovery", first, refund(retry), "", retry, "REFUNDED", []attempt{{retry, false, "APPLIED"}}, false},
	} {
		if !t.Run(tc.name, func(t *testing.T) {
			s := tc.s
			path := commandPath + tc.msg.MessageId
			if tc.fault != "" {
				body := fmt.Sprintf(`{"fault":%q}`, tc.fault)
				s.request(t, "TOKEN", "POST", path+"/fault", body, 401)
				s.request(t, "TEST_TOKEN", "POST", path+"/fault", body, 204)
				s.request(t, "TEST_TOKEN", "POST", path+"/fault", body, 409)
			}
			publisher := s.channel(t, "command")
			finish := observeQueue(t, s, "dead", "payment.refunds.dead")
			publishRefund(t, publisher, tc.msg)
			letters := finish()
			if tc.rejected {
				if len(letters) != 1 {
					t.Fatal("expected one rejection in actual destination queue")
				}
				verifyDeadLetter(t, letters[0], tc.msg)
			} else if len(letters) != 0 {
				t.Fatal("unexpected dead letter")
			}
			s.checkAttempts(t, tc.msg.MessageId, tc.attempts)
			s.checkPayment(t, tc.target, tc.status)
			if tc.name == "single" {
				s.request(t, "TOKEN", "GET", path, "", 401)
				first.request(t, "TEST_TOKEN", "GET", path, "", 404)
				raw := s.request(t, "TOKEN", "POST", "/payments/"+single+"/refund", "", 409)
				if !exactJSON(raw, map[string]any{"code": "ALREADY_REFUNDED"}) {
					t.Fatal("unexpected later HTTP refund")
				}
			}
		}) {
			return
		}
	}
}

// The regular consumer has already stopped and the runner verified empty
// queues. Hold basic.deliver before the temporary worker sees the payload.
// Its SIGTERM must leave the command available to a replacement reader.
func TestPendingShutdown(t *testing.T) {
	_, stopped := withInterruption(t, stopConsumer)
	msg := refund("11111111-1111-4111-8111-111111111111")
	publishRefund(t, first.channel(t, "command"), msg)
	stopped("")

	ch := first.channel(t, "app")
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, ok, err := ch.Get("payment.refunds", false)
		if err != nil {
			t.Fatal("replacement reader failed")
		}
		if ok {
			if !d.Redelivered || d.MessageId != msg.MessageId || d.CorrelationId != msg.CorrelationId ||
				d.Exchange != commands || d.RoutingKey != refundKey || !bytes.Equal(d.Body, msg.Body) {
				t.Fatal("pending command identity or redelivery mismatch")
			}
			if d.Ack(false) != nil {
				t.Fatal("replacement acknowledgement failed")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("pending command unavailable after worker shutdown")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
