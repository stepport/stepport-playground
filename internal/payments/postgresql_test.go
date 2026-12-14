package payments_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stepport/stepport-playground/internal/payments"
)

// Stop a real driver just before confirmation. The live Compose test checks
// the SQL and stored data. Here we can drop the connection at a precise point.
func pendingInsert(t *testing.T, listener *net.TCPListener) (net.Conn, *pgproto3.Backend) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	wire := pgproto3.NewBackend(conn, conn)
	if _, err := wire.ReceiveStartupMessage(); err != nil {
		t.Fatal(err)
	}
	wire.Send(&pgproto3.AuthenticationOk{})
	wire.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := wire.Flush(); err != nil {
		t.Fatal(err)
	}
	executions := 0
	for {
		msg, err := wire.Receive()
		if err != nil {
			t.Fatal(err)
		}
		switch msg.(type) {
		case *pgproto3.Parse:
			wire.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			wire.Send(&pgproto3.BindComplete{})
		case *pgproto3.Describe:
			wire.Send(&pgproto3.NoData{})
		case *pgproto3.Execute:
			executions++
		case *pgproto3.Sync:
			if executions != 1 {
				t.Fatalf("got %d executions, want one", executions)
			}
			return conn, wire
		}
	}
}

func TestPostgresCommitBoundary(t *testing.T) {
	for _, outcome := range []string{"confirmed", "lost acknowledgement", "zero rows", "client disconnected", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			var lookups, charges atomic.Int32
			api, err := payments.New(payments.Config{
				Token:       "test-token",
				PostgresURL: "postgres://writer:invalid-secret@" + listener.Addr().String() + "/payments?sslmode=disable",
				CustomerURL: upstream(t, func(w http.ResponseWriter, _ *http.Request) {
					lookups.Add(1)
					fmt.Fprintf(w, `{"id":%q}`, customerID)
				}),
				BankURL: upstream(t, func(w http.ResponseWriter, _ *http.Request) {
					charges.Add(1)
					fmt.Fprint(w, `{"decision":"AUTHORIZED"}`)
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer api.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				api.ServeHTTP(owner, keyed("same", payload).WithContext(ctx))
			}()
			conn, wire := pendingInsert(t, listener)
			if len(listIDs(t, api, "")) != 0 {
				t.Fatal("payment visible before commit")
			}
			response(t, api, keyed("same", strings.Replace(payload, "1250", "1", 1)), 409)
			waiter, stop := context.WithCancel(t.Context())
			stop()
			api.ServeHTTP(httptest.NewRecorder(), keyed("same", payload).WithContext(waiter))

			budget := time.Second
			switch outcome {
			case "client disconnected":
				// Cancellation must interrupt the write before its 500 ms timeout.
				budget = 250 * time.Millisecond
				cancel()
			case "timeout":
				// Leave the server silent until the driver's deadline expires.
			default:
				tag := "INSERT 0 1"
				if outcome == "zero rows" {
					tag = "INSERT 0 0"
				}
				wire.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
				if outcome != "lost acknowledgement" {
					wire.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				}
				if err := wire.Flush(); err != nil {
					t.Fatal(err)
				}
				if outcome == "lost acknowledgement" {
					conn.Close()
				}
			}
			select {
			case <-done:
			case <-time.After(budget):
				t.Fatal("write exceeded its budget")
			}
			replay := httptest.NewRecorder()
			api.ServeHTTP(replay, keyed("same", payload))
			if owner.Code != replay.Code || owner.Body.String() != replay.Body.String() ||
				owner.Header().Get("Location") != replay.Header().Get("Location") ||
				lookups.Load() != 1 || charges.Load() != 1 {
				t.Fatal("replay did not reuse the original attempt")
			}
			ids := listIDs(t, api, "")
			if outcome == "confirmed" {
				if owner.Code != 201 || len(ids) != 1 || owner.Header().Get("Location") != "/payments/"+ids[0] {
					t.Fatal("confirmed insert should publish one payment")
				}
			} else if owner.Code != 503 || owner.Header().Get("Location") != "" || len(ids) != 0 ||
				strings.TrimSpace(owner.Body.String()) != `{"code":"PAYMENT_STORAGE_UNAVAILABLE"}` {
				t.Fatal("unconfirmed insert should return only a redacted storage error")
			}
		})
	}
}
