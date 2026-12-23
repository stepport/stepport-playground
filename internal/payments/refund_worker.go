package payments

import (
	"context"
	"log"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const workerTimeout = 5 * time.Second

type refundWorker struct {
	ready  atomic.Bool
	cancel context.CancelFunc
	done   chan struct{}
}

func startRefundWorker(broker *url.URL, payments *store) *refundWorker {
	ctx, cancel := context.WithCancel(context.Background())
	w := &refundWorker{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		w.run(ctx, broker, payments)
		w.ready.Store(false)
		if ctx.Err() == nil {
			log.Print("rabbitmq refund worker unavailable")
		}
	}()
	return w
}

func (w *refundWorker) stop() {
	w.cancel()
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		log.Print("rabbitmq refund worker shutdown timed out")
	}
}

func (w *refundWorker) run(ctx context.Context, broker *url.URL, payments *store) {
	dialer := net.Dialer{Timeout: workerTimeout}
	socket, err := dialer.DialContext(ctx, "tcp", broker.Host)
	if err != nil {
		return
	}
	defer socket.Close()
	// Closing the underlying socket also interrupts stalled AMQP handshakes,
	// writes and channel RPCs. A delivery outstanding at shutdown stays unacked.
	abort := func() { socket.Close() }
	defer context.AfterFunc(ctx, abort)()
	timer := time.AfterFunc(workerTimeout, abort)
	defer timer.Stop()
	password, _ := broker.User.Password()
	conn, err := amqp.Open(socket, amqp.Config{
		Vhost: strings.TrimPrefix(broker.Path, "/"), Locale: "en_US", Heartbeat: 10 * time.Second,
		SASL: []amqp.Authentication{&amqp.PlainAuth{Username: broker.User.Username(), Password: password}},
	})
	if err != nil {
		return
	}
	// Only the one-shot test fault opens a replacement channel. Any unexpected
	// consumer or connection loss invalidates readiness for the rest of the run.
	for ctx.Err() == nil {
		ch, err := conn.Channel()
		if err != nil || ch.Qos(1, 0, false) != nil {
			return
		}
		deliveries, err := ch.Consume("payment.refunds", "", false, true, false, false, nil)
		if err != nil || !timer.Stop() {
			return
		}
		w.ready.Store(true)
		interrupt := consumeRefunds(ctx, payments, deliveries, timer)
		w.ready.Store(false)
		if !interrupt || ch.Close() != nil {
			return
		}
	}
}

// Exactly one delivery in flight. No broker I/O under the payment lock.
// The timer stays armed through a deliberate channel close and replacement.
func consumeRefunds(ctx context.Context, payments *store, deliveries <-chan amqp.Delivery, timer *time.Timer) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case d, ok := <-deliveries:
			if !ok || ctx.Err() != nil {
				return false
			}
			timer.Reset(workerTimeout)
			action := payments.processRefund(d)
			var err error
			switch action {
			case ackCommand:
				err = d.Ack(false)
			case interruptCommand:
				return true
			default:
				err = d.Reject(action == retryCommand)
			}
			if err != nil || !timer.Stop() {
				return false
			}
		}
	}
}
