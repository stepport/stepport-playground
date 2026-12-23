//go:build rabbitmq

package rabbitmq_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

type interruption int

const (
	disconnectPublisher interruption = iota
	stopPublisher
	stopConsumer
)

// Run a disposable copy of the real binary against the same isolated mocks
// and broker. Only this process passes through the loopback proxy.
func withInterruption(t *testing.T, mode interruption) (string, func(string)) {
	t.Helper()
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal("could not reserve loopback port")
		}
		return l
	}
	proxy := listen()
	t.Cleanup(func() { proxy.Close() })
	reservation := listen()
	addr := reservation.Addr().String()
	base := "http://" + addr
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, first.env("SERVER"))
	cmd.Env = []string{
		"LISTEN_ADDR=" + addr, "BANK_TIMEOUT=2s", "PLAYGROUND_TOKEN=" + first.env("TOKEN"),
		"CUSTOMER_URL=" + first.env("CUSTOMER_URL"), "BANK_URL=" + first.env("BANK_URL"),
		"PLAYGROUND_RABBITMQ_URL=amqp://app:" + first.env("APP") + "@" + proxy.Addr().String() + "/" + first.env("VHOST"),
	}
	if mode == stopConsumer {
		cmd.Env = append(cmd.Env, "PLAYGROUND_RABBITMQ_TEST_TOKEN="+first.env("TEST_TOKEN"))
	}
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	reservation.Close()
	if cmd.Start() != nil {
		t.Fatal("could not start isolated service")
	}
	done := make(chan struct{})
	var exit error
	go func() { exit = cmd.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	intercepted := make(chan bool, 1)
	go func() { intercepted <- interruptFrame(proxy, cmd.Process, mode) }()

	client := http.Client{Timeout: 200 * time.Millisecond}
	deadline := time.Now().Add(3 * time.Second)
	for {
		r, err := client.Get(base + "/health")
		if err == nil {
			r.Body.Close()
			if r.StatusCode == http.StatusOK {
				break
			}
		}
		if !time.Now().Before(deadline) {
			t.Fatal("service did not become healthy")
		}
		time.Sleep(25 * time.Millisecond)
	}
	return base, func(id string) {
		t.Helper()
		select {
		case ok := <-intercepted:
			if !ok {
				t.Fatal("failed to interrupt pending AMQP frame")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pending AMQP operation did not finish")
		}
		if mode == disconnectPublisher && cmd.Process.Signal(syscall.SIGTERM) != nil {
			t.Fatal("could not stop service")
		}
		select {
		case <-done:
			if exit != nil {
				t.Fatal("unclean service shutdown")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("service failed to drain in time")
		}
		expected := "rabbitmq authorization payment_id=" + id + " outcome=unknown"
		if mode == stopConsumer {
			if strings.Contains(logs.String(), "rabbitmq") {
				t.Fatal("unexpected worker shutdown diagnostic")
			}
		} else if strings.Count(logs.String(), "rabbitmq authorization") != 1 || !strings.Contains(logs.String(), expected) {
			t.Fatal("expected one uncertain publication")
		}
		for _, private := range []string{"amqp://", "private-refund-trace", "private-broken-body", first.env("TOKEN"), first.env("TEST_TOKEN"), first.env("APP"), first.env("VHOST")} {
			if strings.Contains(logs.String(), private) {
				t.Fatal("private fixture data logged")
			}
		}
	}
}

// Intercept basic.ack for a publisher or basic.deliver for the consumer.
// Never print frames, which may contain credentials or payment data.
func interruptFrame(proxy net.Listener, service *os.Process, mode interruption) bool {
	app, err := proxy.Accept()
	if err != nil {
		return false
	}
	defer app.Close()
	proxy.Close()
	broker, err := net.DialTimeout("tcp", first.env("BROKER"), time.Second)
	if err != nil {
		return false
	}
	defer broker.Close()
	method := uint16(80) // basic.ack
	if mode == stopConsumer {
		method = 60 // basic.deliver
	}
	deadline := time.Now().Add(7 * time.Second)
	app.SetDeadline(deadline)
	broker.SetDeadline(deadline)
	drained := make(chan error, 1)
	go func() { _, err := io.Copy(broker, app); drained <- err }()
	for {
		var header [7]byte
		if _, err := io.ReadFull(broker, header[:]); err != nil {
			return false
		}
		size := binary.BigEndian.Uint32(header[3:])
		if size > 1<<20 {
			return false
		}
		frame := make([]byte, size+1)
		if _, err := io.ReadFull(broker, frame); err != nil || frame[size] != 0xce {
			return false
		}
		if header[0] == 1 && size >= 4 && binary.BigEndian.Uint16(frame[:2]) == 60 && binary.BigEndian.Uint16(frame[2:4]) == method {
			if mode == disconnectPublisher {
				// Close the publisher socket before forwarding its confirm.
				return true
			}
			if service.Signal(syscall.SIGTERM) != nil {
				return false
			}
			// Keep withholding the frame. The service must close its own
			// socket on SIGTERM before we release the broker connection.
			return <-drained == nil
		}
		if _, err := app.Write(header[:]); err != nil {
			return false
		}
		if _, err := app.Write(frame); err != nil {
			return false
		}
	}
}
