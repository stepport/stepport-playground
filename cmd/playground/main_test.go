package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	for _, status := range []int{200, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/health" {
				t.Errorf("unexpected path %s", r.URL.Path)
			}
			w.WriteHeader(status)
		}))
		err := healthcheck(srv.Listener.Addr().String())
		srv.Close()
		if (err == nil) != (status == 200) {
			t.Errorf("status %d, got %v", status, err)
		}
	}
}

func configureTest(t *testing.T) {
	t.Helper()
	t.Setenv("CUSTOMER_URL", "http://customer")
	t.Setenv("BANK_URL", "http://bank")
	t.Setenv("BANK_TIMEOUT", "")
	t.Setenv("NOTIFICATION_URL", "")
	t.Setenv("PLAYGROUND_TOKEN", "test")
	t.Setenv("PLAYGROUND_POSTGRES_URL", "")
	t.Setenv("PLAYGROUND_RABBITMQ_URL", "")
	t.Setenv("PLAYGROUND_RABBITMQ_TEST_TOKEN", "")
	t.Setenv("PLAYGROUND_REDIS_ADDR", "")
	t.Setenv("PLAYGROUND_REDIS_RUN_ID", "")
	t.Setenv("PLAYGROUND_REDIS_WRITER_PASSWORD", "")
	t.Setenv("PLAYGROUND_REPORT_REDIS_ADDR", "")
	t.Setenv("PLAYGROUND_REPORT_REDIS_RUN_ID", "")
	t.Setenv("PLAYGROUND_REPORT_REDIS_WRITER_PASSWORD", "")
	t.Setenv("PLAYGROUND_REPORT_REDIS_TTL_SECONDS", "")
}

func TestHandlerConfiguration(t *testing.T) {
	configureTest(t)
	t.Setenv("NOTIFICATION_URL", "http://notify")
	for _, raw := range []string{"", "300ms", "3s"} {
		t.Setenv("BANK_TIMEOUT", raw)
		handler, err := newHandler()
		if err != nil {
			t.Fatal(err)
		}
		handler.Close()
	}
	for _, raw := range []string{"malformed", "0s", "-1ms", "3001ms", "12s"} {
		t.Setenv("BANK_TIMEOUT", raw)
		if _, err := newHandler(); err == nil {
			t.Errorf("expected rejection of %q", raw)
		}
	}
	t.Setenv("BANK_TIMEOUT", "500ms")
	t.Setenv("NOTIFICATION_URL", "http://invalid-secret@notify")
	if _, err := newHandler(); err == nil || strings.Contains(err.Error(), "invalid-secret") {
		t.Error("expected sanitized NOTIFICATION_URL error")
	}
}

func TestPostgresConfiguration(t *testing.T) {
	configureTest(t)
	for _, raw := range []string{
		"https://writer:invalid-secret@db/payments",
		"postgres://writer:invalid-secret@/payments",
		"postgres://writer:invalid-secret@db",
		"postgres://writer:invalid-secret@db/payments?sslmode=invalid",
		"postgres://writer:invalid-secret%ZZ@db/payments",
	} {
		t.Setenv("PLAYGROUND_POSTGRES_URL", raw)
		if _, err := newHandler(); err == nil || !strings.Contains(err.Error(), "PLAYGROUND_POSTGRES_URL") ||
			strings.Contains(err.Error(), "invalid-secret") {
			t.Fatal("expected a redacted PostgreSQL configuration error")
		}
	}
	t.Setenv("PLAYGROUND_POSTGRES_URL", "postgresql://writer:invalid-secret@db/payments?sslmode=disable")
	api, err := newHandler()
	if err != nil {
		t.Fatal("expected configuration without opening a database connection")
	}
	api.Close()
}

func TestRabbitMQConfiguration(t *testing.T) {
	configureTest(t)
	const name = "PLAYGROUND_RABBITMQ_URL"
	password := strings.Repeat("ab", 32)
	vhost := "run-" + strings.Repeat("a", 32)
	valid := "amqp://app:" + password + "@rabbitmq:5672/" + vhost
	t.Setenv(name, valid)
	api, err := newHandler()
	if err != nil {
		t.Fatal("expected configuration without opening a broker connection")
	}
	api.Close()
	for _, raw := range []string{
		"amqp://guest:guest@localhost:5672/",
		strings.Replace(valid, "app:", "observer:", 1),
		strings.Replace(valid, password, "invalid-secret", 1),
		strings.Replace(valid, "amqp:", "http:", 1),
		strings.Replace(valid, "rabbitmq:", ":", 1),
		strings.Replace(valid, "5672", "0", 1),
		strings.Replace(valid, "5672", "65536", 1),
		strings.Replace(valid, vhost, "%2F", 1),
		valid + "?heartbeat=5", valid + "#fragment", valid + "%ZZ",
	} {
		t.Setenv(name, raw)
		if _, err := newHandler(); err == nil || !strings.Contains(err.Error(), name) ||
			strings.Contains(err.Error(), "invalid-secret") || strings.Contains(err.Error(), password) {
			t.Fatal("expected a redacted RabbitMQ configuration error")
		}
	}
	t.Setenv(name, valid)
	t.Setenv("PLAYGROUND_POSTGRES_URL", "postgres://writer:invalid-secret@db/payments")
	if _, err := newHandler(); err == nil || strings.Contains(err.Error(), password) ||
		strings.Contains(err.Error(), "invalid-secret") {
		t.Fatal("expected mutually exclusive messaging and storage profiles")
	}
}

func TestRedisConfiguration(t *testing.T) {
	configureTest(t)
	t.Setenv("PLAYGROUND_REDIS_ADDR", "redis:6379")
	t.Setenv("PLAYGROUND_REDIS_RUN_ID", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	password := strings.Repeat("ab", 16)
	t.Setenv("PLAYGROUND_REDIS_WRITER_PASSWORD", password)
	api, err := newHandler()
	if err != nil {
		t.Fatal("expected configuration without opening a Redis connection")
	}
	api.Close()
	for name, invalid := range map[string][]string{
		"PLAYGROUND_REDIS_ADDR":            {"", ":6379", "redis:0", "redis:65536", "redis://invalid-secret@host:6379"},
		"PLAYGROUND_REDIS_RUN_ID":          {"", "invalid-secret", "*", "AAAAAAAA-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
		"PLAYGROUND_REDIS_WRITER_PASSWORD": {"", "invalid-secret", strings.Repeat("a", 65)},
		"PLAYGROUND_POSTGRES_URL":          {"postgres://writer:invalid-secret@db/payments"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, value := range invalid {
				t.Setenv(name, value)
				if _, err := newHandler(); err == nil || strings.Contains(err.Error(), "invalid-secret") ||
					strings.Contains(err.Error(), password) {
					t.Fatal("expected a redacted configuration error")
				}
			}
		})
	}
}

func TestRedisReportConfiguration(t *testing.T) {
	configureTest(t)
	const prefix = "PLAYGROUND_REPORT_REDIS_"
	password := strings.Repeat("12", 16)
	t.Setenv(prefix+"ADDR", "redis:6379")
	t.Setenv(prefix+"RUN_ID", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	t.Setenv(prefix+"WRITER_PASSWORD", password)
	for _, ttl := range []string{"1", "120", "86400"} {
		t.Setenv(prefix+"TTL_SECONDS", ttl)
		api, err := newHandler()
		if err != nil {
			t.Fatal("expected configuration without opening a Redis connection")
		}
		api.Close()
	}
	for name, invalid := range map[string][]string{
		prefix + "ADDR":            {"", ":6379", "redis://invalid-secret@host:6379"},
		prefix + "RUN_ID":          {"", "*", "invalid-secret"},
		prefix + "WRITER_PASSWORD": {"", "invalid-secret", strings.Repeat("f", 65)},
		prefix + "TTL_SECONDS":     {"", "invalid-secret", "0", "-1", "1.5", "120s", "86401", "4294967297"},
		"PLAYGROUND_POSTGRES_URL":  {"postgres://writer:invalid-secret@db/payments"},
		"PLAYGROUND_REDIS_ADDR":    {"redis:6379"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, value := range invalid {
				t.Setenv(name, value)
				if _, err := newHandler(); err == nil || strings.Contains(err.Error(), "invalid-secret") ||
					strings.Contains(err.Error(), password) {
					t.Fatal("expected a redacted configuration error")
				}
			}
		})
	}
	t.Setenv("PLAYGROUND_REDIS_ADDR", "redis:6379")
	t.Setenv("PLAYGROUND_REDIS_RUN_ID", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	t.Setenv("PLAYGROUND_REDIS_WRITER_PASSWORD", strings.Repeat("ab", 16))
	if _, err := newHandler(); err == nil {
		t.Fatal("expected mutually exclusive Redis profiles")
	}
}

func TestServe(t *testing.T) {
	if err := serve(t.Context(), &http.Server{Addr: "invalid"}); err == nil {
		t.Fatal("missing listen error")
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if err := serve(stopped, &http.Server{Addr: "127.0.0.1:0"}); err != nil {
		t.Fatal(err)
	}
}

func TestRefundWorkerConfiguration(t *testing.T) {
	configureTest(t)
	const name = "PLAYGROUND_RABBITMQ_TEST_TOKEN"
	password, token := strings.Repeat("ab", 32), strings.Repeat("12", 32)
	valid := "amqp://app:" + password + "@rabbitmq:5672/run-" + strings.Repeat("a", 32)
	for _, tc := range []struct{ broker, api, worker string }{
		{"", "api", token}, {valid, "api", "invalid-secret"}, {valid, "api", strings.Repeat("A", 64)},
		{valid, token, token}, {valid, "api", password},
	} {
		t.Setenv("PLAYGROUND_RABBITMQ_URL", tc.broker)
		t.Setenv("PLAYGROUND_TOKEN", tc.api)
		t.Setenv(name, tc.worker)
		handler, err := newHandler()
		if err == nil {
			handler.Close()
			t.Fatal("test controls require a separate token and broker")
		}
		if !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), tc.worker) {
			t.Fatal("expected sanitized worker configuration error")
		}
	}
}
