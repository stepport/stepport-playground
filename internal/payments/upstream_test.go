package payments_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stepport/stepport-playground/internal/payments"
)

func TestInvalidConfiguration(t *testing.T) {
	for _, cfg := range []payments.Config{
		{BankURL: "http://bank", Token: "test"},
		{CustomerURL: "http://customer", BankURL: "file:///tmp/bank", Token: "test"},
		{CustomerURL: "http://customer", BankURL: "http://bank"},
		{CustomerURL: "http://example:invalid-secret@customer", BankURL: "http://bank", Token: "test"},
		{CustomerURL: "http://customer", BankURL: "http://bank", Token: "test", BankTimeout: -1},
	} {
		if _, err := payments.New(cfg); err == nil || strings.Contains(err.Error(), "invalid-secret") {
			t.Error("expected a sanitized configuration error")
		}
	}
}

func TestDependencyErrors(t *testing.T) {
	for _, tc := range []struct{ name, customer, bank, code string }{
		{"wrong customer", `{"id":"other"}`, "", "INVALID_CUSTOMER_RESPONSE"},
		{"corrupt JSON", `{"id":"` + customerID + `"}`, `{"invalid-secret"`, "INVALID_BANK_RESPONSE"},
		{"unsupported decision", `{"id":"` + customerID + `"}`, `{"decision":"UNKNOWN"}`, "INVALID_BANK_RESPONSE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			customer := upstream(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(tc.customer)) })
			bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.bank == "" {
					t.Error("unexpected bank call")
				}
				w.Write([]byte(tc.bank))
			})
			got := response(t, newAPI(t, customer, bank), request("POST", "/payments", payload), 502)
			if got["code"] != tc.code {
				t.Errorf("got %v, want %s", got, tc.code)
			}
		})
	}
}

func TestBankDeadline(t *testing.T) {
	customer := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"` + customerID + `"}`))
	})
	stop := make(chan struct{})
	bank := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	})
	defer close(stop)
	got := response(t, newAPI(t, customer, bank), request("POST", "/payments", payload), 504)
	if got["code"] != "BANK_TIMEOUT" {
		t.Errorf("unexpected error %v", got)
	}
}
