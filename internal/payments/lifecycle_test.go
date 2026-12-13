package payments_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func decisionAPI(t *testing.T) (http.Handler, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	dependency := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Idempotency-Key") != "" {
			t.Error("caller key reached dependency")
		}
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/customers/") {
			fmt.Fprintf(w, `{"id":%q}`, strings.TrimPrefix(r.URL.Path, "/customers/"))
			return
		}
		var input struct{ Amount int64 }
		if r.Method != "POST" || r.URL.Path != "/authorizations" || json.NewDecoder(r.Body).Decode(&input) != nil {
			t.Error("unexpected upstream request")
			return
		}
		decision := "AUTHORIZED"
		if input.Amount == 9999 {
			decision = "DECLINED"
		}
		fmt.Fprintf(w, `{"decision":%q}`, decision)
	})
	return newAPI(t, dependency, dependency), &calls
}

func listIDs(t *testing.T, api http.Handler, query string) []string {
	t.Helper()
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("GET", "/payments"+query, ""))
	var result []struct{ ID string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result == nil {
		t.Fatalf("expected an array, got %d %s", w.Code, w.Body)
	}
	ids := make([]string, len(result))
	for i, p := range result {
		ids[i] = p.ID
	}
	return ids
}

func TestPaymentFilters(t *testing.T) {
	api, calls := decisionAPI(t)
	add := func(body string) string {
		return response(t, api, request("POST", "/payments", body), 201)["id"].(string)
	}
	authorized := add(payload)
	declined := add(strings.Replace(payload, "1250", "9999", 1))
	other := add(strings.Replace(payload, customerID, traceID, 1))
	const filter = "?customerId=" + customerID
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"", []string{authorized, declined, other}},
		{filter, []string{authorized, declined}},
		{filter + "&status=DECLINED&status=AUTHORIZED", []string{declined, authorized}},
		{filter + "&status=AUTHORIZED&status=DECLINED", []string{authorized, declined}},
		{filter + "&status=AUTHORIZED&status=AUTHORIZED", []string{authorized}},
		{filter + "&status=DECLINED", []string{declined}},
		{filter + "&status=REFUNDED", []string{}},
	} {
		slices.Sort(tc.want)
		if ids := listIDs(t, api, tc.query); !slices.Equal(ids, tc.want) {
			t.Errorf("query %q got %v, want %v", tc.query, ids, tc.want)
		}
	}
	path := "/payments/" + declined
	if got := response(t, api, request("POST", path+"/refund", ""), 409); got["code"] != "NOT_AUTHORIZED" {
		t.Errorf("unexpected decline refund result %v", got)
	}
	if got := response(t, api, request("GET", path, ""), 200); got["status"] != "DECLINED" {
		t.Errorf("declined payment changed: %v", got)
	}
	if calls.Load() != 6 {
		t.Errorf("expected only creation calls, got %d", calls.Load())
	}
}

func TestPaymentLifecycle(t *testing.T) {
	api, calls := decisionAPI(t)
	want := response(t, api, request("POST", "/payments", payload), 201)
	id := want["id"].(string)
	path := "/payments/" + id
	patch := request("PATCH", path, `{"description":"Order 714"}`)
	want["description"] = "Order 714"
	if got := response(t, api, patch, 200); !reflect.DeepEqual(got, want) {
		t.Errorf("update returned %v, want %v", got, want)
	}
	if got := response(t, api, request("GET", path, ""), 200); !reflect.DeepEqual(got, want) {
		t.Errorf("update persisted %v, want %v", got, want)
	}

	var wg sync.WaitGroup
	var winners atomic.Int32
	want["status"] = "REFUNDED"
	for range 8 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			api.ServeHTTP(w, request("POST", path+"/refund", ""))
			switch w.Code {
			case 200:
				winners.Add(1)
				var got map[string]any
				dec := json.NewDecoder(w.Body)
				dec.UseNumber()
				if err := dec.Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("unexpected refund: %v %v", got, err)
				}
			case 409:
				var failure struct{ Code string }
				if json.Unmarshal(w.Body.Bytes(), &failure) != nil || failure.Code != "ALREADY_REFUNDED" {
					t.Errorf("unexpected refund conflict %s", w.Body)
				}
			default:
				t.Errorf("unexpected refund status %d", w.Code)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Errorf("expected one refund, got %d", winners.Load())
	}
	if ids := listIDs(t, api, "?status=REFUNDED"); !slices.Equal(ids, []string{id}) {
		t.Errorf("refund missing in list: %v", ids)
	}
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("DELETE", path, ""))
	if w.Code != 204 || w.Body.Len() != 0 || w.Header().Get("X-Correlation-ID") != traceID {
		t.Error("expected empty 204 with correlation ID")
	}
	if ids := listIDs(t, api, ""); len(ids) != 0 {
		t.Error("deleted payment still listed")
	}
	for _, r := range []*http.Request{
		request("GET", path, ""), request("PATCH", path, `{"description":"gone"}`), request("DELETE", path, ""), request("POST", path+"/refund", ""),
	} {
		if got := response(t, api, r, 404); got["code"] != "PAYMENT_NOT_FOUND" {
			t.Errorf("expected missing payment, got %v", got)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("unexpected lifecycle traffic: %d calls", calls.Load())
	}
}

func TestLifecycleValidation(t *testing.T) {
	api, calls := decisionAPI(t)
	for _, r := range []*http.Request{
		request("GET", "/payments", ""), request("PATCH", "/payments/test", `{"description":"X"}`),
		request("DELETE", "/payments/test", ""), request("POST", "/payments/test/refund", ""),
	} {
		r.Header.Del("Authorization")
		response(t, api, r, 401)
		r.Header.Set("Authorization", "Bearer test-token")
		r.Header.Del("X-Correlation-ID")
		if got := response(t, api, r, 400); got["code"] != "MISSING_CORRELATION_ID" {
			t.Errorf("unexpected error %v", got)
		}
	}
	for _, query := range []string{"unknown=a", "status=AUTHORIZED&status=UNKNOWN", "customerId=x", "customerId=" + customerID + "&customerId=" + customerID, "status=%XX"} {
		if got := response(t, api, request("GET", "/payments?"+query, ""), 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("unexpected filter error %v", got)
		}
	}
	for _, body := range []string{`{}`, `{"description":" "}`, `{"amount":42}`, `{"description":null}`, `{"description":"x"} {}`, strings.Repeat("x", 65537)} {
		if got := response(t, api, request("PATCH", "/payments/x", body), 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("unexpected patch error %v", got)
		}
	}
	response(t, api, request("PATCH", "/payments/x", ""), 415)
	if calls.Load() != 0 {
		t.Error("validation should not call dependencies")
	}
}
