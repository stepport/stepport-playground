package payments_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stepport/stepport-playground/internal/payments"
)

func TestCustomerRetryBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		status   int
		code     string
	}{
		{"recovers", []int{503, 200}, 201, ""},
		{"unavailable", []int{503, 503}, 503, "CUSTOMER_UNAVAILABLE"},
		{"not found on retry", []int{503, 404}, 422, "CUSTOMER_NOT_FOUND"},
		{"other failures are final", []int{500}, 502, "INVALID_CUSTOMER_RESPONSE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups, charges atomic.Int32
			customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				checkCall(t, r, "GET", "/customers/"+customerID)
				i := int(lookups.Add(1)) - 1
				if i >= len(tc.statuses) {
					t.Error("unexpected customer retry")
					w.WriteHeader(500)
					return
				}
				w.WriteHeader(tc.statuses[i])
				if tc.statuses[i] == 200 {
					fmt.Fprintf(w, `{"id":%q}`, customerID)
				}
			})
			bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				checkCall(t, r, "POST", "/authorizations")
				charges.Add(1)
				fmt.Fprint(w, `{"decision":"AUTHORIZED"}`)
			})
			api := newAPI(t, customer, bank)
			got := response(t, api, request("POST", "/payments", payload), tc.status)
			if tc.code != "" && got["code"] != tc.code {
				t.Errorf("got %v, want %s", got, tc.code)
			}
			var wantCharges int32
			if tc.status == 201 {
				wantCharges = 1
			}
			if int(lookups.Load()) != len(tc.statuses) || charges.Load() != wantCharges || len(listIDs(t, api, "")) != int(wantCharges) {
				t.Errorf("unexpected attempts: %d lookups and %d charges", lookups.Load(), charges.Load())
			}
		})
	}
}

func notificationAPI(t *testing.T, bank, notification http.HandlerFunc) *payments.Handler {
	t.Helper()
	customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":%q}`, customerID)
	})
	api, err := payments.New(payments.Config{
		CustomerURL:     customer,
		BankURL:         upstream(t, bank),
		NotificationURL: upstream(t, notification) + "/",
		BankTimeout:     250 * time.Millisecond,
		Token:           "test-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	return api
}

func TestNotificationOnlyOnNewAuthorization(t *testing.T) {
	var calls, charges atomic.Int32
	received := make(chan string, 1)
	api := notificationAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if charges.Add(1) == 1 {
			fmt.Fprint(w, `{"decision":"AUTHORIZED"}`)
		} else {
			fmt.Fprint(w, `{"decision":"DECLINED"}`)
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("unexpected second notification")
			return
		}
		checkCall(t, r, "POST", "/notifications")
		if r.Header.Get("Idempotency-Key") != "" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected notification headers")
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 {
			t.Error("expected only a payment ID")
		}
		w.WriteHeader(503)
		received <- body["paymentId"]
	})
	got := response(t, api, keyed("first", payload), 201)
	select {
	case id := <-received:
		if id != got["id"] {
			t.Errorf("got notification for %q, want %v", id, got["id"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing authorization notification")
	}
	if replay := response(t, api, keyed("first", payload), 201); replay["id"] != got["id"] {
		t.Error("replay created a new payment")
	}
	if declined := response(t, api, keyed("second", payload), 201); declined["status"] != "DECLINED" {
		t.Error("expected decline")
	}
	api.Close()
	if calls.Load() != 1 || charges.Load() != 2 {
		t.Errorf("got %d notifications and %d charges", calls.Load(), charges.Load())
	}
}

func TestCloseCancelsNotificationAfterPaymentReturns(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	api := notificationAPI(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"decision":"AUTHORIZED"}`)
	}, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-time.After(2 * time.Second):
			t.Error("notification remained active after shutdown")
		}
	})
	response(t, api, request("POST", "/payments", payload), 201)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("notification did not start")
	}
	select {
	case <-stopped:
		t.Error("notification ended before shutdown")
	default:
	}
	api.Close()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("notification was not cancelled")
	}
}

func TestBankFailuresDoNotRetryOrNotify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"unavailable", 502, "INVALID_BANK_RESPONSE"},
		{"malformed", 502, "INVALID_BANK_RESPONSE"},
		{"timeout", 504, "BANK_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			api := notificationAPI(t, func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				io.Copy(io.Discard, r.Body)
				switch tc.name {
				case "unavailable":
					w.WriteHeader(503)
				case "malformed":
					fmt.Fprint(w, "{")
				case "timeout":
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
						t.Error("missing bank timeout")
					}
				}
			}, func(http.ResponseWriter, *http.Request) { t.Error("unexpected notification") })
			for range 2 {
				got := response(t, api, keyed("first", payload), tc.status)
				if got["code"] != tc.code {
					t.Errorf("got %v, want %s", got, tc.code)
				}
			}
			api.Close()
			if attempts.Load() != 1 || len(listIDs(t, api, "")) > 0 {
				t.Errorf("got %d authorizations, expected one attempt and no record", attempts.Load())
			}
		})
	}
}
