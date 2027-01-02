package payments

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	amqp "github.com/rabbitmq/amqp091-go"
)

const authorizationRoute = "payment.authorized.v1"

type authorizationPublisher func(ctx context.Context, p payment, trace string)

var (
	rabbitPassword = regexp.MustCompile(`^[0-9a-f]{64}$`)
	rabbitVhost    = regexp.MustCompile(`^/run-[0-9a-f]{32}$`)
)

// Accept only the application role and disposable vhost from the local profile.
// Discard parser and driver diagnostics, which can include the URL or credentials.
func rabbitAddress(raw string) (*url.URL, error) {
	invalid := errors.New("PLAYGROUND_RABBITMQ_URL must use the profile's AMQP address, app credentials and run vhost")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "amqp" || u.Hostname() == "" || u.User.Username() != "app" ||
		strings.ContainsAny(raw, "?#") || !rabbitVhost.MatchString(u.Path) {
		return nil, invalid
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	password, _ := u.User.Password()
	if err != nil || port == 0 || !rabbitPassword.MatchString(password) {
		return nil, invalid
	}
	return u, nil
}

func authorizationEvents(u *url.URL) authorizationPublisher {
	return func(ctx context.Context, p payment, trace string) {
		outcome := publishAuthorization(ctx, u, p, trace)
		log.Printf("rabbitmq authorization payment_id=%s outcome=%s", p.ID, outcome)
	}
}

func authorizationMessage(p payment, trace string) (amqp.Publishing, error) {
	// AMQP short strings have a one-byte length. Never truncate a trace.
	if len(trace) > 255 {
		return amqp.Publishing{}, errors.New("correlation ID exceeds AMQP short string limit")
	}
	body, err := json.Marshal(struct {
		PaymentID string `json:"paymentId"`
		Amount    int64  `json:"amount"`
		Currency  string `json:"currency"`
		Status    string `json:"status"`
	}{p.ID, p.Amount, p.Currency, p.Status})
	if err != nil {
		return amqp.Publishing{}, err
	}
	return amqp.Publishing{
		MessageId: newUUID(), CorrelationId: trace, Type: authorizationRoute,
		ContentType: "application/json", Headers: amqp.Table{"schemaVersion": int32(1)},
		Body: body,
	}, nil
}

// One connection, channel and mandatory publish per attempt. Closing the socket
// bounds the handshake and in-flight I/O as well as the wait for confirmation.
func publishAuthorization(ctx context.Context, u *url.URL, p payment, trace string) string {
	msg, err := authorizationMessage(p, trace)
	if err != nil {
		return "failed"
	}
	var dialer net.Dialer
	socket, err := dialer.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return "failed"
	}
	defer socket.Close()
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	password, _ := u.User.Password()
	conn, err := amqp.Open(socket, amqp.Config{
		Vhost: strings.TrimPrefix(u.Path, "/"), Locale: "en_US",
		SASL: []amqp.Authentication{&amqp.PlainAuth{Username: u.User.Username(), Password: password}},
	})
	if err != nil {
		return "failed"
	}
	deadline, _ := ctx.Deadline()
	defer conn.CloseDeadline(deadline)
	channel, err := conn.Channel()
	if err != nil || channel.Confirm(false) != nil {
		return "failed"
	}
	returns := channel.NotifyReturn(make(chan amqp.Return, 1))
	confirms := channel.NotifyPublish(make(chan amqp.Confirmation, 1))
	if err := channel.PublishWithContext(ctx, "payment.events", authorizationRoute, true, false, msg); err != nil {
		return "unknown"
	}
	return publicationOutcome(ctx, confirms, returns)
}

func publicationOutcome(ctx context.Context, confirms <-chan amqp.Confirmation, returns <-chan amqp.Return) string {
	var ack amqp.Confirmation
	select {
	case ack = <-confirms:
	case <-ctx.Done():
	}
	// RabbitMQ sends basic.return before the confirm. Both can already be
	// buffered. An ack alone would misclassify an unroutable publication.
	select {
	case _, ok := <-returns:
		if ok {
			return "unroutable"
		}
	default:
	}
	if ack.DeliveryTag != 1 {
		return "unknown"
	}
	if !ack.Ack {
		return "rejected"
	}
	return "confirmed"
}
