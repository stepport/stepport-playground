// Package payments serves an isolated in-memory payment API.
package payments

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const correlation = "X-Correlation-ID"
const maxBody = 64 << 10

type service struct {
	payments    store
	customerURL string
	bankURL     string
	token       string
	client      *http.Client
}

// New returns a handler with an empty payment store and no shared test state.
func New(customerURL, bankURL, token string) (http.Handler, error) {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("PLAYGROUND_TOKEN must be a nonempty token without whitespace")
	}
	for _, raw := range []string{customerURL, bankURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errors.New("CUSTOMER_URL and BANK_URL must be HTTP base URLs without credentials, query or fragment")
		}
	}
	s := &service{
		customerURL: strings.TrimRight(customerURL, "/"),
		bankURL:     strings.TrimRight(bankURL, "/"),
		token:       token,
		client: &http.Client{
			Timeout:       500 * time.Millisecond,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]string{"status": "UP"})
	})
	mux.HandleFunc("POST /payments", s.protect(s.create))
	mux.HandleFunc("GET /payments", s.protect(s.list))
	mux.HandleFunc("GET /payments/{id}", s.protect(s.get))
	mux.HandleFunc("PATCH /payments/{id}", s.protect(s.update))
	mux.HandleFunc("DELETE /payments/{id}", s.protect(s.remove))
	mux.HandleFunc("POST /payments/{id}/refund", s.protect(s.refund))
	registerTestRoutes(mux, s)
	return mux, nil
}

func (s *service) protect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+s.token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, "UNAUTHORIZED")
			return
		}
		trace := r.Header.Values(correlation)
		if len(trace) != 1 || strings.TrimSpace(trace[0]) == "" {
			fail(w, http.StatusBadRequest, "MISSING_CORRELATION_ID")
			return
		}
		w.Header().Set(correlation, trace[0])
		next(w, r)
	}
}

func (s *service) get(w http.ResponseWriter, r *http.Request) {
	p, ok := s.payments.lookup(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, "PAYMENT_NOT_FOUND")
		return
	}
	respond(w, http.StatusOK, p)
}

var customerID = regexp.MustCompile(`^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$`)

func decodeRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	if contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || contentType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if dec.Decode(target) != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return false
	}
	return true
}

func (s *service) create(w http.ResponseWriter, r *http.Request) {
	var input request
	if !decodeRequest(w, r, &input) {
		return
	}
	if !customerID.MatchString(input.CustomerID) || input.Currency != "BRL" {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	if input.Amount <= 0 {
		fail(w, http.StatusBadRequest, "INVALID_AMOUNT")
		return
	}

	keys := r.Header.Values("Idempotency-Key")
	if len(keys) > 1 || len(keys) == 1 && strings.TrimSpace(keys[0]) == "" {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	ctx, trace := r.Context(), r.Header.Get(correlation)
	if key == "" {
		result, _ := s.authorize(ctx, trace, input)
		result.write(w)
		return
	}

	entry, existing := s.payments.reserve(key, input)
	if existing {
		if entry.input != input {
			fail(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT")
			return
		}
		select {
		case <-entry.done:
			entry.result.write(w)
		case <-ctx.Done():
		}
		return
	}
	result, bankCalled := s.authorize(ctx, trace, input)
	s.payments.complete(key, entry, result, bankCalled)
	result.write(w)
}

type creation struct {
	payment payment
	status  int
	code    string
}

func (c creation) write(w http.ResponseWriter) {
	if c.code != "" {
		fail(w, c.status, c.code)
		return
	}
	w.Header().Set("Location", "/payments/"+c.payment.ID)
	respond(w, http.StatusCreated, c.payment)
}

// Once the bank is contacted even a timeout may represent a charge.
func (s *service) authorize(ctx context.Context, trace string, input request) (result creation, bankCalled bool) {
	var customer struct {
		ID string `json:"id"`
	}
	status, err := s.call(ctx, http.MethodGet, s.customerURL+"/customers/"+input.CustomerID, trace, nil, &customer)
	if status == http.StatusNotFound {
		return creation{status: http.StatusUnprocessableEntity, code: "CUSTOMER_NOT_FOUND"}, false
	}
	if err != nil || customer.ID != input.CustomerID {
		return dependencyError("CUSTOMER", err), false
	}

	var bank struct {
		Decision string `json:"decision"`
	}
	_, err = s.call(ctx, http.MethodPost, s.bankURL+"/authorizations", trace, &input, &bank)
	if err != nil || (bank.Decision != "AUTHORIZED" && bank.Decision != "DECLINED") {
		return dependencyError("BANK", err), true
	}
	return creation{payment: s.payments.record(input, bank.Decision)}, true
}

func fail(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]string{"code": code})
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
