package payments_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stepport/stepport-playground/internal/payments"
)

const (
	customerID = "a87b399e-aec8-4564-b378-3ed868ea0c46"
	traceID    = "737f29ba-d069-4361-9717-65e94b4e27cc"
	payload    = `{"customerId":"` + customerID + `","amount":1250,"currency":"BRL"}`
)

func upstream(t *testing.T, handle http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(handle)
	t.Cleanup(s.Close)
	return s.URL
}

func newAPI(t *testing.T, customer, bank string) http.Handler {
	t.Helper()
	api, err := payments.New(payments.Config{CustomerURL: customer, BankURL: bank, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func request(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test-token")
	r.Header.Set("X-Correlation-ID", traceID)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func response(t *testing.T, api http.Handler, r *http.Request, status int) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	if strings.Contains(w.Body.String()+fmt.Sprint(w.Header()), "invalid-secret") {
		t.Fatal("response exposed invalid credentials")
	}
	if w.Code != status {
		t.Fatalf("%s %s returned %d, want %d: %s", r.Method, r.URL.Path, w.Code, status, w.Body)
	}
	if status == 401 && w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Error("missing bearer challenge")
	}
	if status == 201 && w.Header().Get("X-Correlation-ID") != traceID {
		t.Error("missing correlation ID on payment response")
	}
	var data map[string]any
	dec := json.NewDecoder(w.Body)
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPaymentDecision(t *testing.T) {
	for _, decision := range []string{"AUTHORIZED", "DECLINED"} {
		t.Run(decision, func(t *testing.T) {
			var lookups, charges atomic.Int32
			customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				lookups.Add(1)
				checkCall(t, r, "GET", "/customers/"+customerID)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":%q}`, customerID)
			})
			bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				charges.Add(1)
				checkCall(t, r, "POST", "/authorizations")
				var body map[string]any
				want := map[string]any{"customerId": customerID, "amount": json.Number("1250"), "currency": "BRL"}
				dec := json.NewDecoder(r.Body)
				dec.UseNumber()
				if err := dec.Decode(&body); err != nil || !reflect.DeepEqual(body, want) {
					t.Errorf("unexpected authorization body %v, error %v", body, err)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"decision":%q}`, decision)
			})

			api := newAPI(t, customer, bank)
			created := response(t, api, request("POST", "/payments", payload), 201)
			id, _ := created["id"].(string)
			if ok, _ := regexp.MatchString(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, id); !ok {
				t.Fatalf("expected a payment UUID, got %q", id)
			}
			want := map[string]any{
				"id": id, "customerId": customerID, "amount": json.Number("1250"),
				"currency": "BRL", "status": decision,
			}
			path := "/payments/" + id
			unauthenticated := request("GET", path, "")
			unauthenticated.Header.Del("Authorization")
			response(t, api, unauthenticated, 401)
			other := newAPI(t, customer, bank)
			if got := response(t, other, request("GET", path, ""), 404); got["code"] != "PAYMENT_NOT_FOUND" {
				t.Errorf("unexpected lookup in fresh instance: %v", got)
			}
			found := response(t, api, request("GET", path, ""), 200)
			if !reflect.DeepEqual(created, want) || !reflect.DeepEqual(found, want) {
				t.Errorf("created %v, retrieved %v, want %v", created, found, want)
			}
			if lookups.Load() != 1 || charges.Load() != 1 {
				t.Errorf("expected one call each, got %d lookups and %d charges", lookups.Load(), charges.Load())
			}
		})
	}
}

func checkCall(t *testing.T, r *http.Request, method, path string) {
	t.Helper()
	if r.Method != method || r.URL.RequestURI() != path {
		t.Errorf("got %s %s, want %s %s", r.Method, r.URL.RequestURI(), method, path)
	}
	if r.Header.Get("X-Correlation-ID") != traceID || r.Header.Get("Authorization") != "" {
		t.Error("expected correlation ID without caller credentials")
	}
}

func TestUnknownCustomerSkipsBank(t *testing.T) {
	var lookups atomic.Int32
	customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		checkCall(t, r, "GET", "/customers/"+customerID)
		w.WriteHeader(http.StatusNotFound)
	})
	bank := upstream(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unknown customer reached bank")
	})
	got := response(t, newAPI(t, customer, bank), request("POST", "/payments", payload), 422)
	if got["code"] != "CUSTOMER_NOT_FOUND" || lookups.Load() != 1 {
		t.Errorf("got %v after %d lookups, want CUSTOMER_NOT_FOUND after one", got, lookups.Load())
	}
}

func TestHealthAndValidationNeverCallDependencies(t *testing.T) {
	forbidden := upstream(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected upstream call")
	})
	api := newAPI(t, forbidden, forbidden)
	health := response(t, api, httptest.NewRequest("GET", "/health", nil), 200)
	if health["status"] != "UP" {
		t.Errorf("unexpected health status: %v", health)
	}
	for _, tc := range []struct {
		name, body, header, value string
		status                    int
		code                      string
	}{
		{"zero amount", strings.Replace(payload, "1250", "0", 1), "", "", 400, "INVALID_AMOUNT"},
		{"fractional amount", strings.Replace(payload, "1250", "1.5", 1), "", "", 400, "INVALID_REQUEST"},
		{"amount overflow", strings.Replace(payload, "1250", "9223372036854775808", 1), "", "", 400, "INVALID_REQUEST"},
		{"unsupported currency", strings.Replace(payload, "BRL", "USD", 1), "", "", 400, "INVALID_REQUEST"},
		{"invalid customer ID", strings.Replace(payload, customerID, "unknown", 1), "", "", 400, "INVALID_REQUEST"},
		{"wrong content type", payload, "Content-Type", "text/plain", 415, "UNSUPPORTED_MEDIA_TYPE"},
		{"oversized payload", payload + strings.Repeat(" ", 64<<10), "", "", 400, "INVALID_REQUEST"},
		{"invalid JSON", "{", "", "", 400, "INVALID_REQUEST"},
		{"multiple documents", payload + payload, "", "", 400, "INVALID_REQUEST"},
		{"no correlation", payload, "X-Correlation-ID", "", 400, "MISSING_CORRELATION_ID"},
		{"no credentials", payload, "Authorization", "", 401, "UNAUTHORIZED"},
		{"bad token", payload, "Authorization", "Bearer invalid-secret", 401, "UNAUTHORIZED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request("POST", "/payments", tc.body)
			if tc.header != "" {
				r.Header.Del(tc.header)
				if tc.value != "" {
					r.Header.Set(tc.header, tc.value)
				}
			}
			if got := response(t, api, r, tc.status); got["code"] != tc.code {
				t.Errorf("got %v, want %s", got, tc.code)
			}
		})
	}
}
