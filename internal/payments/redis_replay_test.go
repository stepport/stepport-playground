package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const replayBody = `{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}`

type replayCalls struct {
	lookups, charges, writes, notifications atomic.Int32
}

func replayHandler(t *testing.T, decision string) (*Handler, *replayCalls) {
	t.Helper()
	var calls replayCalls
	deps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/customers/11111111-1111-4111-8111-111111111111":
			calls.lookups.Add(1)
			if decision == "missing customer" {
				w.WriteHeader(404)
				return
			}
			fmt.Fprint(w, `{"id":"11111111-1111-4111-8111-111111111111"}`)
		case "/authorizations":
			calls.charges.Add(1)
			fmt.Fprintf(w, `{"decision":%q}`, decision)
		case "/notifications":
			calls.notifications.Add(1)
			w.WriteHeader(204)
		default:
			t.Error("unexpected dependency request")
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(deps.Close)
	api, err := New(Config{CustomerURL: deps.URL, BankURL: deps.URL, NotificationURL: deps.URL, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	return api, &calls
}

func replayPost(api *Handler, ctx context.Context, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, "POST", "/payments", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(correlation, "test-trace")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	api.ServeHTTP(w, req)
	return w
}

func TestRedisSkipsUnkeyedPaymentsAndFailedDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, key, body, decision string
		status                    int
		lookups, charges          int32
	}{
		{"unkeyed", "", replayBody, "AUTHORIZED", 201, 2, 2},
		{"invalid", "key", "{}", "AUTHORIZED", 400, 0, 0},
		{"unknown customer", "key", replayBody, "missing customer", 422, 2, 0},
		{"bank error", "key", replayBody, "INVALID", 502, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, calls := replayHandler(t, tc.decision)
			api.writeReplay = func(context.Context, string, string) error {
				t.Error("unexpected Redis write")
				return nil
			}
			for range 2 {
				if w := replayPost(api, t.Context(), tc.key, tc.body); w.Code != tc.status {
					t.Fatalf("got %d, want %d", w.Code, tc.status)
				}
			}
			if calls.lookups.Load() != tc.lookups || calls.charges.Load() != tc.charges {
				t.Error("only pre-bank failures should release a key")
			}
		})
	}
}

func TestRedisWriteBoundary(t *testing.T) {
	const key = "MiXed:opaque key"
	for _, tc := range []struct {
		name, decision string
		status         int
		notifications  int32
	}{
		{"approved", "AUTHORIZED", 201, 1},
		{"declined", "DECLINED", 201, 0},
		{"lost acknowledgement", "AUTHORIZED", 503, 0},
		{"disconnect", "AUTHORIZED", 503, 0},
		{"timeout", "AUTHORIZED", 503, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, calls := replayHandler(t, tc.decision)
			started, release := make(chan string, 1), make(chan struct{})
			api.writeReplay = func(ctx context.Context, raw, id string) error {
				if calls.writes.Add(1) != 1 || raw != key || calls.charges.Load() != 1 {
					t.Error("expected one write with the original key after the bank decision")
					return errors.New("unexpected write")
				}
				started <- id
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 500*time.Millisecond {
					t.Error("missing 500 ms write budget")
					return errors.New("invalid deadline")
				}
				select {
				case <-ctx.Done():
					if tc.name == "disconnect" && ctx.Err() != context.Canceled {
						t.Error("disconnect did not interrupt the write")
					}
					return ctx.Err()
				case <-release:
					if tc.name == "lost acknowledgement" {
						return errors.New("invalid-secret")
					}
					return nil
				}
			}
			owner, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- replayPost(api, owner, key, replayBody) }()
			var id string
			select {
			case id = <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("Redis write never started")
			}

			// While SET is pending, the attempt owns the key but no payment is public.
			api.notifications.pending.Wait()
			if len(api.payments.list("", nil)) != 0 || calls.notifications.Load() != 0 {
				t.Fatal("published before confirmation")
			}
			changed := strings.Replace(replayBody, "1250", "9999", 1)
			if w := replayPost(api, t.Context(), key, changed); w.Code != 409 {
				t.Fatal("conflicting input did not fail during the write")
			}
			waiter, stop := context.WithCancel(t.Context())
			stop()
			replayPost(api, waiter, key, replayBody)
			switch tc.name {
			case "disconnect":
				cancel()
			case "timeout":
				// The writer does not reply before the deadline.
			default:
				close(release)
			}
			first := <-done
			again := replayPost(api, t.Context(), key, replayBody)
			api.notifications.pending.Wait()
			path := first.Header().Get("Location")
			if first.Code != tc.status || again.Code != first.Code || again.Body.String() != first.Body.String() ||
				again.Header().Get("Location") != path || calls.lookups.Load() != 1 ||
				calls.charges.Load() != 1 || calls.writes.Load() != 1 || calls.notifications.Load() != tc.notifications {
				t.Fatal("replay must reuse the original attempt without new calls")
			}
			if tc.status == 503 {
				if path != "" || len(api.payments.list("", nil)) != 0 ||
					strings.TrimSpace(first.Body.String()) != `{"code":"PAYMENT_STORAGE_UNAVAILABLE"}` ||
					strings.Contains(fmt.Sprint(first.Header(), again.Header()), "invalid-secret") {
					t.Fatal("unconfirmed write must return only a redacted storage error")
				}
				return
			}
			var created payment
			stored, ok := api.payments.lookup(id)
			if !ok || id == "" || path != "/payments/"+id ||
				json.Unmarshal(first.Body.Bytes(), &created) != nil || created != stored || created.Status != tc.decision {
				t.Fatal("expected the confirmed payment in memory and in the response")
			}
		})
	}
}
