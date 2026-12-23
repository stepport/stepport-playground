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

// Run a disposable copy of the real binary against the same isolated mocks
// and broker. Only this publisher passes through the loopback proxy.
func withLostConfirm(t *testing.T, shutdown bool) (string, func(string)) {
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
	intercepted := make(chan bool, 1)
	go func() { intercepted <- dropConfirm(proxy, cmd.Process, shutdown) }()
	return base, func(id string) {
		t.Helper()
		select {
		case ok := <-intercepted:
			if !ok {
				t.Fatal("failed to interrupt a pending publisher confirmation")
			}
		case <-time.After(time.Second):
			t.Fatal("pending publication did not finish")
		}
		if !shutdown && cmd.Process.Signal(syscall.SIGTERM) != nil {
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
		if strings.Count(logs.String(), "rabbitmq authorization") != 1 || !strings.Contains(logs.String(), expected) {
			t.Fatal("expected one uncertain publication")
		}
		for _, private := range []string{"amqp://", first.env("TOKEN"), first.env("APP"), first.env("VHOST")} {
			if strings.Contains(logs.String(), private) {
				t.Fatal("private fixture data logged")
			}
		}
	}
}

// Forward AMQP 0-9-1 traffic up to the first server basic.ack. Waiting for
// that exact frame avoids racing the handshake or dropping the body. Never
// print frames, which may contain credentials or payment data.
func dropConfirm(proxy net.Listener, service *os.Process, shutdown bool) bool {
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
	deadline := time.Now().Add(2 * time.Second)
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
		if header[0] == 1 && size == 13 && binary.BigEndian.Uint16(frame[:2]) == 60 && binary.BigEndian.Uint16(frame[2:4]) == 80 {
			if !shutdown {
				// Close the publisher socket before forwarding its confirm.
				return true
			}
			if service.Signal(syscall.SIGTERM) != nil {
				return false
			}
			// Keep withholding the confirm through graceful shutdown. Require
			// the publisher itself to close the socket on its own deadline.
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
