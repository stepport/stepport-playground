package payments

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// Keep the expected RESP frames independent of the writer. A real Redis
// accepts many SET variants, including ones that would overwrite a collision.
func TestRedisWriter(t *testing.T) {
	const run = "22222222-2222-4222-8222-222222222222"
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const digest = "d3910231ad9781d8a3e7bd46d4123955c16047fe930e76f37e599bd5ab3a453f"
	password := strings.Repeat("a1", 16)
	auth := "*3\r\n$4\r\nAUTH\r\n$14\r\npayment_writer\r\n$32\r\n" + password + "\r\n"
	set := "*6\r\n$3\r\nSET\r\n$124\r\nplayground:" + run + ":idempotency:" + digest +
		"\r\n$36\r\n" + id + "\r\n$2\r\nNX\r\n$2\r\nPX\r\n$5\r\n60000\r\n"
	checkRedisWrite(t, auth, set, password, func(ctx context.Context, addr string) error {
		write, err := redisWriter(addr, run, password)
		if err != nil {
			return err
		}
		return write(ctx, "MiXed:opaque key", id)
	})
}

func TestRedisReportWriter(t *testing.T) {
	const run = "22222222-2222-4222-8222-222222222222"
	password := strings.Repeat("b2", 16)
	auth := "*3\r\n$4\r\nAUTH\r\n$13\r\nreport_writer\r\n$32\r\n" + password + "\r\n"
	set := "*6\r\n$3\r\nSET\r\n$66\r\nplayground:" + run + ":reports:report-123\r\n$50\r\n" +
		`{"id":"report-123","status":"COMPLETED","count":0}` +
		"\r\n$2\r\nNX\r\n$2\r\nPX\r\n$6\r\n137000\r\n"
	checkRedisWrite(t, auth, set, password, func(ctx context.Context, addr string) error {
		write, err := redisReportWriter(Config{
			ReportRedisAddr: addr, ReportRedisRunID: run,
			ReportRedisWriterPassword: password, ReportRedisTTLSeconds: "137",
		})
		if err != nil {
			return err
		}
		return write(ctx, report{ID: "report-123", Status: "COMPLETED", Count: new(int)})
	})
}

func checkRedisWrite(t *testing.T, auth, set, password string, write func(context.Context, string) error) {
	t.Helper()
	for _, outcome := range []string{"confirmed", "wrong password", "collision", "partial reply", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			if err := listener.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- write(ctx, listener.Addr().String()) }()
			conn, err := listener.AcceptTCP()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			expect := func(frame string) {
				t.Helper()
				buf := make([]byte, len(frame))
				if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != frame {
					t.Fatal("unexpected Redis command")
				}
			}
			expect(auth)
			if outcome == "wrong password" {
				io.WriteString(conn, "-ERR invalid-secret\r\n")
			} else {
				io.WriteString(conn, "+OK\r\n")
				expect(set)
				switch outcome {
				case "confirmed":
					io.WriteString(conn, "+OK\r\n")
				case "collision":
					io.WriteString(conn, "$-1\r\n")
				case "partial reply":
					io.WriteString(conn, "+OK\r")
					conn.CloseWrite()
				case "cancelled":
					cancel()
				}
			}

			select {
			case err := <-done:
				if (err == nil) != (outcome == "confirmed") {
					t.Fatal("only a complete confirmation may publish a result")
				}
				if err != nil && (strings.Contains(err.Error(), "invalid-secret") || strings.Contains(err.Error(), password)) {
					t.Fatal("Redis credentials or response leaked")
				}
			case <-time.After(time.Second):
				t.Fatal("writer did not stop")
			}
			if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
				t.Fatal("unexpected command after the final reply")
			}
		})
	}
}
