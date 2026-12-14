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

func TestHandlerConfiguration(t *testing.T) {
	t.Setenv("CUSTOMER_URL", "http://customer")
	t.Setenv("BANK_URL", "http://bank")
	t.Setenv("NOTIFICATION_URL", "http://notify")
	t.Setenv("PLAYGROUND_TOKEN", "test")
	t.Setenv("PLAYGROUND_POSTGRES_URL", "")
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
	t.Setenv("CUSTOMER_URL", "http://customer")
	t.Setenv("BANK_URL", "http://bank")
	t.Setenv("BANK_TIMEOUT", "")
	t.Setenv("NOTIFICATION_URL", "")
	t.Setenv("PLAYGROUND_TOKEN", "test")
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
